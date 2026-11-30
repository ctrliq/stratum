#!/usr/bin/env bash
# A payload image outside the payload registry namespace starts from the node.
#
# An importer's archive puts images such as registry/org/name:tag beside the
# payload's own. kubelet.conf exempts each such repository from kubelet's
# pull-credential check by its exact name, with no tag, and kubelet must match
# that entry against the tagged image a pod asks for. When it does not, kubelet
# asks the registry for an image already on the node, and a pod on an airgapped
# or credential-less node never starts. The image here lives under a reserved
# name no registry answers for, so any registry contact fails the pod.
. "$(dirname "$0")/harness.sh"

PROBE=example.invalid/importer/probe:v1
SOCK=/run/containerd-stage/containerd.sock

setup_cgroups
"$STRATUM" stage --root "$ROOT" >/dev/null
export PATH="$ROOT/bin:$PATH"

containerd --root "$ROOT/containerd" --state /run/containerd-stage \
           --address "$SOCK" >/tmp/containerd-stage.log 2>&1 &
stage_pid=$!
wait_for "staging containerd socket" 60 test -S "$SOCK"
for tar in "$ROOT/images/"*.tar; do
  ctr --address "$SOCK" -n k8s.io images import "$tar" >/dev/null
done
pause=$(/tools/mirror-images.sh --list | grep '/pause:' | cut -d@ -f1)
ctr --address "$SOCK" -n k8s.io images tag "$pause" "$PROBE" >/dev/null
ctr --address "$SOCK" -n k8s.io images export "$ROOT/images/importer-probe.tar" "$PROBE"
kill "$stage_pid"
wait "$stage_pid" 2>/dev/null || true
pass "staged an importer archive holding $PROBE"

start_cluster
trap finish EXIT

wait_for "node registration" 120 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
wait_for "default ServiceAccount" 60 sh -c "$K get sa default"

assert_contains "kubelet.conf exempts the importer repository" '"example.invalid/importer/probe"' \
  "$(grep '^preloadedImagesVerificationAllowlist:' "$ROOT/config/kubelet.conf")"

$K run probe --image="$PROBE" --image-pull-policy=IfNotPresent --restart=Never >/dev/null
running() { [[ $($K get pod probe -o jsonpath='{.status.phase}' 2>/dev/null) == Running ]]; }
if wait_for "a pod using $PROBE starts" 120 running; then
  pass "the tagged importer image is used from the node"
else
  fail "the pod using $PROBE did not start: $($K get pod probe -o jsonpath='{.status.containerStatuses[0].state}')"
fi
assert_contains "kubelet used the image already on the node" "already present on machine" \
  "$($K get events --field-selector involvedObject.name=probe,reason=Pulled -o jsonpath='{.items[*].message}')"

done_testing
