#!/usr/bin/env bash
# ske-inttest: topology=ha3 previous=v1.37.4-stratum.0-rc.1
# Temporary: three controllers on the published release -> cluster upgrade to this build -> rollback
# node by node, with etcd data checked at each step.
. "$(dirname "$0")/harness-ha.sh"
. "$(dirname "$0")/etcd-data.sh"
# The version this checkout pins; this script runs on the docker client host.
NEW_ETCD=$(sed -n 's/^etcd_version *= *//p' "$(dirname "$0")/../../build/versions.mk")
run() { on cp1 "$1"; }
trap finish EXIT

# The harness starts nodes from /dist/stratum; these start from the published release, installed.
INSTALLED=/usr/local/bin/stratum
eval "$(declare -f node_up | sed "s#/dist/stratum up#$INSTALLED up#")"
eval "$(declare -f ha_seed_up | sed "s#/dist/stratum token#$INSTALLED token#")"
eval "$(declare -f etcd_started | sed "s#/dist/stratum etcdctl#$INSTALLED etcdctl#")"
for n in $HA_NODES; do on "$n" "install -m 0755 /dist/stratum-previous $INSTALLED"; done

ha_bring_up
echo "previous: $(on cp1 "/dist/stratum-previous version | head -1")"
prev_sha=$(on cp1 "sha256sum /dist/stratum-previous | cut -d' ' -f1")
new_sha=$(on cp1 "sha256sum /dist/stratum | cut -d' ' -f1")

ctl() { on "$1" "$INSTALLED etcdctl $2" 2>/dev/null; }
# member -> "version storageVersion", for every member
versions() { ctl cp1 "endpoint status --cluster -w json" | python3 -c 'import json,sys; print(",".join(sorted(s["Status"]["version"]+"/"+s["Status"].get("storageVersion","") for s in json.load(sys.stdin))))'; }
# every member hashes its own copy of the keyspace at one revision
same_hash() {
  local rev
  rev=$(ctl cp1 "endpoint status -w json" | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["Status"]["header"]["revision"])')
  ctl cp1 "endpoint hashkv --cluster --rev=$rev -w json" | python3 -c 'import json,sys; h=[m["HashKV"]["hash"] for m in json.load(sys.stdin)]; sys.exit(0 if len(h)==3 and len(set(h))==1 else 1)'
}
image_on() { on "$1" "sed -n 's/.*image: *//p' $ROOT/config/manifests/etcd.yaml"; }
settled() {
  wait_for "3 nodes Ready" 600 ready_at_least cp1 3
  wait_for "3 etcd voters" 300 etcd_at_least cp1 3
  wait_for "every etcd member healthy" 300 on cp1 "$INSTALLED etcdctl endpoint health --cluster"
  local n
  for n in $HA_NODES; do wait_for "$n's apiserver" 300 api_via "$(ip_of "$n")" cp1; done
}
check_data() {  # step, "set=digest"...
  local step=$1 n pair; shift
  for pair in "$@"; do
    for n in $HA_NODES; do
      assert_eq "$step: set ${pair%%=*} through $n's apiserver" "${pair#*=}" "$(digest "${pair%%=*}" "https://$(ip_of "$n"):6443")"
    done
  done
  if wait_for "members to hash alike" 60 same_hash; then pass "$step: all 3 etcd members hash the same"; else fail "$step: etcd members differ"; fi
}

settled
old=$(versions)
echo "before: $old, image $(image_on cp1)"
write_set a 300
a=$(digest a)
assert_eq "set a written on the published release" 301 "${a%% *}"
check_data "published release" "a=$a"

STAGED=$ROOT/upgrade/stratum-next
for n in $HA_NODES; do
  on "$n" "mkdir -p $ROOT/upgrade"; docker cp dist/stratum "$HA_PREFIX-$n:$STAGED" >/dev/null; on "$n" "chmod 0755 $STAGED"
done
K8S=$(on cp1 "$STAGED version --components" | awk '$1=="kubernetes"{print "v"$2}')
if ! out=$(on cp1 "$STAGED upgrade --cluster --from $STAGED --target $K8S --soak 5 --drain-grace 10 --yes" 2>&1); then
  echo "$out" | tail -40; fail "cluster upgrade failed"; done_testing; exit 1
fi
grep -E 'Cluster upgrade complete' <<<"$out" || true
settled
for n in $HA_NODES; do
  assert_eq "$n runs this build" "$new_sha" "$(on "$n" "sha256sum $INSTALLED | cut -d' ' -f1")"
done
new=$(versions)
echo "after upgrade: $new, image $(image_on cp1)"
assert_eq "every member on $NEW_ETCD after the upgrade" "$NEW_ETCD" "$(tr ',' '\n' <<<"$new" | cut -d/ -f1 | sort -u | paste -sd' ' -)"
check_data "after upgrade" "a=$a"
write_set b 100
b=$(digest b)
assert_eq "set b written on the new etcd" 101 "${b%% *}"

i=0
for n in cp1 cp2 cp3; do
  started=$SECONDS
  if ! out=$(on "$n" "$INSTALLED rollback --soak 5" 2>&1); then
    echo "$out" | tail -40; fail "rollback failed on $n"; done_testing; exit 1
  fi
  i=$((i + 1))
  echo "rollback on $n took $((SECONDS - started))s"
  assert_eq "$n is back on the published release" "$prev_sha" "$(on "$n" "sha256sum $INSTALLED | cut -d' ' -f1")"
  settled
  echo "after $i rollback(s): $(versions), $n image $(image_on "$n")"
  check_data "$i of 3 rolled back" "a=$a" "b=$b"
done
assert_eq "every member's version and storage version as before the upgrade" "$old" "$(versions)"
write_set c 20
c=$(digest c)
assert_eq "the rolled-back cluster takes writes" 21 "${c%% *}"
check_data "after rollback writes" "c=$c"

assert_eq "no etcd alarm raised" "" "$(ctl cp1 "alarm list")"
bad='"level":"(panic|fatal)"|found data inconsistency| F (panic|fatal error):'
for n in $HA_NODES; do
  if hits=$(on "$n" "cat /var/log/pods/kube-system_etcd-*/etcd/*.log | grep -E '$bad' | head -3") && [[ -n $hits ]]; then
    echo "$hits" | cut -c1-300; fail "$n: etcd logged a panic, a fatal error or an inconsistency"
  else
    pass "$n: no panic, fatal error or inconsistency in the rolled-back etcd's log (etcd-report.txt covers every pod)"
  fi
done
done_testing
