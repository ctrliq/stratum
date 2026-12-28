---
description: "Scheduled etcd snapshots, restore, and rejoining a member."
---

# Snapshot & Restore

This page saves and schedules etcd snapshots, restores a cluster from one,
replaces a lost controller, and rejoins a control plane to a restored cluster.
You need root on the control planes, and on the workers after a restore. File names, settings, restore
rules and rejoin behaviour in full are in the
[Snapshot Reference](../appendices/snapshot-reference.md).

## Taking snapshots

`snapshot save` takes a snapshot now, `snapshot schedule` sets the recurring
timer, and `snapshot list` lists the snapshots:

```console
# /usr/local/bin/stratum snapshot save

# /usr/local/bin/stratum snapshot schedule

# /usr/local/bin/stratum snapshot list
```

A snapshot is a consistent copy of etcd's data, taken through etcd rather than
copied from disk. The supervisor on each control plane takes one every 12
hours. When an S3 target is configured, Stratum uploads each snapshot as well
as keeping it locally.

Each save prints the snapshot's SHA-256 digest:
`snapshot SHA-256: <digest> (<name>)`. Record it somewhere other than the
bucket: a restore from S3 asks for it. See
[Record each snapshot's digest](#record-each-snapshots-digest).

`snapshot save -o json` prints the result as one JSON document instead; see
[Machine-readable save output](../appendices/snapshot-reference.md#machine-readable-save-output).

### Where snapshots go

Stratum writes snapshots to the *snapshot directory*, `/var/backups/etcd`
unless `spec.snapshots.dir` sets another absolute path. A snapshot is named
`etcd-snapshot-<host>-<stamp>.db`, or the name you pass with
`snapshot save --name <file>`.

After each snapshot, Stratum keeps the newest `retain` snapshots for this host,
5 by default, and deletes older ones. Locally and in S3 it prunes only names
of the form `etcd-snapshot-<host>-<stamp>.db`. Snapshots with any other
name, including most `--name` snapshots and the `pre-upgrade-*.db` snapshot
an upgrade takes, stay until you delete them. See
[Snapshot files](../appendices/snapshot-reference.md#snapshot-files) and
[Retention](../appendices/snapshot-reference.md#retention).

### Schedule settings

Set the interval and the directory under `spec.snapshots` in
`/etc/stratum/config.yaml`, then restart the node:

```yaml
spec:
  snapshots:
    intervalHours: 12       # the default
    disabled: false         # true stops the scheduled snapshot
    dir: /var/backups/etcd  # the default; the local snapshot directory, an absolute path
```

Set retention and the S3 target with `stratum snapshot schedule`. It writes
`/etc/stratum/snapshot.conf`, and the running snapshot loop reads the file on
its next tick:

```console
# /usr/local/bin/stratum snapshot schedule --retain 10 \
  --s3-bucket etcd-backups --s3-endpoint https://minio.example.com:9000 --s3-path-style
```

Once `snapshot.conf` exists, its values win over `spec.snapshots.retain` and
`spec.snapshots.s3` in `config.yaml`. Every key, and how the two sources
combine, is in
[Where retention and the upload target come from](../appendices/snapshot-reference.md#where-retention-and-the-upload-target-come-from).

### Credentials for remote storage

`stratum snapshot schedule` never writes credentials from your environment to disk. Put them in
`/etc/stratum/stratum.env`, owned by root with mode `0600`, so uploads keep
working after a reboot:

```text
STRATUM_S3_ACCESS_KEY=<access-key>
STRATUM_S3_SECRET_KEY=<secret-key>
```

The unit loads this file each time systemd starts it. See
[Environment for the unit](../installation/configuration.md#environment-for-the-unit)
for how to create it, and
[Credentials](../appendices/snapshot-reference.md#credentials) for the order in
which the node reads keys.

!!! warning "A snapshot exposes every Secret"
    A snapshot is a copy of the whole datastore. Anyone who can read it can
    read every Secret that is not encrypted at rest, which without a profile
    that encrypts them is all of them.

    - Keep the snapshot directory root-only (`0700`). Stratum sets this mode on
      a directory it creates, but does not change an existing one.
    - For S3, use a private bucket with server-side encryption and an
      `https://` `--s3-endpoint`. Scope the credential to that bucket.
    - The at-rest key that an encrypting profile keeps under
      `/var/lib/stratum/pki/` is not in the snapshot. A
      [node-state bundle](#back-up-node-state-with-every-snapshot) carries
      it, and so does a backup of `/var/lib/stratum/pki/`. A restore without
      one of them cannot read encrypted Secrets.

    See [Snapshot security](../appendices/snapshot-reference.md#snapshot-security).

### Record each snapshot's digest

!!! warning "Write access to the bucket is cluster-admin at the next restore"
    A restore replaces the whole datastore: RBAC, Secrets and workloads. Anyone
    who can write the bucket can replace a snapshot in it with one of their own,
    and is cluster-admin, and root on the nodes, once it is restored. That
    includes every control plane, because each one's S3 credential can write,
    list and delete there. etcd's own hash is inside the file, so it finds a
    damaged snapshot and not a replaced one.

    The digest closes this. `snapshot restore s3://…` needs `--sha256` with the
    digest the save printed, and refuses any other object before it stops
    anything. Limit who can write the bucket as you limit who is cluster-admin,
    and turn on object versioning or object lock if your store has them: the
    digest detects a replaced snapshot but does not bring the original back.

Where to find a snapshot's digest:

- **The save's output.** For a scheduled snapshot that is the controller's log.
  On the control plane that took it:

    ```console
    # journalctl -u stratum | grep 'snapshot SHA-256:'
    ```

- **The snapshot file**, while the control plane that took it still has it:
  `sha256sum /var/backups/etcd/<name>.db`. Do not take the digest from a copy
  you downloaded from the bucket: it matches whatever the bucket held.
- **The node-state bundle** taken with the snapshot.
  `snapshot restore-node-state` prints it. Trust it only when `--ca-sha256`
  matched, because anyone can make a bundle for a CA of their own.

Copy the digests off the cluster, for example by shipping the controller's log.
The log and the local file are lost with the machine. A digest kept in the same
bucket proves nothing, because whoever replaces the snapshot can replace it too.

!!! warning "A snapshot on the same disk does not survive losing the machine"
    Configure remote storage if the cluster matters. A snapshot still does not
    hold the cluster CA or the node state, and a replacement controller without
    them mints a CA that nothing trusts. Back those files up as well; see
    [Losing the controller machine](#losing-the-controller-machine).

## Restoring

Restore takes the cluster back to a snapshot, and discards everything written
since. Run it on one control plane, the *seed*. To bring back one failed
member of a healthy cluster, use [Rejoining a member](#rejoining-a-member)
instead.

1. List the snapshots:

    ```console
    # /usr/local/bin/stratum snapshot list
    ```

2. Restore one by the name `snapshot list` prints:

    ```console
    # /usr/local/bin/stratum snapshot restore etcd-snapshot-<host>-<stamp>.db --yes
    ```

    You can also pass a path to a file. For a snapshot in the configured S3
    target, pass its URL and the [digest you recorded](#record-each-snapshots-digest):

    ```console
    # /usr/local/bin/stratum snapshot restore s3://<bucket>/<key> --sha256 <digest> --yes
    ```

    If the object is not the snapshot that was saved, the restore refuses it and
    the cluster keeps running untouched. `--no-sha256` restores without the
    check, for a snapshot whose digest you do not have. Use it only if you trust
    everyone who can write the bucket. Pass `--sha256` for a local file too if
    you copied it from the bucket: without it, a local file is not checked.

    A name with no `/` is always looked up in the
    snapshot directory, so pass `./<name>` for a file in the current directory.
    See [The snapshot argument](../appendices/snapshot-reference.md#the-snapshot-argument).

    If a scheduled backup or another operation is running on the node, restore
    waits for it, for up to 60 seconds and without printing anything. If it is
    then refused because the operation is still running, nothing was stopped:
    run it again once the operation finishes. See
    [Waiting for another operation](../appendices/snapshot-reference.md#waiting-for-another-operation).

    You can press Ctrl-C while restore waits. Do not press it once
    `etcd restore: stopping apiserver + etcd` is printed: that kills the restore
    partway and puts nothing back.

3. Read the output. Restore moves the current datastore to
   `/var/lib/stratum/etcd.pre-restore-<UTC stamp>`, restarts the control plane
   and the components that watch the cluster, and prints one line for each. It
   ends with a `Still to do:` list. Work through it as
   [After a restore](#after-a-restore) describes.

If the restore fails before etcd runs on the restored data, Stratum puts the
original datastore back and restarts on it. The error says what it rolled back.
See [What restore does to the datastore](../appendices/snapshot-reference.md#what-restore-does-to-the-datastore).

### What the restore restarts

The restore restarts kubelet, `kube-controller-manager`, `kube-scheduler`,
`kube-vip` and the stratum operator on the seed. It then restarts Cilium,
CoreDNS, the local-path provisioner and the dashboard in the cluster, through
the seed's own API server at `https://127.0.0.1:6443`. These hold a view of the
cluster from before the restore, and left running they serve stale data. The
full list, with the symptom of each, is in
[What the restore restarts](../appendices/snapshot-reference.md#what-the-restore-restarts).

A rollout that does not finish within 60 seconds prints a `WARN` line. The
restore still succeeds. Check one with:

```console
# /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 -n kube-system rollout status ds/cilium
```

If a component cannot be restarted, the restore fails with
`etcd restored, but not every component holding a pre-restore watch or start-up state was restarted`
and names it. The restored data stays in place. Do not run the restore again.
Restart the named components by hand: kill kubelet, the operator or a static
pod's process, and the supervisor or kubelet restarts it. Restart the
in-cluster workloads on the seed, one command per namespace:

```console
# /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 -n kube-system rollout restart ds/cilium deploy/cilium-operator deploy/coredns

# /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 -n local-path-storage rollout restart deploy/local-path-provisioner

# /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 -n stratum-dashboard rollout restart deploy/stratum-dashboard
```

Keep `--server` as shown. Until the other control planes rejoin, the
[virtual IP (VIP)](../appendices/glossary.md) in `admin.conf` can be down or
lead to one that still holds the old data. Then
continue with [After a restore](#after-a-restore).

### After a restore

The restore does not touch the other nodes. It prints this list when it
succeeds, and when it fails only because some components could not be
restarted:

1. Rejoin every other control plane, one at a time, with
   [`stratum snapshot rejoin --force`](#rejoining-a-member) pointed at the seed.
2. Restart kubelet on every other node: workers, and each control plane once it
   has rejoined. Stopping the process makes the supervisor restart it:

    ```console
    # pkill -x kubelet
    ```

3. Check that every Pod is `Running` with a current IP:

    ```console
    # /usr/local/bin/stratum kubectl get pods -A -o wide
    ```

4. If the cluster has other control planes, repeat the restarts once every one
   has rejoined. Until then, components that reach the API server through the
   VIP may have reloaded stale data. On each control plane, run:

    ```console
    # pkill -x kubelet

    # pkill -TERM -f '^([^[:space:]]*/)?[k]ube-controller-manager([[:space:]]|$)'

    # pkill -TERM -f '^([^[:space:]]*/)?[k]ube-scheduler([[:space:]]|$)'

    # pkill -TERM -f '^([^[:space:]]*/)?[k]ube-vip([[:space:]]|$)'

    # pkill -TERM -f '^[^[:space:]]+ operator( [^[:space:]]+)* --kubeconfig (/var/lib/stratum/kubeconfig/super-admin\.conf|/var/lib/stratum/kubeconfig/admin\.conf)( [^[:space:]]+)* --manifests-dir /var/lib/stratum/manifests( [^[:space:]]+)* --helm-cache /var/lib/stratum/helm( [^[:space:]]+)* --leader-elect([[:space:]]|$)'
    ```

    Kubelet recreates the controller containers, and the supervisor restarts
    kubelet and the operator. The operator's pattern matches its subcommand and
    flags, because its executable can carry a release artifact's name, such as
    `stratum-linux-amd64`.

    Then restart the in-cluster workloads once:

    ```console
    # /usr/local/bin/stratum kubectl -n kube-system rollout restart ds/cilium deploy/cilium-operator deploy/coredns

    # /usr/local/bin/stratum kubectl -n local-path-storage rollout restart deploy/local-path-provisioner

    # /usr/local/bin/stratum kubectl -n stratum-dashboard rollout restart deploy/stratum-dashboard
    ```

5. Restart the controllers and operators you installed yourself, such as
   cert-manager, an ingress or GitOps controller, or a database operator. The
   restore does not restart them, and they hold a pre-restore view too:

    ```console
    # /usr/local/bin/stratum kubectl -n <namespace> rollout restart deploy/<name>

    # /usr/local/bin/stratum kubectl -n <namespace> rollout status deploy/<name>
    ```

    Use `ds/<name>` or `sts/<name>` for a DaemonSet or StatefulSet. Find
    candidates with `sudo /usr/local/bin/stratum kubectl get deploy,ds,sts -A`. Until the
    other control planes have rejoined, add `--server https://127.0.0.1:6443`.

An upgrade rollback that restores etcd prints the same list, without the items
about other control planes.

### Cleaning up after a restore

!!! warning "Restore copies can fill the disk etcd needs"
    Each pre-restore and failed-restore copy is a full copy of etcd's data, on
    the same disk as the live datastore. Nothing removes them automatically,
    and the pre-restore copy may be the only copy of the data from before the
    restore. Remove them once the cluster is verified.

Without `--yes`, `snapshot prune-restores` lists the copies and their sizes.
With `--yes`, it removes them:

```console
# /usr/local/bin/stratum snapshot prune-restores

# /usr/local/bin/stratum snapshot prune-restores --yes
```

## Losing the controller machine

Use this procedure when a controller is gone with its disk and no other control
plane is left. The replacement becomes the cluster's only control plane. The
others come back afterwards: a control plane that was only powered off rejoins
it, and a new machine joins it. A snapshot holds only etcd's data,
so the procedure also restores the controller's PKI and node state from a
backup.

!!! warning "A restore can overwrite a cluster that still has quorum"
    Use this only when every other control plane is destroyed, or confirmed
    powered off and kept off until the replacement is restored. If one may
    still be running, the cluster may have
    quorum and data newer than any snapshot, and a restore discards it. Treat
    the lost machine as a failed member of a running cluster instead, or
    contact support.

### Back up node state with every snapshot

A control plane can take a *node-state bundle* beside each etcd snapshot: one
encrypted file holding its PKI, its `node.yaml`, `/etc/stratum` and
`/var/lib/stratum/manifests/`. It is taken on the snapshot schedule and by
`stratum snapshot save`, uploaded to the same S3 target, and pruned with the
same retention, so it is current after a certificate rotation or a config
change without anyone remembering to take it.

The bundle is encrypted to a public key. The cluster holds only that key, the
*recipient*. The private key, the *identity*, is the only thing that opens a
bundle, and it never needs to be on a control plane.

1. Make the key pair, on any machine with `stratum`, preferably not a cluster
    node:

    ```console
    $ stratum snapshot keygen --out ./stratum-backup-identity
    ```

    It writes the identity to the file, mode `0600`, and prints the recipient.
    Move the identity off that machine and keep at least two copies, with the
    people who would run a recovery. An identity cannot be recovered: without
    it every bundle is unreadable.

2. Add the recipient to the cluster config on every control plane, then
    restart Stratum on each, one at a time:

    ```yaml
    spec:
      snapshots:
        nodeState:
          recipients:
            - stratum-backup-recipient-<...>
    ```

    List more than one recipient, up to 16, to let any of several identities
    open the bundles. Recipients are read from the cluster config only, not from
    `snapshot.conf`. A release from before this key refuses a config that
    carries it, so remove it before you roll back to one.

3. Take a snapshot and check that a bundle came with it:

    ```console
    # /usr/local/bin/stratum snapshot save

    # /usr/local/bin/stratum snapshot list
    ```

    The bundle is `node-state/node-state-<host>-<stamp>.bundle`, in the
    snapshot directory and under the S3 prefix, with the stamp of the snapshot
    it was taken with.

    The save prints the cluster CA fingerprint beside the bundle:
    `node state saved: <path> (sealed to 1 recipient(s), cluster CA SHA-256 <fingerprint>)`.
    Record it with the identity, off the cluster. A restore needs it, and it
    stays the same until the cluster CA is rotated; record it again after a
    rotation.

With no recipient configured, no bundle is taken in any form, the controller's
log says so at each start, and you back the files up yourself as the next
section describes. What a bundle holds, and what it leaves out, is in
[The node-state bundle](../appendices/snapshot-reference.md#the-node-state-bundle).

!!! warning "A bundle proves who can read it, not who wrote it"
    Anyone with the recipient can make a bundle, so treat write access to the
    place bundles are kept as you treat root on a control plane, as you
    already must for the snapshots beside them. A restore therefore asks for
    the fingerprint you recorded, with `--ca-sha256`, and refuses a bundle
    whose CA is another. The restore computes it from the CA certificate the
    bundle carries and checks that the bundle's CA key is that certificate's.
    That ties the restored CA to your cluster; it does not vouch for the rest
    of the bundle. If you have no record, `--no-ca-pin` restores without one
    once you have checked the printed fingerprint by other means. While a
    control plane still runs, print the fingerprint on it with
    `openssl x509 -in /var/lib/stratum/pki/ca.crt -outform DER | sha256sum`.

### What to back up by hand

Without a recipient, back up these files from each controller yourself, together
with the snapshots. Back them
up again after a certificate or CA rotation, a change to the cluster config or
to `/var/lib/stratum/manifests/`, or enabling a profile:

- `/var/lib/stratum/pki/`
- `/var/lib/stratum/config/node.yaml`
- `/etc/stratum/`
- the file passed to `stratum up --config`, if it is not `/etc/stratum/config.yaml`
- `/var/lib/stratum/manifests/`, if you added manifests or stacks
- `/var/lib/stratum/kubeconfig/` and `/etc/systemd/system/stratum.service` (optional)

What each one holds is in
[What to back up](../appendices/snapshot-reference.md#what-to-back-up).

!!! danger "The PKI directory is the cluster's root of trust"
    Anyone holding `/var/lib/stratum/pki/` can sign credentials the cluster
    accepts as any user, and can decrypt Secrets encrypted at rest. Encrypt
    the backup before it leaves the host, store it apart from the snapshots,
    and limit access to the people who would run a recovery.

As root, create the archive under `umask 077`, encrypt it, then remove the
unencrypted copy. Keep it outside `/var/lib/stratum` and `/etc/stratum`, and
add your `--config` file to the list if it lives elsewhere. Each step runs only
if the one before it succeeded. Copy a backup off the host only from a run that
printed `backup complete`:

```console
$ sudo -i

# umask 077

# backup=/root/stratum-node-$(hostname)-$(date -u +%Y%m%dT%H%M%SZ).tgz

# tar -czpf "$backup" \
  /var/lib/stratum/pki \
  /var/lib/stratum/config/node.yaml \
  /var/lib/stratum/manifests \
  /var/lib/stratum/kubeconfig \
  /etc/stratum \
  /etc/systemd/system/stratum.service \
  && gpg --symmetric --cipher-algo AES256 --output "$backup.gpg" "$backup" \
  && shred -u "$backup" \
  && echo "backup complete: $backup.gpg"

# exit
```

Copy only the `.gpg` file off the host. Keep the passphrase with your other
recovery secrets, not next to the archive.

#### Back up again after adding control planes

After you add control planes, or upgrade a cluster that has them, check the
first controller:

```console
# grep etcdHasPeers /var/lib/stratum/config/node.yaml
```

When it shows `etcdHasPeers: true`, take a new backup of that controller and
discard the older ones. No output means the record is not set; check again
in a minute. A backup taken before the record is set lets a replacement start
without the quorum check that protects a running cluster. See
[The etcdHasPeers record](../appendices/snapshot-reference.md#the-etcdhaspeers-record).

### Replacing the controller

The restored files must be in place before the replacement's first start,
because that start otherwise creates a new CA. The commands call Stratum as
`/usr/local/bin/stratum`: on a stock Rocky Linux host, `sudo` leaves
`/usr/local/bin` off the `PATH`, and `sudo stratum` fails with
`command not found`.

1. If the cluster had other control planes, confirm that every one is
    destroyed, or powered off through its console or cloud provider and kept
    off until step 8. Not answering on the network does not count. Take the list of control
    planes from your inventory, cloud console, or a node list saved while the
    cluster ran, not from the backed-up `node.yaml`, which can name only some
    of them.

    If any may still be running, or you cannot say for certain whether the
    cluster had other control planes, stop here.

2. Bring up the replacement machine with the same hostname and IP address as
   the old controller. The certificates and node state name that address, and
   the workers connect to it.
3. Install the same Stratum release the old controller ran, at
   `/usr/local/bin/stratum`. Do not start it until the old controller's files
   are restored, from a bundle in this step or from the backup in step 4.

    If you have a node-state bundle of the old controller, restore it now,
    skip the next step, and start the node as this step says, not as step 5
    does. Copy the identity file to the machine, owned by root and readable
    only by root. The restore refuses an identity file that another user owns
    or can read:

    ```console
    # install -o root -m 0600 <identity-file> ./stratum-backup-identity

    # /usr/local/bin/stratum snapshot restore-node-state <bundle> \
      --identity-file ./stratum-backup-identity --ca-sha256 <fingerprint> --yes
    ```

    `<bundle>` is a file, or `s3://<bucket>/<key>` with `--s3-endpoint`,
    `--s3-region` and `--s3-path-style` as the target needs and the
    credentials in `STRATUM_S3_ACCESS_KEY` and `STRATUM_S3_SECRET_KEY`. Without
    `--yes` the command shows the bundle's host, date and CA fingerprint and
    writes nothing. With `--yes` it needs `--ca-sha256`, or `--no-ca-pin` to
    restore without a pin. It refuses a machine that already holds a node's
    state, and one whose hostname is not the bundle's; pass
    `--allow-hostname-mismatch` if the names differ only in how they are
    written. If the old controller's cluster config was not under
    `/etc/stratum`, the command names its path and writes nothing until you
    pass `--allow-path <path>`, and writes that file owner-only. When the
    restore is done, remove both copies of the identity from the machine:
    `<identity-file>` and `./stratum-backup-identity`.

    A bundle does not hold the image archives in `/etc/stratum/images.d/`. If
    the old controller had any, copy them back from where you keep them before
    the first start.

    A bundle does not hold the systemd unit either, so there is none to start
    yet. Start Stratum with the command the restore prints, which writes the
    unit. The examples here show the default `--config` path. Use the path the
    restore printed: when the node ran with any other config, the default path
    starts Stratum with defaults and writes the wrong path into the unit.

    The command runs in the foreground:

    ```console
    # /usr/local/bin/stratum up --config /etc/stratum/config.yaml
    ```

    - If the control plane comes up on an empty datastore, stop it with Ctrl-C
      and run `sudo systemctl start stratum`. Go on to step 6.
    - If startup refuses with `refusing to start an empty member`, step 1
      confirmed no other control plane runs. Start it again with the
      command the restore printed, keeping its `--config` path, and add
      `--confirm-etcd-quorum-lost`:

        ```console
        # /usr/local/bin/stratum up --config /etc/stratum/config.yaml --confirm-etcd-quorum-lost
        ```

        Leave it running in the foreground, and do step 6 in a second
        terminal. On a control plane that joined later, the API stays down
        until the restore. Once step 7 passes, stop it with Ctrl-C and run
        `sudo systemctl start stratum`. The unit starts without the flag from
        then on.
4. Copy the encrypted backup to `/root` on the replacement, then decrypt and
    unpack it at `/`:

    ```console
    $ sudo -i

    # umask 077

    # enc=/root/stratum-node-<host>-<timestamp>.tgz.gpg

    # plain=/root/stratum-node-restore.tgz

    # rm -f "$plain" \
      && gpg --output "$plain" --decrypt "$enc" \
      && tar -xzpf "$plain" -C / \
      && shred -u "$plain" \
      && echo "files restored"

    # exit
    ```

    If the output does not end with `files restored`, stop, and do not start
    Stratum until it does. If the old controller used a `--config` file outside
    `/etc/stratum`, check that it is back at the same path: the restored unit
    names that path, and `stratum up` refuses to start when the file is
    missing. Only the default `/etc/stratum/config.yaml` may be absent; the
    node then starts with the defaults, which can replace the cluster's CIDRs
    and VIP.

5. Start the node with the restored unit:

    ```console
    # systemctl enable --now stratum

    # journalctl -u stratum -n 20 --no-pager
    ```

    The output names the address it uses, for example
    `node IP 10.60.1.10 (saved node state)`.

    - If the cluster had one controller, or the backup predates its growth, the
      control plane comes up on an empty datastore. Go on to step 6.
    - If the node state records more than one member, startup refuses with
      `refusing to start an empty member, which could overwrite a cluster whose
      other members still hold quorum`. Step 1 confirmed no other control plane
      runs, so stop the unit and start the node once by hand with the flags from
      `systemctl cat stratum` and `--confirm-etcd-quorum-lost`:

        ```console
        # systemctl stop stratum

        # /usr/local/bin/stratum up --config /etc/stratum/config.yaml --confirm-etcd-quorum-lost
        ```

        This runs in the foreground, so do step 6 in a second terminal. On the
        first controller, the API comes up on a new, empty datastore. On a
        control plane that joined later, the API stays down until the restore,
        and `kubectl` fails with errors such as `no route to host`. Once step 7
        passes, stop it with Ctrl-C and run `sudo systemctl start stratum`. The
        unit starts without the flag from then on.

    Under a profile that encrypts Secrets at rest, startup refuses with
    `this node has saved node state ... but no etcd data` if the key file under
    `/var/lib/stratum/pki/` is missing. Restore the original key from the
    backup. A new key cannot read the restored Secrets.

6. Copy the snapshot onto the node and restore it. The commands create
    `/var/backups/etcd` root-only, and restore only if the copy succeeded:

    ```console
    # install -d -m 0700 /var/backups/etcd \
      && install -m 0600 <snapshot>.db /var/backups/etcd/ \
      && /usr/local/bin/stratum snapshot restore /var/backups/etcd/<snapshot>.db --yes
    ```

    If `/var/backups/etcd` already exists with looser permissions, run
    `sudo chmod 700 /var/backups/etcd` first. If the restored `snapshot.conf`
    names an S3 target you can reach, you can pass `s3://<bucket>/<key>`
    instead, with `--sha256 <digest>`. Pass `--sha256` with a copied file too if
    the copy came from the bucket. If you restored a node-state bundle with
    `--ca-sha256`, it printed the digest of the snapshot taken with it.

    A node that has just started takes a snapshot as soon as etcd answers, so
    the restore can
    [wait for up to 60 seconds](../appendices/snapshot-reference.md#waiting-for-another-operation)
    before it prints anything.

    From the list the restore prints, the rejoins and the repeated restarts
    wait for step 8, and are needed only when control planes come back
    there. The other items are step 7.

7. Restart kubelet on every worker, and the controllers you installed yourself
    as in step 5 of [After a restore](#after-a-restore):

    ```console
    # pkill -x kubelet
    ```

    Then check that the replacement and every worker are `Ready`, and every
    Pod is `Running` with a current IP:

    ```console
    # /usr/local/bin/stratum kubectl get nodes

    # /usr/local/bin/stratum kubectl get pods -A -o wide
    ```

    Control planes from the old cluster stay listed as `NotReady`, because
    their Node objects are in the snapshot. They are no longer etcd members.
    Delete each one that you will not bring back in step 8:

    ```console
    # /usr/local/bin/stratum kubectl delete node <node-name>
    ```

8. To run more control planes again, bring back the ones you powered off in
    step 1, join freshly installed machines, or both.

    Bring back a control plane from the old cluster on its old disk, one at a
    time. Power it on, and rejoin it to the replacement before you power on
    the next. Two of them running together hold a majority of the old etcd
    cluster: they serve its old data and contend with the replacement for the
    VIP. The unit starts Stratum at boot. Wait until etcd runs on that
    control plane: this command lists a listener once it does.

    ```console
    # ss -ltn 'sport = :2379'
    ```

    Then, on that control plane, run:

    ```console
    # /usr/local/bin/stratum snapshot rejoin --server https://<replacement-ip>:6443 --yes --force
    ```

    Rejoin discards its old etcd data and copies the replacement's. A rejoin
    started before etcd runs can leave etcd running without its manifest, and
    then fails with `static pod etcd still serving on :2379`. Running it again
    fails the same way. Stop that etcd with `pkill -x etcd`, then run rejoin
    again. Once it has rejoined, restart its kubelet with `pkill -x kubelet`. When every one
    has rejoined, do the restarts in step 4 of
    [After a restore](#after-a-restore).

    Join a freshly installed machine as in
    [Growing to three controllers](high-availability.md#growing-to-three-controllers).
    Mint the token on the replacement and run the join command it prints, as
    `sudo /usr/local/bin/stratum up --join ...`:

    ```console
    # /usr/local/bin/stratum token create --control-plane
    ```

    On a cluster that runs a profile, the printed command already carries
    `--profile <name>`. Give each new machine the same `spec.vip` in its `/etc/stratum/config.yaml`
    as the replacement, so its certificate covers the VIP.

9. Once the cluster is verified, remove the copies the restore kept, as in
   [Cleaning up after a restore](#cleaning-up-after-a-restore).

If the replacement started before the files were restored, it has already
created a new CA. Restoring files over a running node is not supported, so
uninstall and start again from step 3.

!!! warning "Uninstall deletes `/var/lib/stratum` and `/etc/stratum`"
    It also deletes the unit. Before you run it, check that the encrypted
    backup and the snapshot are outside those paths, for example in `/root` or
    `/var/backups/etcd`, or off the host.

```console
# /usr/local/bin/stratum uninstall --yes
```

## Proving a restore

etcd coming back does not show that the cluster's keys came back with it. To
test a restore, read back a Secret that you created before the snapshot. Use
these steps for a restore test on a staging control plane, and keep what they
record as the evidence of the test.

The restore needs a [node-state bundle](#back-up-node-state-with-every-snapshot),
or the [backup by hand](#what-to-back-up-by-hand), taken with the snapshot. A
snapshot alone holds neither the cluster CA nor the at-rest key, and a restore
from it cannot bring them back.

Before the snapshot, on a control plane:

1. Create a test Secret with a value that you record:

    ```console
    # /usr/local/bin/stratum kubectl -n default create secret generic restore-proof --from-literal=value=<value>
    ```

2. Take the snapshot:

    ```console
    # /usr/local/bin/stratum snapshot save
    ```

    With a recipient configured, record the snapshot, the bundle and the
    cluster CA fingerprint that the save prints, and check that
    `snapshot list` shows the bundle. Without a recipient, the save takes no
    bundle and prints no fingerprint. Record the snapshot, take the
    [backup by hand](#what-to-back-up-by-hand), then record the fingerprint
    that this command prints:

    ```console
    # openssl x509 -in /var/lib/stratum/pki/ca.crt -outform DER | sha256sum
    ```

At the restore:

3. Record the time, then do steps 1 to 6 of
    [Replacing the controller](#replacing-the-controller). Save the output of
    each restore command, for example with
    `2>&1 | tee -a /root/restore-evidence.txt`.

4. On the replacement, read the Secret back. It must print the value you
    recorded. Until the other control planes rejoin, ask the replacement's own
    API server, as the restore does:

    ```console
    # /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 -n default get secret restore-proof -o jsonpath='{.data.value}' | base64 -d
    ```

    Record the time. The time from step 3 to here is the recovery time. Under
    a profile that encrypts Secrets at rest, the API server decrypts the
    Secret with the restored key, so this also shows that the key came back.

5. Check that the cluster CA fingerprint is the one you recorded in step 2:

    ```console
    # openssl x509 -in /var/lib/stratum/pki/ca.crt -outform DER | sha256sum
    ```

6. Finish [Replacing the controller](#replacing-the-controller) from step 7.
    Then save the etcd membership, its health and the backup evidence with the
    restore output:

    ```console
    # /usr/local/bin/stratum etcdctl member list -w table

    # /usr/local/bin/stratum etcdctl endpoint health --cluster

    # /usr/local/bin/stratum snapshot list -o json
    ```

    The [backup evidence](backup-evidence.md) records saves, uploads and
    prunes, but no restore. The restore output you saved is the only record
    of the restore itself.

## Rejoining a member

Rejoin wipes one control plane's etcd and adds it back as a member of the
cluster, which it then resynchronises from. Use it on each other control plane
after a restore, and to repair a controller whose etcd has diverged or lost its
data while the cluster stays healthy.

!!! warning "Restore and rejoin are not interchangeable"
    Restore takes the cluster back to the snapshot, and everything written since
    is gone. Rejoin keeps the cluster where it is and brings one member back
    into line. Restoring a single failed member of a healthy cluster throws away
    work the other members already have.

1. Choose the seed: the node that ran `snapshot restore`, or for a repair, a
   healthy member of the same cluster. Use its own address, not the VIP: etcd
   does not listen on the VIP, so rejoin refuses it.
2. For a repair, check on the seed that every endpoint apart from the failed
    member is healthy, and that the member list is the cluster you expect:

    ```console
    # /usr/local/bin/stratum etcdctl endpoint health --cluster

    # /usr/local/bin/stratum etcdctl member list -w table
    ```

3. On the node you are rejoining, never on the seed, run:

    ```console
    # /usr/local/bin/stratum snapshot rejoin --server https://<seed-node-ip>:6443 --yes
    ```

    This form goes ahead only when rejoin can confirm that this node's own etcd
    cluster has lost quorum. Most rejoins refuse with
    `not wiping this node's etcd: <reason> ... Nothing was changed`, because
    this node's data may be newer than the seed's.

4. If it refuses, and this node's data can be discarded, run it again with
    `--force`:

    ```console
    # /usr/local/bin/stratum snapshot rejoin --server https://<seed-node-ip>:6443 --yes --force
    ```

    This node's data can be discarded when you restored the seed on purpose,
    when every other member of this node's old cluster is destroyed or kept
    off, or when you are repairing a failed member against a healthy majority.

5. After a restore, repeat on each remaining control plane, one at a time.

Each node joins as a non-voting member and becomes a voter once it has caught
up, so the seed keeps serving while it catches up. Rejoin waits while the
member makes progress, and gives up after 5 minutes without progress or 30
minutes in all. Re-running rejoin is safe after a timeout, a failure or Ctrl-C:
it resumes rather than starting over. The checks, the wait and what a re-run
does are in [Rejoin](../appendices/snapshot-reference.md#rejoin).

!!! warning "A voting member the cluster is waiting on"
    If rejoin reports that this node is a voting member the cluster needs for
    quorum, do not remove the member or wipe its data. The cluster cannot
    commit anything, its own removal included, until the member is up. etcd
    keeps retrying, and re-running rejoin waits again without wiping anything.
    Read the etcd pod's log under `/var/log/pods/kube-system_etcd-*`. Only if
    the member cannot start at all, run `snapshot restore` on the seed again
    and rejoin the other control planes, which discards what was written since
    the last restore.

The MCP `snapshot_rejoin` tool cannot pass `--force`. Run the CLI on the node.
