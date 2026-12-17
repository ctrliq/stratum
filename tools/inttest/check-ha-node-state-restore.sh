#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# The node-state bundle on three controllers: the first is lost with its disk
# while the other two are powered off, comes back from its bundle and the
# snapshot taken with it, and the other two then come back on their old
# disks, one at a time, and rejoin it with --force.
#
# check-node-state-restore.sh restores a lone controller, which starts as soon
# as its bundle is back. Here the bundle's node state records three etcd
# members, so the first start must refuse an empty member until
# --confirm-etcd-quorum-lost, and the restored node must take the others back
# with the CA it restored. Run one at a time, a control plane on its old disk
# holds no majority of the old etcd cluster, so it serves nothing until rejoin
# replaces its data.
#
# This runs the default profile, which keeps Secrets unencrypted in etcd, so
# the at-rest encryption key is checked as a file when the node has one, not
# by reading a Secret through it.
. "$(dirname "$0")/harness-ha.sh"

# The off-site copy: the identity, the snapshot and the bundle, kept on the
# host, off every node.
KEEP=$(mktemp -d)
# finish reads the script's exit status from $?, which the rm replaces. Under
# set -e a bare `(exit "$rc")` would end the trap before finish ran, so the
# status is handed on as an if condition, which set -e does not act on.
cleanup() {
  local rc=$?
  rm -rf "$KEEP"
  if (exit "$rc"); then finish; else finish; fi
}
trap cleanup EXIT

SEED=cp1
SEED_IP=$(ip_of "$SEED")
SNAP_NAME=inttest-ha-node-state.db
SNAP=/var/backups/etcd/$SNAP_NAME
# Until the others rejoin, the VIP in admin.conf can lead nowhere, so the
# restored node is asked on its own address, as the restore page says.
KS="$K --server https://127.0.0.1:6443"

# The identity is made off the cluster in production; here, before there is one.
keygen=$(on "$SEED" "/dist/stratum snapshot keygen --out /tmp/identity" 2>&1) || { fail "keygen failed: $keygen"; done_testing; exit 1; }
recipient=$(sed -n 's/^recipient: //p' <<<"$keygen")
[[ -n $recipient ]] || { fail "keygen printed no recipient: $keygen"; done_testing; exit 1; }
on "$SEED" "cat /tmp/identity && rm -f /tmp/identity" > "$KEEP/identity"
# shellcheck disable=SC2034  # read by harness-ha.sh's node_up
HA_SPEC="  snapshots:
    nodeState:
      recipients:
        - $recipient"

ha_bring_up || { fail "the three control planes did not come up"; done_testing; exit 1; }

cm_state() {  # NODE NAME — the ConfigMap as NODE's own apiserver sees it
  local o
  o=$(on "$1" "$KS -n default get configmap $2 --ignore-not-found -o name" 2>&1) || { echo "error: $o"; return; }
  if [[ -n $o ]]; then echo present; else echo absent; fi
}
secret_value() { on "$1" "$KS -n default get secret restore-proof -o jsonpath='{.data.value}' | base64 -d" 2>/dev/null; }
api_local() { on "$1" "$KS get --raw /healthz" 2>/dev/null | grep -qx ok; }
voters_started() { on "$SEED" "/dist/stratum etcdctl member list 2>/dev/null" | grep ', started, ' | grep -c ', false$' || true; }
voters_at_least() { (( $(voters_started) >= $1 )); }
# A rejoin started while the kubelet is still creating etcd's pod can leave
# etcd running without its manifest, as the restore page says, so a node that
# has just started is rejoined only once its etcd listens.
etcd_listening() { on "$1" "ss -ltn 'sport = :2379' | grep -q LISTEN"; }
pki_sums() { on "$SEED" "cd $ROOT/pki && sha256sum ca.crt ca.key sa.key sa.pub \$(test -e encryption-config.yaml && echo encryption-config.yaml)"; }
# up_as_is NODE [flags] — start `stratum up` on the config already on NODE:
# node_up writes the config first, which would hide whether the bundle put it back.
up_as_is() {
  local n=$1; shift
  on "$n" ": > /tmp/stratum.log"
  docker exec -d "$HA_PREFIX-$n" bash -c '
    . /inttest/harness.sh; setup_cgroups
    exec /dist/stratum up "$@" >>/tmp/stratum.log 2>&1' _ "$@"
}

# A first controller that saw its peers records it; a bundle from before that
# looks like a lone controller, and the refusal below would not happen.
peers_recorded() { on "$SEED" "grep -q 'etcdHasPeers: true' $ROOT/config/node.yaml"; }
wait_for "$SEED to record its etcd peers" 180 peers_recorded || { fail "$SEED never recorded etcdHasPeers"; done_testing; exit 1; }

on "$SEED" "$K -n default create configmap before-snapshot --from-literal=at=before" >/dev/null
on "$SEED" "$K -n default create secret generic restore-proof --from-literal=value=kept" >/dev/null
# Signed with sa.key before the loss: it authenticates afterwards only if the
# restored node verifies with the same key.
token=$(on "$SEED" "$K -n default create token default --duration=2h" 2>&1) || { fail "could not mint a token: $token"; done_testing; exit 1; }
whoami_with_token() {
  on "$SEED" "$ROOT/bin/kubectl --kubeconfig=/dev/null --server=https://127.0.0.1:6443 --certificate-authority=$ROOT/pki/ca.crt \
    --token='$token' auth whoami -o jsonpath='{.status.userInfo.username}'" 2>&1
}
assert_eq "the token authenticates before the loss" system:serviceaccount:default:default "$(whoami_with_token)"

out=$(on "$SEED" "/dist/stratum snapshot save --name $SNAP_NAME" 2>&1) || { fail "snapshot save failed: $out"; done_testing; exit 1; }
bundle=$(on "$SEED" "find /var/backups/etcd/node-state -maxdepth 1 -name 'node-state-*--${SNAP_NAME%.db}.bundle' -print -quit" 2>/dev/null)
if [[ -n $bundle ]] && on "$SEED" "test -s $SNAP && test -s '$bundle'"; then
  pass "the save took a snapshot and its bundle (${bundle##*/})"
else
  fail "no snapshot with its bundle beside it: $out"; done_testing; exit 1
fi
fingerprint=$(sed -n 's/.*cluster CA SHA-256 \([0-9a-f]*\)).*/\1/p' <<<"$out")
[[ ${#fingerprint} -eq 64 ]] || { fail "the save printed no CA fingerprint: $out"; done_testing; exit 1; }
on "$SEED" "cat $SNAP" > "$KEEP/snapshot.db"
on "$SEED" "cat '$bundle'" > "$KEEP/node-state.bundle"
sums_before=$(pki_sums)
on "$SEED" "$K -n default create configmap after-snapshot --from-literal=at=after" >/dev/null

# --- the control plane is lost ---------------------------------------
docker stop -t 5 "$HA_PREFIX-cp2" "$HA_PREFIX-cp3" >/dev/null
pass "cp2 and cp3 powered off"
if out=$(on "$SEED" "/dist/stratum uninstall --yes --assume-no-foreign-runtimes" 2>&1); then
  pass "$SEED was uninstalled"
else
  fail "uninstall failed: $out"; done_testing; exit 1
fi
if on "$SEED" "test -e $ROOT/pki || test -e $ROOT/config/node.yaml"; then
  fail "uninstall left the PKI or the node state, so the restore below would prove nothing"; done_testing; exit 1
fi
on "$SEED" "rm -rf /etc/stratum /var/backups/etcd"
pass "$SEED holds no PKI, no node state and no snapshot"

# --- the seed comes back from the off-site copy -----------------------
on "$SEED" "umask 077 && cat > /root/stratum-backup-identity" < "$KEEP/identity"
on "$SEED" "umask 077 && cat > /root/node-state.bundle" < "$KEEP/node-state.bundle"
t0=$SECONDS
if out=$(on "$SEED" "/dist/stratum snapshot restore-node-state /root/node-state.bundle \
    --identity-file /root/stratum-backup-identity --ca-sha256 $fingerprint --yes" 2>&1); then
  pass "the node state was restored"
else
  fail "node-state restore failed: $out"; done_testing; exit 1
fi
on "$SEED" "rm -f /root/stratum-backup-identity"
assert_eq "the cluster CA, the service-account key and the rest are the ones the cluster had" "$sums_before" "$(pki_sums)"
assert_contains "the cluster config is back, with its recipient" "$recipient" "$(on "$SEED" "cat /etc/stratum/config.yaml" 2>&1)"

# The bundle's node state names three members and there is no etcd data.
if out=$(on "$SEED" ". /inttest/harness.sh; setup_cgroups; timeout 300 /dist/stratum up" 2>&1); then
  fail "an empty member started without --confirm-etcd-quorum-lost"; done_testing; exit 1
fi
assert_contains "the first start refuses an empty member" "refusing to start an empty member" "$out"
up_as_is "$SEED" --confirm-etcd-quorum-lost
if ! wait_for "$SEED to start" 600 node_started "$SEED" || ! wait_for "$SEED's API" 300 api_local "$SEED"; then
  node_log "$SEED"; fail "$SEED did not start with --confirm-etcd-quorum-lost"; done_testing; exit 1
fi
pass "$SEED started on the restored node state with --confirm-etcd-quorum-lost"

on "$SEED" "install -d -m 0700 /var/backups/etcd && umask 077 && cat > $SNAP" < "$KEEP/snapshot.db"
if out=$(on "$SEED" "/dist/stratum snapshot restore $SNAP --yes" 2>&1); then
  pass "the snapshot was restored on $SEED"
else
  fail "snapshot restore failed: $out"; done_testing; exit 1
fi
wait_for "$SEED's API after the restore" 300 api_local "$SEED" || { node_log "$SEED"; fail "the API stayed down after the restore"; done_testing; exit 1; }
secret_is_back() { [[ $(secret_value "$SEED") == kept ]]; }
if wait_for "the Secret from before the snapshot" 180 secret_is_back; then
  pass "the Secret from before the snapshot reads back, $((SECONDS - t0))s after the node-state restore began"
else
  fail "the Secret from before the snapshot reads '$(secret_value "$SEED")', want 'kept'"
fi
assert_eq "data from before the snapshot is back" present "$(cm_state "$SEED" before-snapshot)"
assert_eq "data from after the snapshot is gone" absent "$(cm_state "$SEED" after-snapshot)"
assert_eq "a token signed before the loss authenticates on the restored node" system:serviceaccount:default:default "$(whoami_with_token)"
assert_eq "the restored node is a one-member etcd cluster" 1 "$(voters_started)"

# --- the others come back on their old disks, one at a time -----------
i=2
for n in cp2 cp3; do
  docker start "$HA_PREFIX-$n" >/dev/null
  on "$n" ": > /tmp/stratum.log"
  node_up "$n"
  wait_for "$n to start on its old disk" 600 node_started "$n" || { node_log "$n"; fail "$n did not start on its old disk"; done_testing; exit 1; }
  wait_for "$n's etcd to run" 300 etcd_listening "$n" || { pod_logs "$n"; fail "$n's etcd never listened on its old disk"; done_testing; exit 1; }
  if out=$(on "$n" "/dist/stratum snapshot rejoin --server https://$SEED_IP:6443 --yes --force" 2>&1); then
    pass "$n rejoined $SEED"
  else
    fail "$n's rejoin failed: $out"; done_testing; exit 1
  fi
  if wait_for "etcd at $i started voters" 600 voters_at_least "$i"; then
    pass "etcd: $i started voting members"
  else
    fail "etcd: $(voters_started) started voters, want $i"; done_testing; exit 1
  fi
  i=$((i + 1))
done

for n in $HA_NODES; do
  if wait_for "$n's API" 300 api_local "$n"; then
    assert_eq "$n's apiserver serves the snapshot's data" present "$(cm_state "$n" before-snapshot)"
    assert_eq "$n's apiserver holds nothing written after the snapshot" absent "$(cm_state "$n" after-snapshot)"
    assert_eq "$n's apiserver serves the Secret from before the snapshot" kept "$(secret_value "$n")"
  else
    fail "$n's apiserver did not come back"
  fi
done

# --- the evidence the restore page asks to save ------------------------
out=$(on "$SEED" "/dist/stratum etcdctl member list -w table" 2>&1) || fail "etcdctl member list failed: $out"
# The table is drawn with box characters, so match the status by its spaces.
assert_eq "the member list names three started members" 3 "$(grep -c ' started ' <<<"$out" || true)"
out=$(on "$SEED" "/dist/stratum etcdctl endpoint health --cluster" 2>&1) || fail "etcdctl endpoint health failed: $out"
assert_eq "every endpoint is healthy" 3 "$(grep -c 'is healthy' <<<"$out" || true)"
if out=$(on "$SEED" "/dist/stratum snapshot list -o json" 2>&1) &&
   python3 -c 'import json, sys; json.load(sys.stdin)["schemaVersion"]' <<<"$out" 2>/dev/null; then
  pass "snapshot list -o json prints the backup evidence"
else
  fail "snapshot list -o json printed no evidence document: $out"
fi

done_testing
