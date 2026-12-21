---
description: "Replace one lost controller of three while the other two keep serving."
---

# Replacing a Failed Controller

This page replaces one controller of a three-controller cluster that is lost
with its disk, while the other two still run. The cluster keeps serving
throughout, and nothing is restored from a snapshot. You need root access to a
surviving controller and to the replacement machine, and the Stratum release
the cluster runs.

## Choose the procedure

| What happened | Do this |
|---|---|
| One controller is lost with its disk, and two still run | This page |
| The controller is back with its disk intact | Power it on. If its etcd member does not catch up, see [Rejoining a member](snapshot-restore.md#rejoining-a-member) |
| Two or more controllers are lost | [Losing the controller machine](snapshot-restore.md#losing-the-controller-machine) |

## Before you begin

- Two controllers are running. Check from one of them:

    ```console
    # /usr/local/bin/stratum etcdctl endpoint health --cluster

    # /usr/local/bin/stratum etcdctl member list -w table
    ```

    The two surviving endpoints report `is healthy`, and the lost one fails.
    The list shows three members. If only one endpoint is healthy, the cluster
    has no quorum: stop, and use
    [Losing the controller machine](snapshot-restore.md#losing-the-controller-machine).

- The lost machine is powered off through its console or cloud provider, not
  only unreachable on the network.
- The replacement can reach the other controllers, and they can reach it, on
  ports 6443 and 2379-2380. See
  [Ports between nodes](../installation/index.md#ports-between-nodes).

!!! warning "Do not start the old machine again on its old disk"
    After you remove its etcd member, the old machine is no longer part of the
    cluster, but its disk still holds the cluster's certificates and old etcd
    data. Keep it powered off. Before you reuse the machine, run
    `sudo /usr/local/bin/stratum uninstall --yes` on it with its network
    disconnected, or reinstall its operating system.

## Replace the controller

Run steps 1 to 4 and step 6 on a surviving controller, steps 5, 7 and 8 on
the replacement, and step 9 on both.

1. Take a snapshot, so that you have a recovery point from before the
    membership change:

    ```console
    # /usr/local/bin/stratum snapshot save
    ```

2. If the failing controller still answers, drain it, then power it off:

    ```console
    # /usr/local/bin/stratum kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
    ```

    Skip the drain when the machine is already down.

3. Find the lost controller's etcd member, and remove it:

    ```console
    # /usr/local/bin/stratum etcdctl member list -w table

    # /usr/local/bin/stratum etcdctl member remove <ID>
    ```

    The member's name is the lost controller's hostname. Until you remove it,
    etcd counts it toward quorum, and the two remaining members tolerate no
    further failure.

4. Delete the lost controller's Node object:

    ```console
    # /usr/local/bin/stratum kubectl delete node <node-name>
    ```

    Kubernetes removes the pods that were bound to the node. Without this
    step, a replacement with the same hostname registers onto the old object
    and keeps its labels, annotations and taints.

5. Prepare the replacement machine. It can take the lost controller's
    hostname and IP address, or new ones.

    - Install the Stratum release the cluster runs, at
      `/usr/local/bin/stratum`. Do not start it.
    - If the surviving controllers have an `/etc/stratum/config.yaml`, copy
      one to the replacement at the same path. Then change only the settings
      that belong to this machine. The join refuses a `spec.network.cilium`
      block that differs from the cluster's, and a cluster domain, pod CIDR
      or service CIDR other than the cluster's.
    - On a cluster that announces the VIP over BGP, or one whose VIP belongs
      on a different interface on this machine, set `spec.vip` in that file
      as
      [Growing to three controllers](high-availability.md#growing-to-three-controllers)
      describes. Otherwise the join takes the VIP from the cluster.
    - Open ports 6443 and 2379-2380 to the other controllers in the machine's
      firewall, and the other ports in
      [Ports between nodes](../installation/index.md#ports-between-nodes).

6. Mint a control-plane token with a short lifetime:

    ```console
    # /usr/local/bin/stratum token create --control-plane --ttl 1h
    ```

    The command prints the controller join command, with the token and the CA
    pin, and the path of the certificate key file. Copy the key file to the
    replacement, for example with `scp`.

7. On the replacement, put the token in a file that only root can read, and
    run the printed join command with the two files:

    ```console
    # umask 077

    # vi /root/stratum-join-token

    # /usr/local/bin/stratum up --join https://<vip>:6443 \
      --token-file /root/stratum-join-token \
      --discovery-token-ca-cert-hash sha256:<pin> \
      --certificate-key-file <path-to-copied-key-file>
    ```

    On a cluster that runs a profile, the printed command also carries
    `--profile <name>`. Keep it.

    The join adds the replacement to etcd as a learner, a member with no
    vote, and promotes it to a voter once it has caught up. The command stays
    in the foreground as the node's supervisor. When the node has registered,
    it prints
    `stratum: node <name> registered after <time>; labeling it control-plane and stamping its version`.

8. Hand the node to systemd. Stop `stratum up` with Ctrl-C, then start the
    unit that the join installed:

    ```console
    # systemctl start stratum
    ```

9. Delete the join material. On the replacement:

    ```console
    # rm -f /root/stratum-join-token <path-to-copied-key-file>
    ```

    On the controller that minted the token, delete the key file whose path
    step 6 printed, and the token:

    ```console
    # rm -f <certificate-key-file>

    # /usr/local/bin/stratum token list

    # /usr/local/bin/stratum kubectl -n kube-system delete secret bootstrap-token-<id>
    ```

## Verify

From any controller, check that etcd has three healthy members and no
learner, and that every node is `Ready`:

```console
# /usr/local/bin/stratum etcdctl endpoint health --cluster

# /usr/local/bin/stratum etcdctl member list -w table

# /usr/local/bin/stratum kubectl get nodes
```

`IS LEARNER` is `false` for all three members. Then check that the VIP still
answers as the cluster's API server:

```console
# curl --cacert /var/lib/stratum/pki/ca.crt https://<vip>:6443/healthz
```

This prints `ok`.

## After the replacement

- **Back up the new controller's node state.** The replacement has its own
  certificates, so an earlier backup of the lost controller does not restore
  it. See
  [Back up again after adding control planes](snapshot-restore.md#back-up-again-after-adding-control-planes).
- **Recover local-path volumes from your application backups.** A volume that
  `local-path` provisioned on the lost controller was on its disk. See
  [local-path is the default StorageClass](../networking-storage/index.md#local-path-is-the-default-storageclass).

## If the join fails

- A join that refuses adds no etcd member, or removes the one it added. Fix
  what the refusal names, then re-run the same join command. See
  [If the join refuses](high-availability.md#if-the-join-refuses).
- `no other control plane connected to this node's etcd peer URL <url>`:
  a firewall blocks port 2380 between the controllers. Open the ports from
  step 5, then re-run the join.
- `holds etcd data or residue; refusing to overwrite its data or trust material`:
  the replacement machine was a cluster member before. On a healthy
  controller, list the members with
  `/usr/local/bin/stratum etcdctl member list -w table`. If the
  replacement's earlier member is still listed, remove it with
  `/usr/local/bin/stratum etcdctl member remove <ID>`. Then run
  `sudo /usr/local/bin/stratum uninstall --yes` on the replacement, and
  re-run the join. Uninstalling clears the machine's own data but does not
  change the cluster's membership.
- A join that stops part way, or whose machine restarts during it, resumes
  when you re-run the same command. See
  [When a join is interrupted](high-availability.md#when-a-join-is-interrupted).
- The token expired before the join ran: repeat steps 6 and 7.
