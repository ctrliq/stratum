#!/usr/bin/env bash
# ske-inttest: previous=unset
# Temporary: published release -> this build -> rollback, with etcd data checked at each step.
. "$(dirname "$0")/harness.sh"
. "$(dirname "$0")/etcd-data.sh"
# The version this checkout pins; the container mounts build/ at /build.
NEW_ETCD=$(sed -n 's/^etcd_version *= *//p' "$(dirname "$0")/../build/versions.mk")
[[ $NEW_ETCD =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "no etcd_version"; exit 1; }
run() { bash -c "$1"; }

STRATUM=/usr/local/bin/stratum
cp /dist/stratum-previous "$STRATUM"; chmod 0755 "$STRATUM"
ctl() { "$STRATUM" etcdctl "$@" 2>/dev/null; }
echo "previous: $("$STRATUM" version | head -1)"; echo "under test: $(/dist/stratum version | head -1)"

# The etcd logs and exit statuses, printed for publish.py before anything is torn down.
trap 'bash /inttest/node-evidence.sh dump single || true; finish' EXIT
start_cluster
# Only now: its short-lived processes would stop start_cluster's setup_cgroups emptying the root cgroup.
# Nothing has replaced an etcd yet, so nothing is lost by starting late.
bash /inttest/node-evidence.sh watch </dev/null >/dev/null 2>&1 &
wait_for "node registration" 120 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"

ready() {
  wait_for "apiserver healthy" 300 sh -c "$K get --raw /healthz 2>/dev/null | grep -qx ok"
  wait_for "etcd mirror pod Ready" 300 sh -c "$K get pod -n kube-system etcd-$node -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' | grep -qx True"
  wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
}
running() { verdict "$1-running-single" wait_for "etcd running, never restarted" 60 etcd_running "$node"; }
same_file() { local want; want=$(sha "$1") && out_is "$want" sha "$STRATUM"; }
stratum_step() {  # SECONDS stratum-arguments...
  local out limit=$1; shift
  out=$(timeout "$limit" "$STRATUM" "$@" 2>&1) || { echo "$out" | tail -40; return 1; }
}
ready

previous_etcd() { local re='^[0-9]+\.[0-9]+\.[0-9]+ [0-9]+\.[0-9]+\.[0-9]+$'; old=$(etcd_status) && [[ $old =~ $re ]]; }
verdict previous-etcd previous_etcd; (( OK )) || exit 1
running previous
verdict set-a-written written a 300; (( OK )) || exit 1
a=$DIGEST

verdict upgrade stratum_step 900 upgrade --from /dist/stratum --soak 10; (( OK )) || exit 1
verdict upgraded-binary same_file /dist/stratum
verdict upgraded-etcd wait_for "etcd to run $NEW_ETCD" 300 version_is "$NEW_ETCD"
ready
running upgraded
verdict upgraded-data-a out_is "$a" digest a
verdict set-b-written written b 100
b=$DIGEST
verdict upgraded-alarms no_alarms

verdict rollback-dry-run stratum_step 300 rollback --dry-run
verdict rollback stratum_step 900 rollback --soak 5; (( OK )) || exit 1
verdict rolled-back-binary same_file /dist/stratum-previous
rolled_back_etcd() { wait_for "etcd to run ${old%% *}" 300 version_is "${old%% *}" && out_is "$old" etcd_status; }
verdict rolled-back-etcd rolled_back_etcd
ready
verdict rolled-back-data-a out_is "$a" digest a
verdict rolled-back-data-b out_is "$b" digest b
verdict set-c-written written c 20
verdict rolled-back-alarms no_alarms
running rolled-back
done_testing
