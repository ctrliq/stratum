---
description: "Giving a team a directory of a shared filesystem as a static volume, taking it back, and recovering it."
---

# Static Volume Runbook

This page is the procedure for the volumes described under
[Static volumes on a shared filesystem](../networking-storage/index.md#static-volumes-on-a-shared-filesystem):
giving a team a directory of a shared filesystem, taking it back, and
recovering when the mount, the claim or the data is lost. That section explains
each field and setting. This page puts them in order.

The examples use a WEKA filesystem mounted at `/mnt/weka` on every node, a
team namespace `team-a`, and a team directory `team-a`. You need root on a node
that mounts the filesystem, and permission to create `PersistentVolume`
objects, which only cluster administrators should have.

## Before the first volume

Do these once per cluster, as that section describes:

- Mount the filesystem at the same path on every node that can run a pod that
  uses it. Mounting it is outside Stratum.
- Set `spec.storage.default: none` on every control plane, so that a claim
  that names no class stays `Pending` instead of binding a directory on one
  node's own disk.
- Give the filesystem the SELinux type `container_file_t`, through the
  `semanage` rule on every node or the `context` mount option.

## Giving a team a volume

Collect three things from the team: the namespace, the claim name they will
use, and the user and group ID their containers run as. The examples use claim
`shared` and ID `1000` for both.

### 1. Create the directory

On one node:

```console
# mkdir /mnt/weka/team-a

# chown 1000:1000 /mnt/weka/team-a

# chmod 2770 /mnt/weka/team-a
```

The kubelet does not change the owner of a `hostPath` volume, and a pod's
`fsGroup` does not apply to it. Without the `chown`, the team's containers get
`Permission denied` on their first write. Mode `2770` keeps other users out
and gives new files the directory's group.

Set a quota on the directory with the filesystem's own tool. The volume's
capacity is not enforced.

### 2. Label it

On a filesystem that stores SELinux labels, label the new directory:

```console
# restorecon -RF /mnt/weka/team-a

# ls -dZ /mnt/weka/team-a
```

The type is `container_file_t` and the level is `s0`. On a filesystem mounted
with the `context` option, the label comes from the mount and `ls -dZ` shows
it already.

### 3. Create the volume and the claim

Write both, with the volume reserved for the team's claim by `claimRef` and the
claim bound to the volume by `volumeName`:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: weka-team-a
spec:
  capacity:
    storage: 100Gi
  accessModes:
    - ReadWriteMany
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef:
    namespace: team-a
    name: shared
  hostPath:
    path: /mnt/weka/team-a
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
  volumeName: weka-team-a
  resources:
    requests:
      storage: 100Gi
```

```console
# /usr/local/bin/stratum kubectl apply -f weka-team-a.yaml
```

Create the claim yourself rather than leaving it to the team, so that its
class, size and volume name are right. Only `claimRef` stops another claim
from taking the volume. Keep `Retain`: it is what keeps the data when the claim
is deleted.

### 4. Check it

```console
# /usr/local/bin/stratum kubectl -n team-a get pvc shared
```

`STATUS` is `Bound` and `VOLUME` is `weka-team-a`. Then start a pod in the
team's namespace that runs as the team's user and writes a file:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: volume-check
  namespace: team-a
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  securityContext:
    runAsUser: 1000
    runAsGroup: 1000
  containers:
    - name: check
      image: registry.example.com/library/busybox:1.37
      command: ["sh", "-c", "date > /data/.volume-check && cat /data/.volume-check"]
      volumeMounts:
        - name: shared
          mountPath: /data
          mountPropagation: HostToContainer
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: shared
```

The pod completes and its log shows the date. Delete the pod and the file.
If it fails with `Permission denied`, check the directory's owner and mode
(step 1), then its label and the node's audit log (step 2).

### 5. Hand it over

Give the team the claim name and the mount options their pods need: the claim
`shared`, `mountPropagation: HostToContainer`, and the user and group ID the
directory belongs to.

## Taking a volume back

When the team no longer needs the space:

1. The team stops the pods that mount the claim.
2. Delete the claim, then the volume:

    ```console
    # /usr/local/bin/stratum kubectl -n team-a delete pvc shared

    # /usr/local/bin/stratum kubectl delete pv weka-team-a
    ```

    Neither deletes the directory or its data. With `Retain`, Kubernetes never
    touches the files of a `hostPath` volume.

3. Keep, archive or delete the directory with the filesystem's own tools.

To give the same directory to another team or claim, change its owner, then
create the volume again with the new `claimRef`.

## Recovering a volume

### The mount is lost on a node

A node where the filesystem is not mounted cannot start a new pod on the
volume. The pod stays in `ContainerCreating`, and its `FailedMount` event
says `hostPath type check failed: /mnt/weka/team-a does not exist`. It does
not write to the node's own disk. Pods already
running there keep the filesystem as it was when they started, and can go on
reading and writing it after the mount is gone, or go on seeing the old
filesystem after a remount.

1. Keep new pods off the node:

    ```console
    # /usr/local/bin/stratum kubectl cordon <node>
    ```

2. Remount the filesystem on the node, and check that the team directory is
   there with its owner and label:

    ```console
    # findmnt /mnt/weka

    # ls -ldZ /mnt/weka/team-a
    ```

3. Delete the pods on that node that use the volume, so that they start again
   on the new mount. Their controller recreates them:

    ```console
    # /usr/local/bin/stratum kubectl -n team-a get pods -o wide --field-selector spec.nodeName=<node>
    ```

4. Let pods back onto the node:

    ```console
    # /usr/local/bin/stratum kubectl uncordon <node>
    ```

A pod that was waiting in `ContainerCreating` starts by itself within a minute
of the remount. It does not need deleting.

### The claim was deleted

The data is still in the directory. The volume shows `Released` and does not
bind to a new claim, even one with the same name, because it still records the
old claim's identity. Delete the volume and create it again from the same
manifest, then create the claim again:

```console
# /usr/local/bin/stratum kubectl get pv weka-team-a

# /usr/local/bin/stratum kubectl delete pv weka-team-a

# /usr/local/bin/stratum kubectl apply -f weka-team-a.yaml
```

Then check it as in step 4 of [Giving a team a volume](#giving-a-team-a-volume).
The team's pods find their files where they left them.

### The data is lost

Stratum holds no copy of the data in a static volume, and an etcd snapshot
holds only the volume and claim objects. Restore the directory from the
filesystem's own snapshots or backups, check its owner and label (steps 1 and
2 of [Giving a team a volume](#giving-a-team-a-volume)), then delete the pods
that use it so that they start on the restored files.
