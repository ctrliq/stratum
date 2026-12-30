#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A worker joins with the labels, taints and runtime handlers it declares, takes
# no workloads behind its startup taint until a control plane releases it, and
# cannot release itself or mark itself a control plane. A restart that replaces
# or clears its labels removes the ones it no longer declares from its Node, and
# leaves another writer's.
#
# The startup taint is how a node that still has to pass a burn-in joins: the
# taint goes on with the node's registration, so no pod lands there in the
# window before anyone could add it. Releasing is `stratum node release` from a
# control plane. The worker's own kubelet credential must not be able to do the
# same, or a node could vouch for itself; NodeRestriction refuses it. And the
# taint is registered once: a restarted worker must not put it back on a node
# that was released.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

TAINT=stratum.ciq.com/unverified
FAKE=/inttest/fake-runtime
BB=$("$(dirname "$0")/../mirror-images.sh" --list | grep '/busybox:' | cut -d@ -f1)
taints() {
  for _ in 1 2 3 4 5; do
    on cp1 "$K get node cp2 -o jsonpath='{.spec.taints}'" 2>/dev/null && return 0
    sleep 2
  done
  return 1
}
# tainted ends the check when the taints cannot be read, so a failed read is
# never taken for an untainted node.
tainted() {
  local t
  t=$(taints) || { fail "could not read cp2's taints"; done_testing; exit 1; }
  grep -q "\"key\":\"$TAINT\"" <<<"$t"
}
annotation() { on cp1 "$K get node cp2 -o jsonpath='{.metadata.annotations.stratum\.ciq\.com/$1}'" 2>/dev/null; }
labels() { on cp1 "$K get node cp2 -o jsonpath='{.metadata.labels}'" 2>/dev/null; }
unreadable() { fail "could not read $1"; done_testing; exit 1; }

node_up cp1
wait_for "cp1 to start" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "the VIP to answer" 300 api_via "$HA_VIP" cp1 || { node_log cp1; exit 1; }
pass "cp1 up"

for _ in 1 2 3 4 5 6; do
  out=$(on cp1 "/dist/stratum token create --server https://$HA_VIP:6443" 2>&1) && break
  sleep 10
done
line=$(grep -F -- '--worker' <<<"$out" | head -1 || true)
[[ -n $line ]] || { fail "token create never succeeded: $out"; done_testing; exit 1; }
read -r token_file cahash < <(python3 -c '
import shlex, sys
a = shlex.split(sys.stdin.read())
print(a[a.index("--token-file") + 1], a[a.index("--discovery-token-ca-cert-hash") + 1])
' <<<"$line") || { fail "no parseable worker join line in token output"; done_testing; exit 1; }
copy_secret "$token_file" cp1 cp2
node_up cp2 --worker --server "https://$HA_VIP:6443" --token-file "$token_file" \
  --discovery-token-ca-cert-hash "$cahash" --node-ip "$(ip_of cp2)" \
  --node-taint "$TAINT=true:NoSchedule" --node-label topology.kubernetes.io/zone=rack-1 \
  --runtime-handler "fake=$FAKE"
wait_for "the worker to start" 600 node_started cp2 || { node_log cp2; exit 1; }
wait_for "2 nodes Ready" 600 ready_at_least cp1 2 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
pass "cp2 joined as a worker"
assert_token_not_in_argv cp2 "$token_file"

# --- what the worker declared ---------------------------------------------------
assert_contains "the worker registered with its startup taint" \
  "{\"effect\":\"NoSchedule\",\"key\":\"$TAINT\",\"value\":\"true\"}" "$(taints)"
has_fake() { labels | grep -q '"runtime.stratum.ciq.com/fake":"true"'; }
wait_for "the worker's runtime handler label" 120 has_fake || fail "no fake handler label: $(labels)"
# The zone and handler labels land in one patch after the Node registers, so
# the zone is asserted only once the handler label is there.
assert_contains "the worker carries its zone label" '"topology.kubernetes.io/zone":"rack-1"' "$(labels)"
assert_contains "the worker's drop-in declares its runtime handler" "BinaryName = '$FAKE'" \
  "$(on cp2 "cat $ROOT/config/containerd.d/stratum-runtime.toml" 2>/dev/null)"

# --- the taint holds workloads off ----------------------------------------------
on cp1 "$K run held --image=$BB --restart=Never --overrides='{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"cp2\"},\"terminationGracePeriodSeconds\":0}}' --command -- sleep 3600" >/dev/null
unschedulable() { on cp1 "$K get pod held -o jsonpath='{.status.conditions[?(@.type==\"PodScheduled\")].message}'" 2>/dev/null; }
pending_for_taint() { unschedulable | grep -q "untolerated taint"; }
wait_for "the pinned pod to be refused for the taint" 120 pending_for_taint || true
assert_contains "a pod pinned to the tainted worker stays Pending for the taint" "untolerated taint" "$(unschedulable)"
held_on=$(on cp1 "$K get pod held -o jsonpath='{.spec.nodeName}'") || unreadable "the held pod's nodeName"
assert_eq "…and it is not scheduled" "" "$held_on"

# --- the worker cannot release itself -------------------------------------------
self=$(on cp2 "$ROOT/bin/kubectl --kubeconfig $ROOT/kubeconfig/kubelet.kubeconfig taint node cp2 $TAINT:NoSchedule-" 2>&1 || true)
assert_contains "NodeRestriction refuses the worker's own credential a taint edit" "not allowed to modify taints" "$self"
if tainted; then pass "the worker is still tainted after its own attempt"; else fail "the worker's own credential removed its taint"; fi

# --- the worker cannot mark itself a control plane ------------------------------
# Workloads that must run only on control planes select the control-plane
# label, so the worker's own credential must not set it, on the Node or through
# its status: the stratum-node-control-plane-label policy refuses Stratum's
# label, and NodeRestriction the Kubernetes role label. The API server enforces
# the policy a moment after a control plane applies it, so the wait is a dry run
# that leaves no label behind while the policy is not enforced yet.
cp1_labels=$(on cp1 "$K get node cp1 -o jsonpath='{.metadata.labels}'" 2>/dev/null) || unreadable "cp1's labels"
assert_contains "the control plane carries Stratum's control-plane label" '"stratum.ciq.com/control-plane":"true"' "$cp1_labels"
assert_contains "…and the Kubernetes role label" '"node-role.kubernetes.io/control-plane":""' "$cp1_labels"
KUBELET="$ROOT/bin/kubectl --kubeconfig $ROOT/kubeconfig/kubelet.kubeconfig"
policy_refuses() {
  local out
  out=$(on cp2 "$KUBELET label node cp2 stratum.ciq.com/control-plane=true --dry-run=server" 2>&1 || true)
  grep -qF stratum-node-control-plane-label <<<"$out"
}
wait_for "the control-plane label policy to refuse the worker" 300 policy_refuses ||
  fail "the stratum-node-control-plane-label policy never refused the worker"
self=$(on cp2 "$KUBELET label node cp2 stratum.ciq.com/control-plane=true" 2>&1 || true)
assert_contains "the policy refuses the worker's own credential Stratum's control-plane label" "stratum-node-control-plane-label" "$self"
# kubectl patch --subresource=status reads nodes/status first, which a
# kubelet's credential may not, so the attempt PUTs the edited Node instead.
self=$(on cp2 "$KUBELET get node cp2 -o json | sed 's|\"labels\": {|\"labels\": {\"stratum.ciq.com/control-plane\": \"true\",|' | $KUBELET replace --raw /api/v1/nodes/cp2/status -f -" 2>&1 || true)
assert_contains "…and the same label through the Node's status" "stratum-node-control-plane-label" "$self"
self=$(on cp2 "$KUBELET label node cp2 node-role.kubernetes.io/control-plane=" 2>&1 || true)
assert_contains "NodeRestriction refuses the worker's own credential the role label" "is not allowed to modify labels" "$self"
cp2_labels=$(labels) || unreadable "cp2's labels"
if grep -qF -e '"stratum.ciq.com/control-plane"' -e '"node-role.kubernetes.io/control-plane"' <<<"$cp2_labels"; then
  fail "the worker carries a control-plane label after its own attempts: $cp2_labels"
else
  pass "the worker carries no control-plane label"
fi

# --- release, and the pod runs --------------------------------------------------
out=$(on cp1 "/dist/stratum node release cp2 --by inttest" 2>&1) || fail "stratum node release failed: $out"
if tainted; then fail "release left the taint: $(taints)"; else pass "release removed the startup taint"; fi
verified=$(annotation verified)
if [[ $verified =~ ^inttest@[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z$ ]]; then
  pass "release recorded who verified the node and when ($verified)"
else
  fail "the verified annotation is '$verified', want inttest@<RFC3339>"
fi
pod_on_cp2() { [[ $(on cp1 "$K get pod held -o jsonpath='{.spec.nodeName} {.status.phase}'" 2>/dev/null) == "cp2 Running" ]]; }
wait_for "the pinned pod to run on the released worker" 180 pod_on_cp2 || fail "held: $(on cp1 "$K get pod held -o wide" 2>&1)"

# --- hold, then release again ---------------------------------------------------
out=$(on cp1 "/dist/stratum node hold cp2 --reason burn-in --by inttest" 2>&1) || fail "stratum node hold failed: $out"
if tainted; then pass "hold put the taint back"; else fail "hold did not taint the node: $(taints)"; fi
assert_contains "hold recorded who held the node" "inttest@" "$(annotation held)"
assert_eq "hold recorded the reason on its own" "burn-in" "$(annotation held-reason)"
verified=$(annotation verified) || unreadable "cp2's verified annotation"
assert_eq "hold removed the verified record" "" "$verified"
out=$(on cp1 "/dist/stratum node release cp2 --by inttest" 2>&1) || fail "release after hold failed: $out"
held=$(annotation held) || unreadable "cp2's held annotation"
held_reason=$(annotation held-reason) || unreadable "cp2's held-reason annotation"
assert_eq "release cleared the hold" " " "$held $held_reason"

# --- a restarted worker does not taint itself again -----------------------------
renewed() { on cp1 "$K -n kube-node-lease get lease cp2 -o jsonpath='{.spec.renewTime}'" 2>/dev/null; }
heartbeat() { on cp1 "$K get node cp2 -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].lastHeartbeatTime}'" 2>/dev/null; }
# restart_worker stops cp2's container and starts the worker again with $@.
# The Lease and heartbeat are read after the stop: the old kubelet can renew
# while it shuts down, so only a renewal after this one is the restarted
# kubelet's. The Lease renews apart from the Node's status, and the Node can
# stay Ready through a short stop, so it also waits for the restarted
# kubelet's first status heartbeat.
restart_worker() {
  local lease_before heartbeat_before
  docker stop -t 5 "$HA_PREFIX-cp2" >/dev/null
  lease_before=$(renewed)
  heartbeat_before=$(heartbeat)
  [[ -n $heartbeat_before ]] || { fail "no Ready heartbeat on cp2 before the restart"; done_testing; exit 1; }
  docker start "$HA_PREFIX-cp2" >/dev/null
  on cp2 ": > /tmp/stratum.log"
  node_up cp2 --worker "$@"
  wait_for "the worker to restart" 600 node_started cp2 || { node_log cp2; exit 1; }
  lease_moved() { local now; now=$(renewed); [[ -n $now && $now != "$lease_before" ]]; }
  wait_for "the restarted kubelet to renew its Lease" 300 lease_moved || { node_log cp2; exit 1; }
  heartbeat_moved() { local now; now=$(heartbeat); [[ -n $now && $now != "$heartbeat_before" ]]; }
  wait_for "the restarted kubelet to post the Node's status" 300 heartbeat_moved || { node_log cp2; exit 1; }
  wait_for "2 nodes Ready again" 600 ready_at_least cp1 2 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
}
restart_worker
if tainted; then fail "the restarted worker put its startup taint back: $(taints)"; else pass "a restart does not re-arm the startup taint"; fi
assert_contains "the restarted worker keeps its zone label" '"topology.kubernetes.io/zone":"rack-1"' "$(labels)"
assert_contains "…and the verified record" "inttest@" "$(annotation verified)"

# --- labels the worker stopped declaring leave its Node -------------------------
# A label another writer set is not the worker's, so neither a replacement nor
# a clear removes it; node.yaml's record of the labels the worker applied
# follows what it declares. A failed read of node.yaml fails, never reads as
# an empty record, and the record is trimmed only after the prune lands, so
# its checks wait for it.
applied() {
  local rec
  rec=$(on cp2 "cat $ROOT/config/node.yaml") || return 1
  awk '/^appliedNodeLabels:/ { f = 1; next } f && /^- / { print $2; next } { f = 0 }' <<<"$rec" | paste -sd, -
}
records() { local got; got=$(applied) && [[ $got == "$1" ]]; }
record=$(applied) || unreadable "cp2's node.yaml"
on cp1 "$K label node cp2 inttest.stratum.ciq.com/owner=other --overwrite" >/dev/null || fail "could not label cp2 from cp1"
assert_eq "node.yaml records the zone label the worker applied" "topology.kubernetes.io/zone" "$record"

restart_worker --node-label inttest.stratum.ciq.com/pool=a
has_pool() { labels | grep -q '"inttest.stratum.ciq.com/pool":"a"'; }
wait_for "the replacement label" 120 has_pool || fail "no pool label after --node-label: $(labels)"
# A failed read is never taken for a label that is gone.
lacks() { local l; l=$(labels) && [[ -n $l ]] && ! grep -qF "\"$1\"" <<<"$l"; }
zone_gone() { lacks topology.kubernetes.io/zone; }
wait_for "the replaced zone label to leave the Node" 120 zone_gone || fail "the zone label stayed after --node-label replaced it: $(labels)"
assert_contains "a replacement keeps the label another writer set" '"inttest.stratum.ciq.com/owner":"other"' "$(labels)"
wait_for "node.yaml to record only the replacement" 60 records inttest.stratum.ciq.com/pool || true
record=$(applied) || unreadable "cp2's node.yaml"
assert_eq "node.yaml records only the replacement" "inttest.stratum.ciq.com/pool" "$record"

restart_worker --clear-node-labels
pool_gone() { lacks inttest.stratum.ciq.com/pool; }
wait_for "the cleared label to leave the Node" 120 pool_gone || fail "the pool label stayed after --clear-node-labels: $(labels)"
assert_contains "a clear keeps the label another writer set" '"inttest.stratum.ciq.com/owner":"other"' "$(labels)"
assert_contains "…and the runtime handler label" '"runtime.stratum.ciq.com/fake":"true"' "$(labels)"
wait_for "node.yaml to record no applied labels" 60 records "" || true
record=$(applied) || unreadable "cp2's node.yaml"
assert_eq "node.yaml records no applied labels after a clear" "" "$record"

done_testing
