#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# cilium-operator, local-path-provisioner and the dashboard never run on a
# worker: the credentials they hold amount to cluster-admin, and root on a node
# holds those of every pod there. Two control planes and a worker: the pods stay
# on control planes through a drain and a reboot, wait rather than take the
# worker when no control plane is schedulable, and local-path still provisions
# on the worker, through a helper pod that holds no rights.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

BB=$("$(dirname "$0")/../mirror-images.sh" --list | grep '/busybox:' | cut -d@ -f1)
ADDONS="kube-system/cilium-operator local-path-storage/local-path-provisioner stratum-dashboard/stratum-dashboard"
bail() { fail "$1"; done_testing; exit 1; }

ha_seed_up
ha_join cp2
wait_for "etcd to reach 2 started voters" 300 etcd_at_least cp1 2 || { node_log cp2; exit 1; }
for _ in 1 2 3 4 5 6; do
  out=$(on cp1 "/dist/stratum token create --server https://$HA_VIP:6443" 2>&1) && break
  sleep 10
done
# `|| true`: under pipefail a grep that finds no --worker line would end the
# script here, before the error below could say why.
line=$(grep -F -- '--worker' <<<"$out" | head -1 || true)
[[ -n $line ]] || bail "token create never succeeded: $out"
read -r token cahash < <(python3 -c '
import shlex, sys
a = shlex.split(sys.stdin.read())
print(a[a.index("--token") + 1], a[a.index("--discovery-token-ca-cert-hash") + 1])
' <<<"$line") || bail "no parseable worker join line in token output"
node_up cp3 --worker --server "https://$HA_VIP:6443" --token "$token" \
  --discovery-token-ca-cert-hash "$cahash" --node-ip "$(ip_of cp3)"
wait_for "the worker to start" 600 node_started cp3 || { node_log cp3; exit 1; }
wait_for "3 nodes Ready" 600 ready_at_least cp1 3 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
pass "cp1 and cp2 are control planes, cp3 is a worker"

# rows [kubectl flags] prints "<namespace>/<pod> <node> <phase> <deleted at>"
# for each of the three add-ons' pods.
rows() {
  local out
  out=$(on cp1 "$K get pods -A $* -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.spec.nodeName} {.status.phase} {.metadata.deletionTimestamp}{\"\\n\"}{end}'" 2>/dev/null) || return 1
  grep -E '^(kube-system/cilium-operator|local-path-storage/local-path-provisioner|stratum-dashboard/stratum-dashboard)-' <<<"$out" || true
}
# running_on NODES: every add-on is rolled out, on one of NODES (a|b).
running_on() {
  local a got
  for a in $ADDONS; do
    on cp1 "$K -n ${a%/*} rollout status deploy/${a#*/} --timeout=5s" || return 1
  done
  got=$(rows) || return 1
  for a in $ADDONS; do
    grep -qE "^$a-[^ ]+ ($1) Running $" <<<"$got" || return 1
  done
}
# A failed read fails, and is never taken for an empty worker.
off_the_worker() {  # when
  local got
  got=$(rows --field-selector spec.nodeName=cp3) || { fail "could not list the worker's pods $1"; return 0; }
  assert_eq "no add-on pod is on the worker $1" "" "$got"
}

wait_for "the add-ons to run on control planes" 600 running_on 'cp1|cp2' || fail "the add-ons are not all running on control planes: $(rows)"
off_the_worker "after the join"

# --- drain ----------------------------------------------------------------------
drain() { on cp1 "$K drain $1 --ignore-daemonsets --delete-emptydir-data --force --timeout=300s" 2>&1; }
out=$(drain cp1) || bail "could not drain cp1: $out"
wait_for "the add-ons to run on cp2" 300 running_on cp2 || fail "the add-ons did not all move to cp2: $(rows)"
off_the_worker "after cp1's drain"

# --- no control plane is schedulable --------------------------------------------
# The worker is the only node with room, so an add-on that may run there does.
out=$(drain cp2) || bail "could not drain cp2: $out"
all_unschedulable() {
  local a out
  for a in $ADDONS; do
    out=$(on cp1 "$K -n ${a%/*} get pods -o jsonpath='{range .items[*]}{.metadata.name} {.status.phase} {.status.conditions[?(@.type==\"PodScheduled\")].reason}{\"\\n\"}{end}'") || return 1
    grep -qE "^${a#*/}-[^ ]+ Pending Unschedulable$" <<<"$out" || return 1
  done
}
wait_for "the add-ons to wait for a control plane" 300 all_unschedulable || fail "the add-ons are not all waiting: $(rows)"
off_the_worker "with both control planes cordoned"
on cp1 "$K uncordon cp2" >/dev/null || bail "could not uncordon cp2"
wait_for "the add-ons to run on cp2 again" 300 running_on cp2 || fail "the add-ons did not come back on cp2: $(rows)"
on cp1 "$K uncordon cp1" >/dev/null || bail "could not uncordon cp1"

# --- reboot of the control plane that runs them ---------------------------------
renewed() { on cp1 "$K -n kube-node-lease get lease cp2 -o jsonpath='{.spec.renewTime}'" 2>/dev/null; }
before=$(renewed) || bail "could not read cp2's Lease"
docker stop -t 5 "$HA_PREFIX-cp2" >/dev/null
docker start "$HA_PREFIX-cp2" >/dev/null
on cp2 ": > /tmp/stratum.log"
node_up cp2
wait_for "cp2 to start again" 600 node_started cp2 || { node_log cp2; exit 1; }
wait_for "cp2's own apiserver to serve" 300 api_via "$(ip_of cp2)" cp1 || { node_log cp2; pod_logs cp2; exit 1; }
lease_moved() { local now; now=$(renewed) && [[ -n $now && $now != "$before" ]]; }
wait_for "the restarted kubelet to renew its Lease" 300 lease_moved || { node_log cp2; exit 1; }
wait_for "3 nodes Ready again" 600 ready_at_least cp1 3 || { on cp1 "$K get nodes -o wide" || true; exit 1; }
wait_for "the add-ons to run on control planes after the reboot" 600 running_on 'cp1|cp2' ||
  fail "the add-ons are not all running on control planes after the reboot: $(rows)"
off_the_worker "after cp2's reboot"

# --- a volume on the worker -----------------------------------------------------
# The provisioner makes the volume's directory through a helper pod on the
# worker, and deletes the pod at once, so a watch records it.
docker exec -d "$HA_PREFIX-cp1" bash -c "timeout 600 $K -n local-path-storage get pods -w --no-headers \
  -o 'custom-columns=NAME:.metadata.name,NODE:.spec.nodeName,ACCOUNT:.spec.serviceAccountName,VOLUMES:.spec.volumes[*].name' \
  >/tmp/helpers.log 2>&1"
watching() { on cp1 "grep -q '^local-path-provisioner-' /tmp/helpers.log"; }
wait_for "the watch on local-path's pods" 60 watching || bail "the watch on local-path's pods never started"
on cp1 "$K apply -f -" >/dev/null <<YAML || bail "could not create the volume's pod"
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: on-worker, namespace: default}
spec: {accessModes: [ReadWriteOnce], storageClassName: local-path, resources: {requests: {storage: 1Mi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: on-worker, namespace: default}
spec:
  nodeSelector: {kubernetes.io/hostname: cp3}
  terminationGracePeriodSeconds: 0
  containers:
  - name: main
    image: $BB
    command: [sh, -c, "echo ok >/data/probe && sleep 3600"]
    volumeMounts: [{name: data, mountPath: /data}]
  volumes: [{name: data, persistentVolumeClaim: {claimName: on-worker}}]
YAML
wrote() { on cp1 "$K exec on-worker -- cat /data/probe" 2>/dev/null | grep -qx ok; }
if wait_for "a pod on the worker to write to its volume" 300 wrote; then
  pass "local-path provisions a volume on the worker"
else
  fail "no volume on the worker: $(on cp1 "$K describe pod/on-worker pvc/on-worker" 2>&1 | tail -20)"
fi
helper=$(on cp1 "cat /tmp/helpers.log" | awk '/^helper-pod-create-/ && $2 == "cp3" {print $3, $4}' | sort -u || true)
assert_contains "the helper pod on the worker runs under the default account" "default " "$helper"
if [[ -z $helper || $helper == *local-path-provisioner-service-account* || $helper == *kube-api-access* ]]; then
  fail "a helper pod on the worker holds the provisioner's account or a token, or none was seen: '$helper'"
else
  pass "…and mounts no token"
fi
can=$(on cp1 "$K auth can-i create pods -n local-path-storage --as system:serviceaccount:local-path-storage:default" 2>/dev/null || true)
assert_eq "the default account may not create pods" no "$can"

done_testing
