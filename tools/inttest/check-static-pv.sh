#!/usr/bin/env bash
# Static volumes on a shared filesystem, as the docs' "Static volumes on a
# shared filesystem" section sets them up: a cluster with
# spec.storage.default: none, a hostPath PersistentVolume reserved for one
# claim with Retain, a claim with storageClassName "", and pods that mount it.
#
# A tmpfs mounted on the node stands in for the shared filesystem, so this
# proves the Kubernetes objects and the mount, not any one filesystem's client.
# SELinux labelling is not covered: the node container does not enforce it.
. "$(dirname "$0")/harness.sh"

SHARED=/mnt/shared
WATCHED=$SHARED/watched
LATE=$WATCHED/late
mkdir -p "$SHARED"
mount -t tmpfs tmpfs "$SHARED"
mkdir -p "$SHARED/team-a" "$LATE"
echo seeded-on-the-node >"$SHARED/team-a/seed"

CONFIG=$(mktemp)
cat >"$CONFIG" <<'YAML'
spec:
  storage:
    default: none
YAML

start_cluster --config "$CONFIG"
trap finish EXIT

wait_for "node registration" 120 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
pass "node Ready"

# CoreDNS comes from the same deployer pass as local-path would, so once it is
# available an absent StorageClass is the config's doing and not a pass that
# has yet to run.
wait_for "CoreDNS available" 180 sh -c \
  "$K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}' | grep -qE '^[1-9]'"
assert_eq "storage.default none: no StorageClass" "" "$($K get storageclass -o name)"
assert_eq "storage.default none: no local-path namespace" "" \
  "$($K get namespace local-path-storage --ignore-not-found -o name)"

# The payload's busybox, by its mirrored name: no registry exists here.
BB=$(/tools/mirror-images.sh --list | grep '/busybox:' | cut -d@ -f1)

$K create namespace team-a >/dev/null
wait_for "default ServiceAccount in team-a" 60 sh -c "$K -n team-a get sa default"

# --- the documented volume and claim ----------------------------------------
$K apply -f - >/dev/null <<YAML
apiVersion: v1
kind: PersistentVolume
metadata:
  name: shared-team-a
spec:
  capacity:
    storage: 1Gi
  accessModes:
    - ReadWriteMany
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef:
    namespace: team-a
    name: shared
  hostPath:
    path: $SHARED/team-a
    type: Directory
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared
  namespace: team-a
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: ""
  volumeName: shared-team-a
  resources:
    requests:
      storage: 1Gi
YAML
wait_for "claim bound to the static volume" 120 sh -c \
  "$K -n team-a get pvc shared -o jsonpath='{.status.phase}' | grep -qx Bound"
assert_eq "claim is bound to the static volume" "shared-team-a" \
  "$($K -n team-a get pvc shared -o jsonpath='{.spec.volumeName}')"

# --- a claim that names no class and matches no volume stays Pending ---------
# It asks for what the static volume offers, so the reservation is what keeps
# that volume from it. The FailedBinding event shows the controller looked and
# found nothing, which a phase read straight after the create would not.
$K apply -f - >/dev/null <<'YAML'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: unmatched
  namespace: team-a
spec:
  accessModes:
    - ReadWriteMany
  resources:
    requests:
      storage: 1Gi
YAML
unmatched_refused() {
  $K -n team-a get events --field-selector involvedObject.name=unmatched,reason=FailedBinding \
    -o jsonpath='{.items[*].message}' | grep "no storage class is set" >/dev/null
}
wait_for "the controller reports no volume for the class-less claim" 120 unmatched_refused
pass "a class-less claim with no matching volume is reported unbindable"
assert_eq "the class-less claim was given no class" "" \
  "$($K -n team-a get pvc unmatched -o jsonpath='{.spec.storageClassName}')"

# --- pods read and write the shared directory through the claim --------------
pod_with_claim() {  # name, shell command
  $K apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: team-a
spec:
  restartPolicy: Never
  containers:
    - name: c
      image: $BB
      command: ["/bin/sh", "-c", "$2"]
      volumeMounts:
        - name: shared
          mountPath: /data
          mountPropagation: HostToContainer
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: shared
YAML
}
pod_phase() { $K -n team-a get pod "$1" -o jsonpath='{.status.phase}'; }
pod_finished() { pod_phase "$1" | grep -E 'Succeeded|Failed' >/dev/null; }

pod_with_claim writer 'cat /data/seed && echo written-by-a-pod > /data/written'
wait_for "writer pod completed" 180 pod_finished writer
assert_eq "writer pod succeeded" "Succeeded" "$(pod_phase writer)"
assert_contains "the pod reads a file the node wrote" "seeded-on-the-node" "$($K -n team-a logs writer)"
assert_eq "the node reads the file the pod wrote" "written-by-a-pod" \
  "$(cat "$SHARED/team-a/written" 2>/dev/null || true)"

pod_with_claim reader 'cat /data/written'
wait_for "reader pod completed" 180 pod_finished reader
assert_contains "a second pod on the same claim reads the first pod's file" "written-by-a-pod" \
  "$($K -n team-a logs reader)"

# --- HostToContainer: a filesystem mounted beneath the volume's directory ----
# after the container started appears in it. The volume is over a directory
# of its own beside team-a's, not over the mount point or a directory holding
# another volume's, as the docs require, and the late mount goes beneath it.
$K apply -f - >/dev/null <<YAML
apiVersion: v1
kind: PersistentVolume
metadata:
  name: watched
spec:
  capacity:
    storage: 1Gi
  accessModes:
    - ReadWriteMany
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef:
    namespace: team-a
    name: watched
  hostPath:
    path: $WATCHED
    type: Directory
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: watched
  namespace: team-a
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: ""
  volumeName: watched
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: watcher
  namespace: team-a
spec:
  restartPolicy: Never
  containers:
    - name: c
      image: $BB
      command: ["/bin/sh", "-c", "until [ -f /data/late/arrived ]; do sleep 1; done; cat /data/late/arrived"]
      volumeMounts:
        - name: shared
          mountPath: /data
          mountPropagation: HostToContainer
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: watched
YAML
wait_for "watcher pod running" 180 sh -c \
  "$K -n team-a get pod watcher -o jsonpath='{.status.phase}' | grep -qx Running"
mount -t tmpfs tmpfs "$LATE"
echo mounted-after-the-pod-started >"$LATE/arrived"
wait_for "watcher pod completed" 120 pod_finished watcher
assert_contains "a mount made after the container started reaches it" "mounted-after-the-pod-started" \
  "$($K -n team-a logs watcher)"

# --- the reservation held, and Retain keeps the data -------------------------
assert_eq "the class-less claim is still Pending" "Pending" \
  "$($K -n team-a get pvc unmatched -o jsonpath='{.status.phase}')"
assert_eq "the static volume is still its own claim's" "team-a/shared" \
  "$($K get pv shared-team-a -o jsonpath='{.spec.claimRef.namespace}/{.spec.claimRef.name}')"

$K -n team-a delete pod writer reader --wait=true >/dev/null
$K -n team-a delete pvc shared --wait=true >/dev/null
wait_for "the volume is Released after its claim is deleted" 120 sh -c \
  "$K get pv shared-team-a -o jsonpath='{.status.phase}' | grep -qx Released"
pass "the volume is Released, not deleted"
assert_eq "Retain kept the data" "written-by-a-pod" "$(cat "$SHARED/team-a/written" 2>/dev/null || true)"
assert_eq "the class-less claim did not take the Released volume" "Pending" \
  "$($K -n team-a get pvc unmatched -o jsonpath='{.status.phase}')"

done_testing
