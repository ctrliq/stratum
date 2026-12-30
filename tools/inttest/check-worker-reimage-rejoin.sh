#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A worker that is reinstalled and joins again under the name its Node still
# holds takes no new workloads until a control plane releases it.
#
# Its kubelet registers onto the Node that is already there, and a kubelet
# applies its taints only when it creates the Node, so the taint the join
# declares never lands. The join does stop first: a join token may not take a
# registered name, so the bootstrap CSR waits for a person. That approval is
# where the operator holds the node, behind the taint `stratum node hold`
# adds. It holds once: a node released while the approved CSR still exists
# must stay released.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

TAINT=stratum.ciq.com/unverified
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
node_uid() { on cp1 "$K get node cp2 -o jsonpath='{.metadata.uid}'" 2>/dev/null; }
unreadable() { fail "could not read $1"; done_testing; exit 1; }

# worker_join_line — a fresh worker token, copied to cp2, and the CA pin, as
# TOKEN_FILE and CAHASH.
worker_join_line() {
  local out line _
  for _ in 1 2 3 4 5 6; do
    out=$(on cp1 "/dist/stratum token create --server https://$HA_VIP:6443" 2>&1) && break
    sleep 10
  done
  line=$(grep -F -- '--worker' <<<"$out" | head -1 || true)
  [[ -n $line ]] || { fail "token create never succeeded: $out"; done_testing; exit 1; }
  read -r TOKEN_FILE CAHASH < <(python3 -c '
import shlex, sys
a = shlex.split(sys.stdin.read())
print(a[a.index("--token-file") + 1], a[a.index("--discovery-token-ca-cert-hash") + 1])
' <<<"$line") || { fail "no parseable worker join line in token output"; done_testing; exit 1; }
  copy_secret "$TOKEN_FILE" cp1 cp2
}

# pending_rejoin — the name of the undecided bootstrap CSR the operator
# recorded as asking for cp2, and why it waits, tab-separated; nothing when
# there is none yet.
pending_rejoin() {
  on cp1 "$K get csr -o json" 2>/dev/null | python3 -c '
import json, sys
for c in json.load(sys.stdin)["items"]:
    a = c["metadata"].get("annotations", {})
    if a.get("stratum.ciq.com/requested-node") == "cp2" and not c.get("status", {}).get("conditions"):
        print(c["metadata"]["name"] + "\t" + a.get("stratum.ciq.com/node-client-pending", ""))
        break
'
}
has_pending_rejoin() { [[ -n $(pending_rejoin) ]]; }

# The worker's TLS bootstrap status lines (internal/cluster/bootstrapstatus.go) in its log.
STATUS_LINES='^stratum: (this host.s join token|cannot list certificate signing requests|certificate request |[0-9]+ requests for node|the certificate signing request list|no certificate request )'
# count_in_log GREP_FLAG PATTERN — matching lines in cp2's log; fails, rather
# than prints 0, when grep cannot read the log (grep exits 2).
count_in_log() {
  local n
  n=$(on cp2 "grep -c $1 -e $(printf %q "$2") /tmp/stratum.log; [ \$? -le 1 ]") && [[ $n =~ ^[0-9]+$ ]] || return 1
  echo "$n"
}
status_lines() { count_in_log -E "$STATUS_LINES"; }

node_up cp1
wait_for "cp1 to start" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "the VIP to answer" 300 api_via "$HA_VIP" cp1 || { node_log cp1; exit 1; }
pass "cp1 up"

worker_join_line
node_up cp2 --worker --server "https://$HA_VIP:6443" --token-file "$TOKEN_FILE" \
  --discovery-token-ca-cert-hash "$CAHASH" --node-ip "$(ip_of cp2)"
wait_for "the worker to start" 600 node_started cp2 || { node_log cp2; exit 1; }
wait_for "2 nodes Ready" 600 ready_at_least cp1 2 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
pass "cp2 joined as a worker"
if tainted; then fail "the first join is tainted, so the hold below would prove nothing: $(taints)"; done_testing; exit 1; fi
uid_before=$(node_uid)
[[ -n $uid_before ]] || unreadable "cp2's Node UID"

# --- reinstall the worker, leaving its Node -------------------------------------
# Stopping the container ends every process and mount of the node; removing the
# data, config and kubelet directories is the disk a reinstall gives back. The
# cluster is told nothing, so the Node, and the claim on its name, stay.
docker stop -t 5 "$HA_PREFIX-cp2" >/dev/null
docker start "$HA_PREFIX-cp2" >/dev/null
on cp2 "find $ROOT -mindepth 1 -maxdepth 1 -exec rm -rf {} + && rm -rf /etc/stratum /var/lib/kubelet && : > /tmp/stratum.log" ||
  { fail "could not wipe cp2"; done_testing; exit 1; }
if on cp2 "test -e $ROOT/config/node.yaml"; then fail "the wipe left cp2's node state"; done_testing; exit 1; fi
assert_eq "the reinstalled worker's Node is still registered" "$uid_before" "$(node_uid)"

# --- the rejoin waits for a person ----------------------------------------------
# The rejoin declares the startup taint, as a build with default join taints
# does for a join that names none.
worker_join_line
node_up cp2 --worker --server "https://$HA_VIP:6443" --token-file "$TOKEN_FILE" \
  --discovery-token-ca-cert-hash "$CAHASH" --node-ip "$(ip_of cp2)" \
  --node-taint "$TAINT=true:NoSchedule"
wait_for "the rejoin's CSR to be left pending" 300 has_pending_rejoin || { node_log cp2; on cp1 "$K get csr" || true; exit 1; }
IFS=$'\t' read -r csr why <<<"$(pending_rejoin)"
# Which refusal it records depends on whether the first join's CSR is still
# there, so only the name is asserted.
assert_contains "the operator leaves a join token's CSR for a registered name to a person" "cp2" "$why"
# The worker polls every 15 seconds and prints the operator's reason once it is on the CSR.
waiting_line="stratum: certificate request $csr for node cp2 is waiting: $why."
worker_says_why() { on cp2 "grep -qF -e $(printf %q "$waiting_line") /tmp/stratum.log" 2>/dev/null; }
wait_for "the worker to print its CSR and the operator's reason" 90 worker_says_why ||
  { fail "the worker never printed: $waiting_line"; node_log cp2; }
if tainted; then fail "a pending CSR alone held the node: $(taints)"; else pass "a CSR nobody approved does not hold the node"; fi

# --- approving it holds the node ------------------------------------------------
lines_before=$(status_lines) || unreadable "cp2's log"
# The worker printed its waiting line above, so 0 means STATUS_LINES no longer matches it.
[[ $lines_before -gt 0 ]] || { fail "no line in cp2's log matches STATUS_LINES"; done_testing; exit 1; }
out=$(on cp1 "$K certificate approve $csr" 2>&1) || { fail "could not approve $csr: $out"; done_testing; exit 1; }
approved_at=$SECONDS
held_by_operator() { [[ $(annotation held) == stratum-operator@* ]]; }
wait_for "the operator to hold the rejoined node" 180 held_by_operator || fail "no hold by the operator: held='$(annotation held)' taints=$(taints)"
assert_contains "the rejoined node carries the startup taint" \
  "{\"effect\":\"NoSchedule\",\"key\":\"$TAINT\",\"value\":\"true\"}" "$(taints)"
assert_contains "the hold names the CSR that was approved" "$csr" "$(annotation held-reason)"
wait_for "the reinstalled worker to start" 600 node_started cp2 || { node_log cp2; exit 1; }
wait_for "2 nodes Ready again" 600 ready_at_least cp1 2 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
assert_eq "the worker rejoined onto the Node that was there" "$uid_before" "$(node_uid)"
# A worker still without its certificate says so 60 seconds (the grace) after a
# 15-second poll first sees the approval; two polls past the grace leave room for
# a slow list.
wait_left=$((approved_at + 90 - SECONDS))
if ((wait_left > 0)); then sleep "$wait_left"; fi
lines_after=$(status_lines) || unreadable "cp2's log"
assert_eq "the worker prints no TLS bootstrap status after its request is approved" "$lines_before" "$lines_after"
no_cert=$(count_in_log -F "but this host has no certificate") || unreadable "cp2's log"
assert_eq "the worker never says its approved request left it without a certificate" 0 "$no_cert"

on cp1 "$K run held --image=$BB --restart=Never --overrides='{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"cp2\"},\"terminationGracePeriodSeconds\":0}}' --command -- sleep 3600" >/dev/null
unschedulable() { on cp1 "$K get pod held -o jsonpath='{.status.conditions[?(@.type==\"PodScheduled\")].message}'" 2>/dev/null; }
pending_for_taint() { unschedulable | grep -q "untolerated taint"; }
wait_for "the pinned pod to be refused for the taint" 120 pending_for_taint || true
assert_contains "a pod pinned to the rejoined worker stays Pending for the taint" "untolerated taint" "$(unschedulable)"

# --- a release stays released ---------------------------------------------------
out=$(on cp1 "/dist/stratum node release cp2 --by inttest" 2>&1) || fail "stratum node release failed: $out"
if tainted; then fail "release left the taint: $(taints)"; else pass "release removed the hold"; fi
pod_on_cp2() { [[ $(on cp1 "$K get pod held -o jsonpath='{.spec.nodeName} {.status.phase}'" 2>/dev/null) == "cp2 Running" ]]; }
wait_for "the pinned pod to run on the released worker" 180 pod_on_cp2 ||
  fail "held: $(on cp1 "$K get pod held -o wide" 2>&1); scheduler: $(unschedulable); taints: $(taints)"
# The approved CSR outlives the release, and the leading operator reads it
# again every 20 seconds: three passes go by before the node is read again.
approved=$(on cp1 "$K get csr $csr -o jsonpath='{.status.conditions[*].type}'" 2>/dev/null) || unreadable "CSR $csr"
assert_contains "the approved CSR is still there after the release" "Approved" "$approved"
sleep 75
if tainted; then fail "the operator held the released node again: $(taints)"; else pass "the node is held once for one approval"; fi
assert_contains "…and it keeps its verified record" "inttest@" "$(annotation verified)"

done_testing
