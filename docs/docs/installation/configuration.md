---
description: "The node configuration file, how a node picks its IP address, reusing a node name, the systemd unit and its environment, and SELinux labelling."
---

# Configuration

This page covers the settings a node reads beyond a first install: the
configuration file `/etc/stratum/config.yaml`, how a node picks its IP address,
how to reuse a node name, the systemd unit that restarts it after a reboot, and
SELinux labelling. Use it when the defaults on [Installation](index.md) do not fit your hosts or network.
Every key and its default is listed under
[Configuration keys](../appendices/paths-and-names.md#configuration-keys).

## The configuration file

Everything declarative lives in one strictly parsed file:

```yaml
# /etc/stratum/config.yaml
spec:
  # profile: <name>          # a node profile the binary registers; none by default
  operator: true
  selinux: true               # the default; false skips SELinux labelling, see SELinux
  network:
    nodeIP: 192.168.1.21        # this node's cluster address; autodetected when unset, see Node IP
    podCIDR: 10.245.0.0/16      # the default
    serviceCIDR: 10.96.0.0/12   # the default
    clusterDomain: cluster.local  # the default; fixed once the cluster is initialized
    cilium:                     # optional; the same on every control plane, see Cilium settings
      mtu: 9000
  # networkPolicy:            # optional; the same on every control plane, see Network policy
  #   defaultDeny:
  #     namespaces: [tenant-a, tenant-b]   # deny traffic between these namespaces
  vip:                        # the virtual IP (VIP) of an HA control plane; see High availability
    address: 192.168.1.10
    # bgp:                     # optional; announce the VIP over BGP instead of ARP, per control plane
    #   localASN: 64512
    #   peers: [{address: 192.168.2.1, asn: 64500}]
```

`stratum up` reads the file at the default path, or the one you pass with
`--config`. It parses the file strictly: a misspelled key is an error, and
`stratum up` does not start until you fix it.

A node's role is not configuration. You choose it when you bring the node up,
with `stratum up` for a control plane and `stratum up --worker` for a worker.

!!! note "`spec.operator: false` and a profile that requires the operator are incompatible"
    A profile can make every kubelet serving certificate bootstrap-issued, and
    the operator approves those certificates. With the operator off, no kubelet
    gets a serving certificate, and `kubectl logs`, `exec` and `top` stop
    working cluster-wide. `stratum up` refuses this combination at startup.
    Without such a profile, the operator still approves workers' serving
    certificates; see
    [Disable the operator](../cluster-admin/hardening.md#disable-the-operator-and-remove-its-admission-webhook).

### On a worker

A worker join (`stratum up --worker --server ...`) reads only
`spec.network.nodeIP`, `spec.selinux` and `spec.node` from the file. If the file sets any
other field, the join refuses to start and names the field, even when
`--node-ip` is given. On a worker, the profile and the network ranges come
from the `--profile`, `--pod-cidr`, `--service-cidr` and `--cluster-domain`
flags instead. `spec.operator` has no flag and is refused.

A key that is present counts as set, even when its value is `false`, `0` or
`""`, so `operator: false` is refused. A key with no value (`operator:`) and an
empty mapping (`vip: {}`) set nothing and are accepted.

Do not copy a control plane's file to a worker. Give the worker a file that sets
only its own address:

```yaml
# /etc/stratum/config.yaml on a worker
spec:
  network:
    nodeIP: 192.168.1.31
```

A worker restart (`stratum up --worker` without `--server`, which is what
`stratum.service` runs after a reboot) reads only `spec.selinux` from the file,
and `spec.profile` and `spec.cis` only to refuse a change of profile. It keeps
the saved settings when the file does not set them or cannot be read, and warns
when it cannot read the file.

A worker keeps the profile it joined with. A restart that names a different
one, with `--profile`, `--cis`, `spec.profile` or `spec.cis`, refuses and
changes nothing, and after a reboot the worker stays down until the file and
its profile agree. To move a worker to another profile:

1. Stop the worker: `systemctl stop stratum` for a worker that
   `stratum.service` started, or Ctrl+C in the terminal of one you started by
   hand.
2. Remove `spec.profile` and `spec.cis` from its config file, since a worker
   join refuses them.
3. Run `stratum token create` on a control plane, and run the worker join line
   it prints on the worker with its `--profile` set to `<name>`. On a cluster
   that runs a profile the line already ends with `--profile`, so change its
   value; otherwise add `--profile <name>`. The join replaces the worker's
   saved state with what the line and the config file give, so also add each
   setting the worker saved in `/var/lib/stratum/config/node.yaml` that its
   config file does not set: `--node-ip` and `--dual-stack`, and
   `--node-label`, `--node-taint` and `--runtime-handler` for labels, taints
   and runtime handlers given as flags or with `stratum runtime apply`.
   Otherwise the worker re-joins without them.

## Node labels, taints and runtime handlers

`spec.node` declares what a node says about itself:

- `labels`: labels for its Node object.
- `taints`: taints it registers with, as `key[=value]:Effect`, where the
  effect is `NoSchedule`, `PreferNoSchedule` or `NoExecute`.
- `runtimeHandlers`: extra containerd runtime handlers, by name, each the
  absolute path of an OCI runtime binary. Stratum declares them to containerd
  in `/var/lib/stratum/config/containerd.d/stratum-runtime.toml`, which only
  Stratum's containerd imports.

```yaml
# /etc/stratum/config.yaml on a GPU worker
spec:
  network:
    nodeIP: 192.168.1.32
  node:
    labels:
      topology.kubernetes.io/zone: rack-1
    taints:
      - stratum.ciq.com/unverified=true:NoSchedule
    runtimeHandlers:
      nvidia: /usr/bin/nvidia-container-runtime
```

A control plane reads `spec.node` at its first boot or `--join`, and on every
start after. The kubelet applies taints only when it registers the Node, so a
changed `spec.node.taints` reaches a Node that registers later but not the one
that exists: the restart warns once, and you change that Node's taints with
`stratum kubectl taint node`.

A worker reads `spec.node` at its join, where the repeatable `--node-label
key=value`, `--node-taint key[=value]:Effect` and `--runtime-handler
name=/path` flags add to it: a flag replaces the file's label or handler of the
same name, and its taint with the same key and effect. A worker restart reads
no `spec.node`. It keeps what the join saved, and `--node-label` or
`--runtime-handler` given on a restart replaces that whole field.
`--clear-node-labels` on a restart removes every saved label. A restart
refuses saved labels a node can no longer declare, such as
`failure-domain.beta.kubernetes.io/zone` saved by an earlier release: replace
them with `--node-label`, or remove them with `--clear-node-labels`. A node
registers its taints once, when it joins, so a restart refuses a `--node-taint`
that changes them; change a joined node's taints from a control plane with
`stratum kubectl taint node`.

A build of Stratum can give a worker join default taints. Stratum itself sets
none. Where a build sets them, a worker join that names no taint, with
`--node-taint` or in `spec.node.taints`, registers with the defaults, saves
them as it saves taints you give, and says so when it starts. A join that names
any taint registers with exactly the taints it names. `--no-default-taints`
joins a worker without the defaults; a control plane and a worker restart
refuse the flag, since neither reads them.

The kubelet applies a node's taints only when it creates the Node. A worker
reinstalled and joined again while its old Node is still in the cluster
registers onto that Node without them, and its first start warns when that
happens. Such a join waits for you to approve its certificate request, and the
operator then holds the node behind
`stratum.ciq.com/unverified=true:NoSchedule`; see
[A reinstalled worker is held when it rejoins](#a-reinstalled-worker-is-held-when-it-rejoins).
The operator adds no other taint. Add one from a control plane with
`stratum kubectl taint node <node> <taint>`, or delete the old Node with
`stratum kubectl delete node <node>` before the join, or after it and then
restart the worker, so it registers again with its taints.

A worker join refuses a runtime handler whose binary is not an executable file
on the host. Every other start only warns, so the node's other pods keep
running.

To change a running node's runtime handlers, use `stratum runtime apply`; see
[Runtime handlers](../runtime/index.md#runtime-handlers).

The node registers with its taints when it first joins. On every start, Stratum
gives the Node its `spec.node` labels and a
`runtime.stratum.ciq.com/<handler>=true` label for each runtime handler, which
that handler's RuntimeClass selects nodes by. Stratum owns every label under
`runtime.stratum.ciq.com/`: it removes any there that is not one of the node's
handlers, including a label set by hand. It also removes a label that the node
declared earlier and no longer declares, so a label you remove from `spec.node`,
or from a worker with `--node-label` or `--clear-node-labels`, leaves the Node at
its next start. It leaves every other label alone. A label removed before
Stratum began tracking the labels it applies stays on the Node until you remove
it with `stratum kubectl label node <node> <key>-`.

A node cannot declare:

- the `stratum.ciq.com/control-plane` key or keys under
  `runtime.stratum.ciq.com/`, as a label or a taint: Stratum sets them itself.
- labels in the `kubernetes.io` and `k8s.io` namespaces, which the API server
  does not let a node set on itself, other than those under
  `node.kubernetes.io/` and `kubelet.kubernetes.io/` and the topology zone and
  region labels. Label a node with `stratum kubectl label node` from a control
  plane instead.

### Releasing and holding a node

A node that joins with the `stratum.ciq.com/unverified=true:NoSchedule` taint
takes no workloads until you release it. Release it once a burn-in job that
tolerates the taint has passed:

```console
$ /usr/local/bin/stratum node release gpu-worker-1
```

`release` and `hold` act as the person who runs them. The API server checks
the request against that person's role. When the API server writes an audit
log, as with the [CIS profile](../cluster-admin/hardening.md#the-cis-profile-and-hardening-check),
the log names that person. The role `stratum:operator-l2` can hold and release
nodes; see [User roles](../cluster-admin/hardening.md#user-roles). The commands
take the kubeconfig from `--kubeconfig`, else `KUBECONFIG`, else
`~/.kube/config`. With none of those, they use the control plane's
`/var/lib/stratum/kubeconfig/admin.conf`, which only root can read, and the
API server sees the user in `admin.conf`.

If RBAC itself is broken, so that the API server refuses `admin.conf` too, run
the command as root on a control plane with
`--kubeconfig /var/lib/stratum/kubeconfig/super-admin.conf`. RBAC does not
check that kubeconfig. Use it only to recover; see
[admin.conf and super-admin.conf](../cluster-admin/hardening.md#adminconf-and-super-adminconf).

`release` makes three changes to the Node. It removes every
`stratum.ciq.com/unverified` taint. It records who released the node and when
in the `stratum.ciq.com/verified` annotation, as `<who>@<time>`. It removes the
`stratum.ciq.com/held` and `stratum.ciq.com/held-reason` annotations that a hold
left.

`--by` sets who is recorded. It defaults to the user who ran `sudo`, or to the
current user without `sudo`. It cannot be empty or contain whitespace. An
audit log names the user in the kubeconfig, whatever `--by` says. The time is
in UTC, in RFC 3339 format with fractional seconds, for example
`jane@2026-11-03T14:02:11.482913Z`.

`release` refuses a node without the taint. `--force` records it as verified
anyway, and says that it removed no taint.

A build of Stratum can add a release guard: a check a node must pass before it
is released. Stratum itself adds none. `release` runs the guard first. If the
guard refuses the node, `release` fails with the guard's reason and changes
nothing. If the guard cannot check the node, for example because it cannot
read what it judges on, `release` refuses in the same way. The guard reads
through the kubeconfig `release` acts through, so the role of the person who
runs it must be able to read what the guard judges on. When the API server
refuses the guard that read, or does not accept the kubeconfig's credentials,
`release` names the kubeconfig it acted through and does not suggest `--force`:
run it again with `--kubeconfig` for a user whose role can read it.

`--force` releases the node past the guard and records the override on the
Node. `stratum.ciq.com/release-forced` holds who forced the release and when,
as `<who>@<time>`. `stratum.ciq.com/release-forced-reason` holds what the guard
said: its refusal, or the reason it could not check the node. `release` also
prints both. A hold, or a later release that the guard allows, removes the two
annotations, so a node that carries them is in service without having passed
the guard. To find such nodes:

```console
# /usr/local/bin/stratum kubectl --kubeconfig /var/lib/stratum/kubeconfig/admin.conf get nodes -o custom-columns='NAME:.metadata.name,FORCED:.metadata.annotations.stratum\.ciq\.com/release-forced,REASON:.metadata.annotations.stratum\.ciq\.com/release-forced-reason'
```

`release` does not uncordon the node. A node still cordoned after the release
takes no workloads, and `release` prints a reminder. Uncordon it once it is
ready for workloads:

```console
$ /usr/local/bin/stratum kubectl --kubeconfig ~/.kube/config uncordon gpu-worker-1
```

The examples name `~/.kube/config`. Name the kubeconfig you ran `release` with,
as the reminder does: on a control plane, `stratum kubectl` uses `admin.conf`
unless `--kubeconfig` or `KUBECONFIG` names another.

To take a node out of service again, for a repair or a reimage, hold it:

```console
$ /usr/local/bin/stratum node hold gpu-worker-1 --reason "replacing a failed GPU"
```

`hold` adds the taint back and removes `stratum.ciq.com/verified` and the
record of a forced release. It records
who held the node and when in `stratum.ciq.com/held`, as `<who>@<time>`, and
the reason in `stratum.ciq.com/held-reason`.

New pods that do not tolerate the taint stay off the node. A burn-in job that
tolerates it still schedules. Pods already running on the node stay where they
are. To move them, drain the node:

```console
$ /usr/local/bin/stratum kubectl --kubeconfig ~/.kube/config drain gpu-worker-1 --ignore-daemonsets
```

A drain moves only evictable pods: DaemonSet pods and static pods stay on the
node.

The drain refuses pods with `emptyDir` volumes, CoreDNS among them, and leaves
them running. Their `emptyDir` data is lost when they move. Check it, and run
the drain again with `--delete-emptydir-data` only if losing it is acceptable.

CoreDNS has no PodDisruptionBudget. Before you drain a node that runs a CoreDNS
replica, check that another replica, not Terminating, is Running and Ready on
another Ready node:

```console
$ /usr/local/bin/stratum kubectl --kubeconfig ~/.kube/config -n kube-system get pods -l k8s-app=kube-dns -o wide
```

If none is, get one serving there first. On a single-node cluster, cluster DNS
is down from the drain until you uncordon and release the node: CoreDNS does
not tolerate the `stratum.ciq.com/unverified` taint, so it cannot schedule
back while the node is held.

A drain also cordons the node, and a cordoned node takes no pods, the burn-in
job included. After the maintenance, uncordon the node while it is still held.
The taint keeps other workloads off it, and the burn-in job can schedule:

```console
$ /usr/local/bin/stratum kubectl --kubeconfig ~/.kube/config uncordon gpu-worker-1
```

Leave a cordon you set for another reason in place. When the burn-in passes,
release the node.

`release` and `hold` change no other taint or annotation.

#### A reinstalled worker is held when it rejoins

A worker that is reinstalled and joins again under the name its Node still
holds does not get its join's taints, because its kubelet registers onto the
Node that is already there. The join first waits for you: the operator leaves
the certificate request of a registered name pending; see
[Reusing a node name](#reusing-a-node-name). When you approve that request, the
operator holds the node as `stratum node hold` does. It adds
`stratum.ciq.com/unverified=true:NoSchedule`, removes
`stratum.ciq.com/verified`, and records `stratum-operator@<time>` in
`stratum.ciq.com/held` and the name of the approved request in
`stratum.ciq.com/held-reason`. A node that already carries the taint with the
value `true` is left as it is, with who held it and the reason they gave.

The operator that leads looks for approved requests every 20 seconds, so the
hold can land that long after the approval, or later while leadership moves to
another control plane, and the node can register in that time. To leave no
gap, hold the node yourself before you approve the request.

The hold keeps new pods off the node. Pods bound to the Node before the
reinstall are still bound to it, and the reinstalled kubelet can start them
again; drain the node before you reinstall it to move them.

Release the node once you have verified it:

```console
# /usr/local/bin/stratum node release gpu-worker-1
```

The operator holds a node once for each approved request, so a node you release
stays released. Only the control plane whose operator leads places the hold,
and the hold is recorded in the cluster, so a change of leader does not repeat
it. The operator holds only a node whose Node existed before the request was
made, and only for a request it did not approve itself: a worker joining under
a new name is not held. With `spec.operator: false` on every control plane,
nothing holds a rejoined node; hold it yourself.

## RuntimeClasses

`spec.runtimeClasses` names the runtime handlers the cluster publishes a
RuntimeClass for. A control plane reads it on every start. Each RuntimeClass
carries the handler's name and schedules its pods onto the nodes labelled
`runtime.stratum.ciq.com/<handler>=true`, which are the nodes that declare the
handler in `spec.node.runtimeHandlers`. None is a default: a pod runs under a
handler only when its `runtimeClassName` names it.

```yaml
# /etc/stratum/config.yaml on a control plane
spec:
  runtimeClasses:
    - nvidia
```

Removing a name deletes its RuntimeClass, and an empty list deletes them all.
`runc` is containerd's default handler and needs no RuntimeClass, so the list
refuses it. The operator publishes them, so the list refuses `spec.operator:
false`, and a control plane refuses to turn the operator off while any are
published.

A RuntimeClass the cluster already has under a listed name, such as one a GPU
operator installed, is left as it is: Stratum neither changes it nor deletes it
when the name leaves the list, and the operator logs `RuntimeClass <name>
already exists and is not Stratum's`. Pods naming it run under that class.
Delete it to have Stratum publish its own.

Stratum stages the RuntimeClasses in the `runtime-classes` directory under the
operator's manifests directory. A control plane refuses to start while that
directory holds a manifest Stratum did not stage there, naming it: move your
own manifests to a directory of their own.

!!! warning "Every control plane must carry the same list"
    The RuntimeClasses are cluster-wide, but each control plane renders them
    from its own config file, and each `stratum up` records its render as the
    cluster's desired add-ons. The operator's leader applies add-ons only while
    its own render matches that record. A control plane started with a
    different list therefore stops the leader applying every bundled add-on,
    Cilium and CoreDNS among them, until the lists match again; the operator
    logs `staged tree digest ... does not match the recorded desired
    generation` meanwhile. To change the list, edit it on every control plane,
    then restart `stratum up` on each. A worker's config file cannot set it.
    A rolling upgrade with the list set pauses them the same way until every
    control plane runs a release that renders RuntimeClasses: an older one
    renders none.

[GPUs](../cluster-admin/gpus.md) uses a handler and its RuntimeClass to give
pods an NVIDIA GPU.

## Node IP

A node takes its IP from the first of these that is set:

1. `--node-ip`
2. `spec.network.nodeIP`
3. `$NODE_IP`
4. the source address of the host's default route

Stratum finds the default route's source address without sending a packet, so
the route needs no internet behind it. With no default route, `stratum up` uses
the host's global unicast IPv4 address if there is exactly one. Loopback,
link-local and IPv6 addresses do not count. With none, or more than one,
`stratum up` stops and asks you to set the address. Every start reads
`--node-ip` and `$NODE_IP`, and every start except a worker restart also reads
`spec.network.nodeIP`:

```console
# NODE_IP=192.168.1.21 stratum up
```

On a host with more than one network interface, set the address explicitly. The
default route may be on a network the other nodes cannot reach.

A worker join checks the address before it prepares the host or contacts the
cluster. The address must be one IPv4 address, or a `v4,v6` pair with the IPv4
address first. The join refuses anything else, and also refuses a loopback,
all-zeros, multicast or link-local address, which the kubelet never registers
as a node IP, and the broadcast address (`255.255.255.255`), which names every
host on the link rather than one node.

Every start logs the node IP and where the address came from.

### The saved address

A node saves its IP in its [NodeState](../appendices/glossary.md), the node's
saved state in `/var/lib/stratum/config/node.yaml`, at its first start, and keeps that address
on every later start. Editing `spec.network.nodeIP` or `$NODE_IP` afterwards has
no effect, so a rebooted node comes back on the address its certificates and
etcd membership name.

To move a worker to a new address, stop it, then start it with `--node-ip`.
`stratum up` refuses while the worker's supervisor runs, before it saves the
address. A worker that `stratum.service` started, as after a reboot, stops with
`systemctl`; one you started by hand stops when you press Ctrl+C in its
terminal:

```console
# systemctl stop stratum

# /usr/local/bin/stratum up --worker --node-ip 192.168.1.32
```

The worker saves the new address, so the bare `stratum up --worker` that
`stratum.service` runs after a reboot keeps it. The restart checks the address
as a join does, and against the worker's stack. A single-stack worker takes
only one IPv4 address. A dual-stack worker, one that joined with `--dual-stack`
or with a `v4,v6` pair, takes only a `v4,v6` pair with the IPv4 address first.
A refused restart stops without starting the worker and saves nothing. A worker
that joins again (`stratum up --worker --server ...`) picks its address afresh
from the list above.

The operator approves a serving certificate only for the addresses it
[recorded](../cluster-admin/hardening.md#disable-the-operator-and-remove-its-admission-webhook)
when it first saw the worker. After a move it denies the worker's requests, and
`kubectl logs`, `exec` and `top` fail for its pods, until you remove the record.
On a control plane, find the worker's claim and remove its addresses:

```console
# /usr/local/bin/stratum kubectl -n kube-system get configmaps -l stratum.ciq.com/node-client-claim=true -o custom-columns=CLAIM:.metadata.name,NODE:.data.nodeName,ADDRESSES:.data.servingAddresses

# /usr/local/bin/stratum kubectl -n kube-system patch configmap <claim> --type=json -p '[{"op":"remove","path":"/data/servingAddresses"}]'
```

The operator records the address the worker reports now, and approves its next
request, within about a minute. Do this only once the worker runs on its new
address.

A control plane's address cannot change in place. `--node-ip` outranks the
saved address on a control plane, but `stratum up` then refuses to start etcd
on an address its cluster does not know. To move a control plane in a
high-availability (HA) cluster:

1. From a remaining control plane, find this node's etcd member with
   `stratum etcdctl member list` and remove it with
   `stratum etcdctl member remove <member-id>`.
2. On this node, copy any manifest stacks you added out of
   `/var/lib/stratum/manifests/`, which uninstall deletes. Then run
   `sudo /usr/local/bin/stratum uninstall --yes`. Without `--yes` it only
   lists what it would remove and keeps the node's old state, certificates and
   etcd data.
3. If you added manifest stacks, put them back in
   `/var/lib/stratum/manifests/`. Otherwise this node can delete them from the
   cluster after it joins; see
   [Manifests in an HA cluster](../cluster-admin/index.md#manifests-in-an-ha-cluster).
4. Join the node again with its new IP.

To recover a failed or interrupted join on the same node and address, run
`stratum up --join` again; see
[When a join is interrupted](../cluster-admin/high-availability.md#when-a-join-is-interrupted).

## Reusing a node name

The Stratum operator approves a worker's client certificate signing request
(CSR) only when no other node holds that node name. A name stays claimed after
its Node or CSR is deleted. A machine rebuilt under a name that was used before
therefore waits for you, even after `stratum uninstall` removed its old Node.
[If a worker's certificate request stays pending](index.md#if-a-workers-certificate-request-stays-pending)
shows how to list the request and what to check before you approve it.

Give the rebuilt machine a new name when you can. To reuse the name, first make
sure the old node's credential can no longer authenticate, and
[check the request](index.md#check-a-request-before-you-approve-it): its
annotations may not come from the operator. If more than one request for the name
is pending, do not delete the claim yet: follow the order in those checks until
only the rebuilt machine's new request is pending. Then list the name claims,
delete the claim for that name and approve the request by hand, within 15 minutes
of the join:

```console
# /usr/local/bin/stratum kubectl -n kube-system get configmaps -l stratum.ciq.com/node-client-claim=true -o custom-columns=CLAIM:.metadata.name,NODE:.data.nodeName,OWNER:.data.csrName

# /usr/local/bin/stratum kubectl -n kube-system delete configmap <claim>

# /usr/local/bin/stratum kubectl certificate approve <csr>
```

Deleting the claim also removes the addresses recorded for the name. If you
approve the request without deleting it and the rebuilt machine has another
address, clear the record as for [a worker you move](#the-saved-address).

If the old Node is still registered when you approve the request, the operator
holds the node until you release it; see
[A reinstalled worker is held when it rejoins](#a-reinstalled-worker-is-held-when-it-rejoins).

When every control plane runs with `spec.operator: false`, nothing approves
these requests.
[Check each request](index.md#check-a-request-before-you-approve-it), then
approve it by hand with `stratum kubectl certificate approve <csr>`.

## Network ranges and cluster domain

The pod and service CIDRs are fixed when the cluster is created. The cluster's
first control plane reads `spec.network.podCIDR` and `serviceCIDR` at its first
start and records them in `/var/lib/stratum/pki/netconfig`. A joining control
plane inherits the recorded ranges and checks its config against them. If
either field names a different range, the join stops and names the field,
your value and the cluster's. A fresh join stops before it issues a certificate
or touches etcd. A re-run that resumes an interrupted join is refused the
same way, although by then it has issued its certificates and may already
have added its etcd member. Remove the field or set it to the recorded range,
then run the join again.

On every later start a node uses its recorded ranges. If the file names
different ones, the node ignores them and logs a warning that changing them
needs a cluster rebuild. The `--pod-cidr`, `--service-cidr` and
`--cluster-domain` flags belong only to `--worker`; a control plane given one
stops and asks you to set the corresponding field in `spec.network` instead.
See [Network configuration](../networking-storage/index.md#network-configuration).

The cluster domain is recorded the same way. A file that names a different
domain is refused: `stratum up` does not start the control plane until you
remove the field or set it to the recorded domain. See
[Cluster domain](../networking-storage/index.md#cluster-domain).

## The systemd unit

On a systemd host, `stratum up` installs and enables
`/etc/systemd/system/stratum.service` every time it starts. The unit runs the
node's steady-state command, not the command you typed:

| Node | `ExecStart` |
|---|---|
| control plane | `stratum up --config <path>`, plus `--profile <name>` if the node runs a profile; a relative `--config` is saved as an absolute path |
| worker | `stratum up --worker`, which resumes from the saved NodeState |

The unit never holds the join flags `--join`, `--server`, `--token`,
`--token-file`, `--discovery-token-ca-cert-hash`, `--certificate-key` and
`--certificate-key-file`. They are single-use credentials, and a reboot never
joins again.

`stratum up` reinstalls and re-enables the unit whenever its command changes or
it is not enabled, so a failed `systemctl enable` is retried on the next start.
If it cannot install the unit, the node still starts and prints a warning. On a
host without systemd, Stratum skips the unit, and you restart the node after a
reboot yourself.

If the unit is masked, `stratum up` does not touch it. It warns and starts the
node without installing or enabling the unit. To restore reboot persistence,
unmask the unit the way it was masked, then run `stratum up` again. For a unit
masked with `systemctl mask`:

```console
# systemctl unmask stratum
```

For a unit masked with `systemctl mask --runtime`:

```console
# systemctl unmask --runtime stratum
```

To keep a node from starting at boot without uninstalling it, disable the unit:

```console
# systemctl disable --now stratum
```

`--now` also stops the node, but only when it runs as `stratum.service`, for
example after a reboot. A first `stratum up` you started by hand keeps running.

### Environment for the unit

A process systemd starts does not inherit your shell's environment. To give the
node environment variables across a systemd-managed restart, write them to
`/etc/stratum/stratum.env`. The unit reads it with:

```ini
EnvironmentFile=-/etc/stratum/stratum.env
```

The leading `-` makes the file optional, and Stratum never creates it. Its main
use is S3 credentials for scheduled snapshot uploads: `stratum snapshot
schedule` never writes environment credentials to disk, so unless
`snapshot.conf` holds them, the node needs them in its environment. See
[Snapshot & Restore](../cluster-admin/snapshot-restore.md#credentials-for-remote-storage).

The file holds secrets. Create it owned by root with mode `0600`:

```console
# install -m 0600 -o root -g root /dev/null /etc/stratum/stratum.env

$ sudoedit /etc/stratum/stratum.env
```

Write one `KEY=value` per line. systemd reads the file only when it starts the
unit, so a change takes effect on the next systemd-managed start, such as after
a reboot. A `stratum up` you start by hand uses your shell's environment
instead. `stratum uninstall` deletes the file with the rest of `/etc/stratum`.

## SELinux

On an SELinux host, Stratum labels its files on every start so that its
components run in the domains `container-selinux` defines, and each container
runs confined. The node needs the packages in
[Required packages](index.md#required-packages).

### What Stratum labels

Every `stratum up` registers these file contexts with `semanage fcontext`,
reusing the types `container-selinux` defines, and relabels the files to match:

| Path | Type |
|---|---|
| `/usr/local/bin/stratum` | `container_runtime_exec_t` |
| `/var/lib/stratum` and everything under it | `container_var_lib_t` |
| `/var/lib/stratum/bin/*` | `container_runtime_exec_t` |
| `/var/lib/stratum/dns` and everything under it, CoreDNS's upstream `resolv.conf` | `container_ro_file_t`, read-only to containers |
| `/run/stratum` and everything under it | `container_var_run_t` |
| `/etc/systemd/system/stratum.service` | `container_unit_file_t` |
| `/var/lib/stratum/containerd`, `/var/lib/stratum/kubelet`, `/run/stratum/containerd` | labelled as `/var/lib/containerd`, `/var/lib/kubelet` and `/run/containerd` are |

Stratum registers each context on the path the distribution's policy labels it
by. On Rocky Linux 9, which labels `/run` as `/var/run`, the `/run/stratum`
context is listed as `/var/run/stratum`, and the unit's as
`/usr/lib/systemd/system/stratum.*`. For the same reason, Stratum registers
copies of the policy's `/var/run/containerd` contexts under
`/var/run/stratum/containerd` there, instead of an equivalence.

Started by systemd, `stratum`, containerd, the shims and the kubelet run as
`container_runtime_t`. Stratum also creates and labels
`/opt/local-path-provisioner`, so the local-path provisioner can create volumes
there. On the start that first registers the contexts, the `stratum up` process
keeps the domain it started in. It moves to `container_runtime_t` when it next
restarts, for example at the next reboot.

The first start that registers the contexts relabels everything under
`/var/lib/stratum` and `/run/stratum`, and prints a line when it does. This
takes longer on a node with many images. The relabel stays on those
directories' filesystems, so it does not change the labels of running
containers' mounts or pod volumes. Later starts relabel only the binaries, the
unit file, the local-path directory and CoreDNS's upstream directory. Every
start resets `/usr/local/bin/stratum` and the binaries in
`/var/lib/stratum/bin` with `restorecon -F`, so they do not keep a type a
plain `restorecon` leaves alone, such as `home_bin_t`. Once a
node is labelled, payload extraction, `stratum upgrade` and `stratum rollback`
label each file before it replaces the old one.

Two files record the state of the relabel:

| File | Meaning |
|---|---|
| `/var/lib/stratum/selinux-relabel-pending` | a relabel started and has not finished; the next start relabels again |
| `/var/lib/stratum/selinux-labels` | the node was labelled at least once; it does not mean the latest relabel finished |

A start with SELinux disabled removes `selinux-labels`, so the next start with
it enabled relabels everything. `stratum uninstall` removes both.

Stratum records the contexts it registered in
`/var/lib/stratum/selinux-contexts`, and deletes any it no longer registers. It
never touches contexts you added for other paths. To list the contexts Stratum
added:

```console
# semanage fcontext -l -C
```

### Opting out

To run without these labels, set `spec.selinux: false` in the node's
`/etc/stratum/config.yaml` and restart Stratum. A worker reads the setting on
every start too. Stratum then registers no contexts, relabels nothing and labels
no file it writes. A profile that requires SELinux refuses `spec.selinux: false`.

A worker keeps a saved opt-out while the file does not set `spec.selinux`, so
removing the line does not end it. To turn labelling back on, set
`spec.selinux: true` and restart Stratum.

Opting out does not remove the contexts an earlier start registered.
`/var/lib/stratum/selinux-contexts` lists them, one per line: a file context as
`SPEC FILE-TYPE TYPE`, an equivalence as `TARGET = SOURCE`. Lines that start
with `policy` record the policy's own contexts; leave them. Delete each file
context, then each equivalence, then relabel. For example, on Rocky Linux 9:

```console
# semanage fcontext -d -f a '/var/run/stratum(/.*)?'

# semanage fcontext -d -e /var/lib/containerd /var/lib/stratum/containerd

# restorecon -R -x /var/lib/stratum /run/stratum /usr/local/bin/stratum /etc/systemd/system/stratum.service
```

`stratum uninstall` removes Stratum's contexts for you, each only while the
policy still holds it as Stratum registered it, so a context you set for the
same path stays. It then relabels `/usr/local/bin/stratum`, which it leaves in
place, to the policy's default.

### Containers

On a labelled node, Stratum's containerd runs with `enable_selinux = true` in
`/var/lib/stratum/config/containerd.toml`, and each container gets its own
SELinux label:

| Pod | Runs as |
|---|---|
| An ordinary pod | `container_t` with its own pair of categories, such as `s0:c123,c456`, so its processes cannot reach another pod's files |
| A privileged pod, the Cilium agent, and the node Jobs Stratum runs for upgrades and CA rotation | `spc_t`, which `container-selinux` leaves unconfined |
| etcd, kube-apiserver, kube-controller-manager, kube-scheduler and kube-vip | `spc_t`: their manifests set `seLinuxOptions.type: spc_t`, as they read the node's PKI, kubeconfigs and etcd data |

A pod's `seLinuxOptions`, such as `level`, are applied.

A node is labelled once `/var/lib/stratum/selinux-labels` exists. On a node that
opted out with `spec.selinux: false`, or that lacks the policy packages,
`enable_selinux` stays off. Every container then keeps the label it inherits,
all containers on the node share it, and SELinux separates nothing. Stratum
rewrites the containerd config and restarts containerd when this changes.
Running containers keep their labels until they are recreated.

**hostPath volumes.** A `container_t` pod cannot read a host directory with a
host type, such as `usr_t` or `var_lib_t`. Label a directory that pods use
`container_file_t`, or run the pod privileged, which the `baseline` and
`restricted` Pod Security levels refuse:

```console
# semanage fcontext -a -t container_file_t '/srv/data(/.*)?'

# restorecon -R /srv/data
```

Local-path volumes are `container_file_t:s0`, with no categories, so categories
do not separate them from one another.

A `container_t` pod cannot connect to Stratum's kubelet, which runs as
`container_runtime_t`. A device plugin cannot register through
`/var/lib/kubelet/device-plugins/kubelet.sock`, and a pod cannot read the
pod-resources API at `/var/lib/stratum/kubelet/pod-resources/kubelet.sock`, as
a GPU metrics exporter does. The connect fails with `permission denied`, which
a device plugin may report only as a registration timeout before it retries.
`container_device_plugin_t`, the type `container-selinux` defines for device
plugins, is refused too. Run such a pod as `spc_t`:

```yaml
securityContext:
  seLinuxOptions:
    type: spc_t
```

`privileged: true` runs it as `spc_t` too, and some plugins need it for other
reasons. The `baseline` and `restricted` Pod Security levels refuse both, so
run such a pod in a namespace that does not enforce them, such as one labelled
`pod-security.kubernetes.io/enforce: privileged`. The audit log shows the
refusal as `denied { connectto }` on `tclass=unix_stream_socket` with
`tcontext=system_u:system_r:container_runtime_t:s0` for the device-plugin
socket, and as `denied { write }` on `tclass=sock_file` for the pod-resources
socket.

**Troubleshooting.** An absence of access vector cache (AVC) denials does not
mean containers are confined: an unconfined domain has nothing to deny. To see
the label a container runs with, replace `PROCESS_NAME` with the name of a
process running in it. To list recent denials, run `ausearch`:

```console
$ ps -eZ | grep PROCESS_NAME

# ausearch -m AVC -ts recent
```

When its standard input is a pipe, as in a command passed to `ssh`, `ausearch`
searches that input instead of the audit log and finds no denials. Add
`--input-logs` there.

## AppArmor

On a host with AppArmor, such as Ubuntu, each container runs under
containerd's profile, `cri-containerd.apparmor.d`, unless its pod sets another
`appArmorProfile`. runc switches to that profile after it has dropped to the
container's capabilities. When the kernel setting
`kernel.apparmor_restrict_unprivileged_unconfined` is `1`, as on Ubuntu 26.04,
the kernel then stacks the profile on `unconfined` instead of switching to it,
unless runc itself runs under a profile. Ubuntu's `apparmor` package ships one,
named `runc`, for `/usr/bin/runc` and `/usr/sbin/runc`, but Stratum's runc is
`/var/lib/stratum/bin/runc`.

So when the setting is `1`, every `stratum up` loads a `runc` profile that also
covers `/var/lib/stratum/bin/runc`, before containerd starts. It loads it with
`apparmor_parser`, from the `apparmor` package, which is also the package that
sets the restriction:

- It is the host's `/etc/apparmor.d/runc` with `/var/lib/stratum/bin/runc`
  added to the paths it attaches to, so Ubuntu's own runc keeps the profile
  Ubuntu gives it.
- If the host has no `/etc/apparmor.d/runc`, or it is disabled in
  `/etc/apparmor.d/disable/`, the profile covers `/var/lib/stratum/bin/runc`
  alone.
- If Stratum cannot add its runc to the host's file, which needs exactly one
  `profile runc <path>` line, it loads that profile of its own instead and
  warns. The host's own runc then runs without the host's profile until the
  host loads it again, and `stratum runtime check` warns until the file is
  fixed or disabled.
- It then starts `/var/lib/stratum/bin/runc` stopped, before any of its code
  runs, to read the label the kernel gave it, and the start fails unless that
  label is `runc`.
- Reloading the host's profiles, as `systemctl reload apparmor` does, puts the
  host's own `runc` profile back. Stratum looks again as soon as the kernel's
  AppArmor policy changes, and every minute besides, and loads its profile
  again. It logs a failure to load it when the failure first happens
  and when it changes.
- A kernel that forbids `ptrace` altogether (`kernel.yama.ptrace_scope` set to
  `3`) does not allow reading runc's label. The start and
  `stratum runtime check` then warn that they could not check, and Stratum does
  not load its profile again when the host's profiles are reloaded: run
  `sudo systemctl restart stratum` after you reload them.
- `stratum runtime check` exits 1 while the setting is `1` and the kernel's
  `runc` profile does not cover `/var/lib/stratum/bin/runc`, and while any
  container process still runs with a stacked label.
- A cluster upgrade checks on each node, before it changes the node, that the
  profile can be built and compiled there, and refuses the node when it cannot.
- `stratum uninstall` loads the host's own `runc` profile again, or removes the
  `runc` profile when the host loads none.

When the setting is `0`, as on Ubuntu 24.04, Stratum loads nothing. To see the
setting, and whether Stratum's runc runs under the `runc` profile:

```console
$ cat /proc/sys/kernel/apparmor_restrict_unprivileged_unconfined

# /usr/local/bin/stratum runtime check
```

**Without the profile**, a container's processes run as
`cri-containerd.apparmor.d//&unconfined`, and containerd's profile denies
signals between them. `kill` fails with `Permission denied`, `timeout` does not
stop its command, an exec liveness probe that signals a child fails, and
programs that signal their own processes, such as PostgreSQL, stop working.
Host profiles also apply inside the container: Ubuntu's profile for
`/usr/bin/nslookup` makes `nslookup` in a container exit with code 139. The
kernel log shows the denials:

```console
# journalctl -k | grep 'apparmor="DENIED"' | grep 'operation="signal"'
```

**Running containers keep their label.** Exec sessions started after the
profile was loaded get the container's profile alone, but a process started
before keeps the stacked label until its pod is recreated or the node reboots.
That includes the control plane's static pods, which deleting the pod does not
recreate, so rebooting the node is the simplest way. `stratum runtime check`
names the processes still stacked, as does:

```console
# ps -eo label,pid,comm | grep '//&unconfined'
```

**Localhost profiles.** Stopping a container, runc sends its signals as `runc`.
A profile of your own that mediates signals must accept them from runc, as
containerd's profile does, or the pod cannot be stopped: its deletion hangs, and
the kernel logs `apparmor="DENIED" operation="signal" ... signal=kill
peer="runc"`. Add this rule to such a profile:

```text
signal (receive) peer=runc,
```

A profile with no `signal` rules at all does not mediate signals and needs
nothing.

**Unconfined pods.** A pod with `appArmorProfile: {type: Unconfined}` runs as
`runc (unconfined)` rather than `unconfined`. Like the host's own runc, it is
then exempt from Ubuntu's restriction on unprivileged user namespaces,
`kernel.apparmor_restrict_unprivileged_userns`.

**Runtime handlers.** A handler in `spec.node.runtimeHandlers` whose binary
runs `runc` from its `PATH` runs Stratum's runc and is covered. A handler whose
own binary is the OCI runtime, at a path no host profile covers, runs
unconfined, and its containers are stacked the same way. Stratum does not cover
it. To cover it, add its path to the paths `/etc/apparmor.d/runc` attaches to
and restart Stratum, which builds its profile from that file.
