#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# Three controllers behind a VIP, joined through the VIP, then one controller
# lost and brought back. In between, a manifest stack dropped on one of them
# has to outlive the operator's leadership moving to one without its files,
# and an add-on one of them turns off has to go when it leads.
#
# The joins go through the VIP on purpose. That is the documented HA shape,
# and one that breaks when the join dials etcd at the host in --join: etcd
# listens only on each node's own address. Every assertion below is on
# something that shape breaks — a joined control plane with no VIP in its
# certificate, no kube-vip kubeconfig, an etcd that never gains the member.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

# cp1 alone turns local-path off. cp2 and cp3 join with the field unset and
# render it.
# shellcheck disable=SC2034  # read by harness-ha.sh's node_up
HA_SEED_SPEC='  storage:
    default: none'
ha_bring_up

# Every control plane, the joined ones too, carries both control-plane labels.
# A failed read is never taken for a label that is there.
cp_labels() {
  local l
  l=$(on cp1 "$K get node $1 -o jsonpath='{.metadata.labels}'" 2>/dev/null) &&
    grep -qF '"stratum.ciq.com/control-plane":"true"' <<<"$l" &&
    grep -qF '"node-role.kubernetes.io/control-plane":""' <<<"$l"
}

# Every control plane serves a certificate the VIP is in, and runs kube-vip.
for n in $HA_NODES; do
  if wait_for "$n's control-plane labels" 120 cp_labels "$n"; then pass "$n carries both control-plane labels"
  else fail "$n lacks a control-plane label: $(on cp1 "$K get node $n -o jsonpath='{.metadata.labels}'" 2>&1)"
  fi
  if san=$(on cp1 "python3 - $(ip_of "$n") $HA_VIP" <<'PY' 2>&1
import socket, ssl, sys
node, vip = sys.argv[1], sys.argv[2]
ctx = ssl.create_default_context(cafile="/var/lib/stratum/pki/ca.crt")
# Connect to THIS node, but verify the certificate as if it were the VIP:
# the handshake succeeds only when the VIP is one of its IP SANs.
try:
    with socket.create_connection((node, 6443), timeout=10) as s:
        with ctx.wrap_socket(s, server_hostname=vip):
            sys.exit(0)
except ssl.SSLCertVerificationError as e:
    print(f"certificate rejected: {e.verify_message}")
    sys.exit(1)
except OSError as e:
    print(f"apiserver unreachable: {e}")
    sys.exit(2)
PY
)
  then pass "$n: apiserver certificate carries the VIP"
  else fail "$n: could not confirm the apiserver certificate covers the VIP $HA_VIP: $san"
  fi
  if on "$n" "test -s $ROOT/kubeconfig/kube-vip/kube-vip.kubeconfig"; then pass "$n: kube-vip.kubeconfig written"
  else fail "$n: no kube-vip.kubeconfig (its kube-vip cannot stand for election)"
  fi
  subj=$(on "$n" "openssl x509 -noout -subject -nameopt RFC2253 -in $ROOT/pki/kube-vip.crt")
  assert_eq "$n: kube-vip's certificate names system:kube-vip and no group" "subject=CN=system:kube-vip" "$subj"
  assert_posture "$n" "$n" kubelet-client ok
  assert_contains "$n's kubelet refuses admin's root-signed client certificate" "HTTP/1.1 401" "$(kubelet_probe "$n" admin)"
  assert_contains "$n's kubelet accepts apiserver-kubelet-client" "HTTP/1.1 200" "$(kubelet_probe "$n" apiserver-kubelet-client)"
  assert_posture "$n" "$n" front-proxy ok
done
can_vip() { on cp1 "$K auth can-i $* --as system:kube-vip" 2>/dev/null || true; }
assert_eq "kube-vip's user may update its lease" yes "$(can_vip update leases/plndr-cp-lock -n kube-system)"
assert_eq "kube-vip's user may create a lease" yes "$(can_vip create leases -n kube-system)"
assert_eq "kube-vip's user may not update another lease" no "$(can_vip update leases/kube-controller-manager -n kube-system)"
assert_eq "kube-vip's user may not list Secrets" no "$(can_vip list secrets --all-namespaces)"
holder_lease=$(on cp1 "$K -n kube-system get lease plndr-cp-lock -o jsonpath='{.spec.holderIdentity}'" 2>/dev/null)
if [[ -n $holder_lease ]]; then pass "kube-vip holds its lease ($holder_lease)"; else fail "no kube-vip holds plndr-cp-lock"; fi
started=$(etcd_started cp2)
if [[ $started == 3 ]]; then pass "etcd: 3 started members"; else fail "etcd: $started started members, want 3"; fi

# A NodePort answers on the VIP from a host that does not hold it. Cilium
# serves NodePorts only on the addresses nodeport-addresses admits; left
# empty that is each node's primary address, and the VIP, a secondary /32 on
# its holder, answered a NodePort only from the holder itself. The dashboard
# is the NodePort every cluster runs.
nodeport_via_vip() {
  on "$1" "python3 - $HA_VIP" <<'PY' >/dev/null 2>&1
import ssl, sys, urllib.request
ctx = ssl.create_default_context()
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE
with urllib.request.urlopen(f"https://{sys.argv[1]}:30443/", context=ctx, timeout=5) as r:
    sys.exit(0 if r.status == 200 else 1)
PY
}
if on cp1 "$K -n stratum-dashboard rollout status deploy/stratum-dashboard --timeout=300s" >/dev/null 2>&1; then
  pass "the dashboard is rolled out"
else
  fail "the dashboard did not roll out"
fi
vip_now=$(vip_holder)
asker=cp1; [[ $vip_now == cp1 ]] && asker=cp2
if wait_for "the dashboard NodePort on the VIP, from $asker" 60 nodeport_via_vip "$asker"; then
  pass "a NodePort answers on the VIP from $asker, which does not hold it (${vip_now:-nobody} does)"
else
  fail "the dashboard NodePort does not answer on the VIP $HA_VIP from $asker (holder ${vip_now:-nobody})"
fi

# A hand-dropped stack may be on one control plane only, and the operator that
# prunes is whichever holds its Lease. Another one leading must leave that
# stack's objects and their record alone; they go when the control plane that
# has the files leads and the files are gone.

# lead_from NODE — hand the operator's Lease to NODE.
lead_from() {
  on cp1 "$K -n kube-system patch lease stratum-operator --type merge -p '{\"spec\":{\"holderIdentity\":\"$1\"}}'" >/dev/null
}
# drop_stack NODE STACK — on NODE only, a stack holding a ConfigMap of its name.
drop_stack() {
  on "$1" "mkdir -p $ROOT/manifests/$2 && cat > $ROOT/manifests/$2/data.yaml" <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: $2, namespace: default}
data: {from: $1}
EOF
}
cm() { on cp1 "$K -n default get configmap $1 --ignore-not-found -o jsonpath='{.metadata.uid} {.data.from}'"; }
cm_there() { [[ -n $(cm "$1") ]]; }
cm_gone() { local out; out=$(cm "$1") && [[ -z $out ]]; }
# records NODE STACK — yes or no: the prune inventory holds STACK for NODE.
records() {
  on cp1 "$K -n kube-system get configmap stratum-addon-inventory -o jsonpath='{.data.inventory}'" |
    python3 -c 'import json,sys; print("yes" if json.load(sys.stdin)["nodes"].get(sys.argv[1], {}).get(sys.argv[2]) else "no")' "$1" "$2"
}
record_is() { [[ $(records "$1" "$2") == "$3" ]]; }
# prunes_as_leader NODE — NODE takes the Lease, applies a stack of its own and
# prunes it once the file is gone: it has run a whole prune as leader.
prunes_as_leader() {
  lead_from "$1" && drop_stack "$1" "probe-$1" && wait_for "$1 to apply probe-$1" 180 cm_there "probe-$1" &&
    on "$1" "rm -r $ROOT/manifests/probe-$1" && wait_for "$1 to prune probe-$1" 180 cm_gone "probe-$1"
}

lead_from cp1
drop_stack cp1 hand-dropped
if wait_for "cp1 to apply and record its stack" 180 record_is cp1 hand-dropped yes; then
  pass "cp1 applied and recorded a stack only it has"
else
  fail "cp1 did not apply and record its hand-dropped stack"
fi
before=$(cm hand-dropped)
if prunes_as_leader cp2; then pass "cp2, without the files, leads and prunes"
else fail "cp2 did not take over the operator and prune"
fi
assert_eq "the stack's ConfigMap and its data survive cp2 leading" "$before" "$(cm hand-dropped)"
assert_eq "cp1's record of the stack survives cp2 leading" yes "$(records cp1 hand-dropped)"
lead_from cp1
on cp1 "rm -r $ROOT/manifests/hand-dropped"
if wait_for "cp1 to prune its removed stack" 180 cm_gone hand-dropped; then
  pass "cp1, leading again, prunes the stack whose files it removed"
else
  fail "the removed stack's ConfigMap is still there: $(cm hand-dropped)"
fi
if wait_for "the pruned stack to leave the inventory" 60 record_is cp1 hand-dropped no; then
  pass "the inventory no longer records the pruned stack"
else
  fail "the inventory still records the pruned stack"
fi

# The bundled names are reserved, so a leader that turned one off deletes it,
# even when only another control plane recorded it and the recorded generation
# never named it.
local_path() {
  on cp1 "$K get namespace/local-path-storage storageclass/local-path clusterrole/local-path-provisioner-role clusterrolebinding/local-path-provisioner-bind --ignore-not-found -o name"
}
local_path_there() { [[ $(local_path | wc -l) -eq 4 ]]; }
local_path_gone() { local out; out=$(local_path) && [[ -z $out ]]; }
# staged_names STACK — yes or no: the recorded generation names STACK.
staged_names() {
  on cp1 "$K -n kube-system get configmap stratum-addon-inventory -o jsonpath='{.data.inventory}'" |
    python3 -c 'import json,sys; print("yes" if sys.argv[1] in json.load(sys.stdin)["desired"]["stacks"] else "no")' "$1"
}
assert_eq "the recorded generation does not name local-path" no "$(staged_names local-path)"
lead_from cp2
if wait_for "cp2 to apply and record local-path" 180 record_is cp2 local-path yes && wait_for "local-path's objects" 60 local_path_there; then
  pass "cp2, which renders local-path, applied and recorded it"
else
  fail "cp2 did not apply and record local-path: $(local_path)"
fi
lead_from cp1
if wait_for "cp1 to delete local-path" 300 local_path_gone; then
  pass "cp1, which turned local-path off, deletes it"
else
  fail "local-path is still there with cp1 leading: $(local_path | tr '\n' ' ')"
fi
if wait_for "local-path to leave cp2's inventory" 60 record_is cp2 local-path no; then
  pass "cp2's inventory no longer records local-path"
else
  fail "cp2's inventory still records local-path"
fi

# Lose a controller that does not hold the VIP, so this checks quorum rather
# than failover (check-vip-failover.sh owns that).
holder=$(vip_holder)
victim=cp3; [[ $holder == cp3 ]] && victim=cp2
survivor=${holder:-cp1}
docker stop -t 5 "$HA_PREFIX-$victim" >/dev/null
pass "stopped $victim (VIP on ${holder:-nobody})"
if on "$survivor" "$K create configmap ha-quorum-probe -n default --from-literal=at=\$(date +%s)" >/dev/null 2>&1; then
  pass "a write succeeds with 2 of 3 controllers"
else
  fail "the cluster refused a write with 2 of 3 controllers up"
fi

# Back on the plain-`up` path: the node rejoins from its own state, as a
# restarted machine would, without re-running the join.
docker start "$HA_PREFIX-$victim" >/dev/null
on "$victim" ": > /tmp/stratum.log"
# It comes back holding admin and kube-vip leaves an earlier release issued in
# system:masters, which its first start must move off.
for leaf in admin:admin kube-vip:system:kube-vip; do
  on "$victim" "set -o pipefail
    openssl req -new -newkey rsa:2048 -nodes -keyout $ROOT/pki/${leaf%%:*}.key -subj /O=system:masters/CN=${leaf#*:} 2>/dev/null |
      openssl x509 -req -CA $ROOT/pki/ca.crt -CAkey $ROOT/pki/ca.key -set_serial \$RANDOM\$RANDOM -days 30 \
        -extfile <(printf 'extendedKeyUsage=clientAuth\nsubjectAltName=DNS:localhost\n') -out $ROOT/pki/${leaf%%:*}.crt 2>/dev/null &&
      chmod 600 $ROOT/pki/${leaf%%:*}.key"
done
assert_posture "$victim with legacy leaves" "$victim" masters bad "admin.crt (CN=admin,O=system:masters)"
node_up "$victim"
wait_for "$victim to restart" 600 node_started "$victim" || node_log "$victim"
vip_leaf_moved() {
  [[ $(on "$victim" "openssl x509 -noout -subject -nameopt RFC2253 -in $ROOT/pki/kube-vip.crt") == "subject=CN=system:kube-vip" ]] &&
    on "$victim" "grep -q 'reissued every leaf with the subjects this release issues' /tmp/stratum.log"
}
if wait_for "$victim's legacy leaves to be reissued" 600 vip_leaf_moved; then
  pass "$victim moved its kube-vip and admin leaves off system:masters"
else
  fail "$victim kept its legacy leaves"; node_log "$victim"
fi
assert_eq "$victim: admin's certificate names its group" "subject=CN=admin,O=stratum:cluster-admins" \
  "$(on "$victim" "openssl x509 -noout -subject -nameopt RFC2253 -in $ROOT/pki/admin.crt")"
if wait_for "the API on the VIP" 120 api_via "$HA_VIP" "$survivor"; then
  pass "the VIP holds while $victim moves its leaves"
else
  fail "the API stopped answering on the VIP"
fi
if wait_for "etcd back to 3 started members" 300 etcd_at_least "$survivor" 3; then
  pass "$victim back as an etcd member"
else
  fail "etcd did not return to 3 members"
fi
if wait_for "3 nodes Ready again" 600 ready_at_least "$survivor" 3; then
  pass "3 control planes Ready after the restart"
else
  fail "not every node returned to Ready"
fi
assert_posture "$victim after the move" "$victim" masters ok
lease_holder() { on "$survivor" "$K --request-timeout=10s -n kube-system get lease plndr-cp-lock -o jsonpath='{.spec.holderIdentity}'" 2>/dev/null; }
lease_and_vip_held() { [[ -n $(lease_holder) && -n $(vip_holder) ]]; }
if wait_for "a kube-vip to hold its lease and the VIP" 120 lease_and_vip_held; then
  pass "kube-vip still holds its lease ($(lease_holder)) and the VIP"
else
  fail "after the move the lease is held by '$(lease_holder)' and the VIP is on '$(vip_holder)'; want both held"
fi

done_testing
