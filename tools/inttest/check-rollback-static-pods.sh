#!/usr/bin/env bash
# A rollback starts a restored static pod only once the one it replaces is gone.
#
# Rolled back twice: with kubelet as it is, and with one slow to start, so that
# it first reads the manifests after the rollback has put them back and knows
# nothing of the pods still running from the newer ones. Left to it, it starts
# the restored pods beside them, and they find the ports taken.
. "$(dirname "$0")/harness.sh"

STRATUM=/usr/local/bin/stratum
cp /dist/stratum "$STRATUM"
MANIFESTS=$ROOT/config/manifests
PODS="etcd kube-apiserver kube-controller-manager kube-scheduler"
TS=20260101-000000

trap finish EXIT
start_cluster
wait_for "node Ready" 300 sh -c "$K get nodes --no-headers | grep -qw Ready"

# A backup set as an upgrade leaves it.
BAK=$ROOT/upgrade/manifests-bak-$TS
mkdir -p "$BAK"
cp "$MANIFESTS"/*.yaml "$BAK"/
cp "$ROOT/bin/kubelet" "$ROOT/bin/kubelet.real"

etcd_logs() { find /var/log/pods/kube-system_etcd-*/etcd -name '*.log' | sort; }

replaced() { local now; now=$(pgrep -f "^$1 ") && [[ $now != "${before[$1]}" ]]; }
declare -A before

for delay in 0 20; do
  # Every manifest changed, as the upgrade would have left them.
  for c in $PODS; do
    before[$c]=$(pgrep -f "^$c ")
    sed -i "s/^metadata:\$/metadata:\n  generateName: upgraded-$delay-/" "$MANIFESTS/$c.yaml"
  done
  for c in $PODS; do wait_for "the changed $c" 360 replaced "$c"; done
  wait_for "apiserver healthy on the changed manifests" 300 sh -c "$K get --raw /healthz 2>/dev/null | grep -qx ok"

  cat >"$ROOT/bin/kubelet.bak-$TS" <<SH
#!/bin/sh
[ "\$1" = --version ] || sleep $delay
exec $ROOT/bin/kubelet.real "\$@"
SH
  chmod 0755 "$ROOT/bin/kubelet.bak-$TS"

  etcd_before=$(etcd_logs) || { fail "etcd's logs could not be listed"; done_testing; exit 1; }

  if out=$("$STRATUM" rollback --soak 5 2>&1); then pass "rollback finished (kubelet ${delay}s late)"; else
    echo "$out" | tail -40; fail "rollback failed (kubelet ${delay}s late)"; done_testing; exit 1
  fi
  # Kubelet's own cleanup of a pod it had not seen runs seconds after it starts.
  sleep 30

  for c in $PODS; do
    if cmp -s "$MANIFESTS/$c.yaml" "$BAK/$c.yaml"; then pass "$c manifest restored"; else fail "$c manifest not restored"; fi
    if logs=$(cat /var/log/pods/kube-system_"$c"-*/"$c"/*.log); then
      assert_eq "$c found its ports free" 0 "$(grep -c "address already in use" <<<"$logs" || true)"
    else
      fail "$c logs could not be read"
    fi
  done
  # A container's log is <restart count>.log. The restored pod has its old UID
  # back, so its first may be 1.log: counted are the new files, one per start.
  if etcd_after=$(etcd_logs); then
    assert_eq "etcd started once" 1 "$(comm -13 <(echo "$etcd_before") <(echo "$etcd_after") | grep -c . || true)"
  else
    fail "etcd's logs could not be listed"
  fi
done
done_testing
