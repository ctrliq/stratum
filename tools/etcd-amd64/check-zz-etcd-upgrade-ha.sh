#!/usr/bin/env bash
# ske-inttest: topology=ha3 previous=unset
# Temporary: three controllers on the published release -> cluster upgrade to this build -> rollback
# node by node, with etcd data checked at each step.
. "$(dirname "$0")/harness-ha.sh"
. "$(dirname "$0")/etcd-data.sh"
# The version this checkout pins; this script runs on the docker client host.
NEW_ETCD=$(sed -n 's/^etcd_version *= *//p' "$(dirname "$0")/../../build/versions.mk")
[[ $NEW_ETCD =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "no etcd_version"; exit 1; }
run() { on cp1 "$1"; }

# The harness starts nodes from /dist/stratum; these start from the published release, installed.
INSTALLED=/usr/local/bin/stratum
eval "$(declare -f node_up | sed "s#/dist/stratum up#$INSTALLED up#")"
eval "$(declare -f ha_seed_up | sed "s#/dist/stratum token#$INSTALLED token#")"
eval "$(declare -f etcd_started | sed "s#/dist/stratum etcdctl#$INSTALLED etcdctl#")"
ctl() { on cp1 "$INSTALLED etcdctl $*" 2>/dev/null; }

# The etcd logs and exit statuses, printed for publish.py before anything is torn down.
evidence() { local n; for n in $HA_NODES; do on "$n" "bash /inttest/node-evidence.sh dump $n" || true; done; }
trap 'evidence; finish' EXIT
for n in $HA_NODES; do
  on "$n" "install -m 0755 /dist/stratum-previous $INSTALLED"
done

ha_bring_up
# Only now, so as not to disturb the nodes' cgroup setup. Nothing has replaced an etcd yet.
for n in $HA_NODES; do docker exec -d "$HA_PREFIX-$n" bash /inttest/node-evidence.sh watch; done
echo "previous: $(on cp1 "/dist/stratum-previous version | head -1")"
node_sha() { local out; out=$(on "$1" "sha256sum $2") && [[ -n $out ]] && echo "${out%% *}"; }
same_file() { local want; want=$(node_sha "$1" "$2") && out_is "$want" node_sha "$1" "$INSTALLED"; }

image_on() { on "$1" "sed -n 's/.*image: *//p' $ROOT/config/manifests/etcd.yaml"; }
settled() {
  wait_for "3 nodes Ready" 600 ready_at_least cp1 3 || return 1
  wait_for "3 etcd voters" 300 etcd_at_least cp1 3 || return 1
  wait_for "every etcd member healthy" 300 ctl endpoint health --cluster || return 1
  local n
  for n in $HA_NODES; do wait_for "$n's apiserver" 300 api_via "$(ip_of "$n")" cp1 || return 1; done
}
running() {  # step
  local n
  for n in $HA_NODES; do verdict "$1-running-$n" wait_for "$n: etcd running, never restarted" 120 etcd_running "$n"; done
}
check_data() {  # id prefix, set, digest
  local n
  for n in $HA_NODES; do verdict "$1-data-$2-$n" out_is "$3" digest "$2" "https://$(ip_of "$n"):6443"; done
}
check_hash() { verdict "$1-hash" wait_for "members to hash alike" 60 same_hash; }

settled
previous_etcd() {
  local one='[0-9]+\.[0-9]+\.[0-9]+/[0-9]+\.[0-9]+\.[0-9]+'
  old=$(cluster_versions) && [[ $old =~ ^$one,$one,$one$ ]]
}
verdict previous-etcd previous_etcd; (( OK )) || exit 1
running previous
echo "before: $old, image $(image_on cp1)"
verdict set-a-written written a 300; (( OK )) || exit 1
a=$DIGEST
check_data previous a "$a"
check_hash previous

STAGED=$ROOT/upgrade/stratum-next
upgrade_cluster() {
  local n k8s out
  for n in $HA_NODES; do
    on "$n" "mkdir -p $ROOT/upgrade" && docker cp dist/stratum "$HA_PREFIX-$n:$STAGED" >/dev/null &&
      on "$n" "chmod 0755 $STAGED" || return 1
  done
  k8s=$(on cp1 "$STAGED version --components" | awk '$1=="kubernetes"{print "v"$2}') && [[ -n $k8s ]] || return 1
  out=$(on cp1 "$STAGED upgrade --cluster --from $STAGED --target $k8s --soak 5 --drain-grace 10 --yes" 2>&1) ||
    { echo "$out" | tail -40; return 1; }
}
verdict upgrade upgrade_cluster; (( OK )) || exit 1
settled
for n in $HA_NODES; do verdict "upgraded-binary-$n" same_file "$n" /dist/stratum; done
all_on_new() {
  local got one="${NEW_ETCD//./\\.}/[0-9.]+"
  got=$(cluster_versions) && [[ $got =~ ^$one,$one,$one$ ]]
}
verdict upgraded-etcd all_on_new
echo "after upgrade: $(cluster_versions), image $(image_on cp1)"
running upgraded
check_data upgraded a "$a"
check_hash upgraded
verdict set-b-written written b 100
b=$DIGEST
verdict upgraded-alarms no_alarms

i=0
for n in $HA_NODES; do
  i=$((i + 1))
  started=$SECONDS
  rollback_node() { local out; out=$(on "$n" "$INSTALLED rollback --soak 5" 2>&1) || { echo "$out" | tail -40; return 1; }; }
  verdict "rollback-$n" rollback_node; (( OK )) || exit 1
  echo "rollback on $n took $((SECONDS - started))s"
  verdict "rolled-back-binary-$n" same_file "$n" /dist/stratum-previous
  settled
  echo "after $i rollback(s): $(cluster_versions), $n image $(image_on "$n")"
  check_data "rollback$i" a "$a"
  check_data "rollback$i" b "$b"
  check_hash "rollback$i"
done
verdict rolled-back-etcd out_is "$old" cluster_versions
verdict set-c-written written c 20
check_data final c "$DIGEST"
check_hash final
verdict rolled-back-alarms no_alarms
running rolled-back
done_testing
