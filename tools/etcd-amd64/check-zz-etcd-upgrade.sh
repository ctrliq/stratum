#!/usr/bin/env bash
# ske-inttest: previous=v1.37.4-stratum.0-rc.1
# Temporary: published release -> this build -> rollback, with etcd data checked at each step.
. "$(dirname "$0")/harness.sh"
. "$(dirname "$0")/etcd-data.sh"
# The version this checkout pins; the container mounts build/ at /build.
NEW_ETCD=$(sed -n 's/^etcd_version *= *//p' "$(dirname "$0")/../build/versions.mk")
run() { bash -c "$1"; }

STRATUM=/usr/local/bin/stratum
cp /dist/stratum-previous "$STRATUM"; chmod 0755 "$STRATUM"
sha() { sha256sum "$1" | cut -d' ' -f1; }
echo "previous: $("$STRATUM" version | head -1)"; echo "under test: $(/dist/stratum version | head -1)"

start_cluster
trap finish EXIT
wait_for "node registration" 120 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"

etcd_status() { "$STRATUM" etcdctl endpoint status -w json 2>/dev/null | python3 -c 'import json,sys; s=json.load(sys.stdin)[0]["Status"]; print(s["version"], s.get("storageVersion",""))'; }
etcd_image() { sed -n 's/.*image: *//p' "$ROOT/config/manifests/etcd.yaml"; }
etcd_runs() { [[ $(etcd_status) == "$1 "* ]]; }
ready() {
  wait_for "apiserver healthy" 300 sh -c "$K get --raw /healthz 2>/dev/null | grep -qx ok"
  wait_for "etcd mirror pod Ready" 300 sh -c "$K get pod -n kube-system etcd-$node -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' | grep -qx True"
  wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
}
ready
old=$(etcd_status); old_image=$(etcd_image)
echo "before: etcd $old, image $old_image"
write_set a 300
a=$(digest a)
assert_eq "set a written on the published release" 301 "${a%% *}"

if ! out=$(timeout 900 "$STRATUM" upgrade --from /dist/stratum --soak 10 2>&1); then
  echo "$out" | tail -40; fail "upgrade failed"; done_testing; exit 1
fi
pass "upgrade finished"
assert_eq "installed stratum is this build" "$(sha /dist/stratum)" "$(sha "$STRATUM")"
wait_for "etcd to run $NEW_ETCD" 300 etcd_runs "$NEW_ETCD"
ready
echo "after upgrade: etcd $(etcd_status), image $(etcd_image)"
assert_eq "etcd version after the upgrade" "$NEW_ETCD" "$(etcd_status | cut -d' ' -f1)"
assert_eq "set a unchanged after the upgrade (count, uid, resourceVersion, data)" "$a" "$(digest a)"
write_set b 100
b=$(digest b)
assert_eq "set b written on the new etcd" 101 "${b%% *}"

"$STRATUM" rollback --dry-run || fail "rollback --dry-run failed"
if ! out=$("$STRATUM" rollback --soak 5 2>&1); then
  echo "$out" | tail -40; fail "rollback failed"; done_testing; exit 1
fi
pass "rollback finished"
assert_eq "installed stratum is the published release" "$(sha /dist/stratum-previous)" "$(sha "$STRATUM")"
wait_for "etcd to run ${old%% *}" 300 etcd_runs "${old%% *}"
ready
echo "after rollback: etcd $(etcd_status), image $(etcd_image)"
assert_eq "etcd version and storage version after the rollback" "$old" "$(etcd_status)"
assert_eq "set a unchanged after the rollback" "$a" "$(digest a)"
assert_eq "set b, written after the upgrade, unchanged after the rollback" "$b" "$(digest b)"
write_set c 20
assert_eq "the rolled-back cluster takes writes" 21 "$(digest c | cut -d' ' -f1)"
bad='"level":"(panic|fatal)"|found data inconsistency| F (panic|fatal error):'
assert_eq "no etcd alarm raised" "" "$("$STRATUM" etcdctl alarm list 2>/dev/null)"
if cat /var/log/pods/kube-system_etcd-*/etcd/*.log | grep -E "$bad" | head -5 | grep .; then
  fail "etcd logged a panic, a fatal error or an inconsistency"
else
  pass "no panic, fatal error or inconsistency in the rolled-back etcd's log (etcd-report.txt covers every pod)"
fi
done_testing
