# Networking & Storage

Stratum installs Cilium for pod networking, network policy and Services,
CoreDNS for cluster DNS, the `local-path` provisioner as the default
StorageClass, and etcd as the cluster datastore. This page says what each of
them does in a Stratum cluster, and how to configure the pod and service
ranges, the cluster domain and Cilium. Set the network values in
`/etc/stratum/config.yaml` before the first controller starts, because most of
them cannot change afterwards.

`stratum version --components` prints the versions of Cilium, its Envoy proxy,
CoreDNS, local-path and the other components the binary carries.

## Cilium

Cilium is the cluster's only container network interface (CNI) plugin. The
operator applies it at bring-up. It provides pod networking, network policy
and Service load balancing.

Stratum does not ship kube-proxy. Cilium's kube-proxy replacement implements
Services, so the cluster has one service dataplane. Services behave as they do
on any Kubernetes cluster. A diagnostic script, DaemonSet or runbook that
expects a `kube-proxy` pod or kube-proxy's iptables rules does not find them.
See Cilium's
[kube-proxy replacement](https://docs.cilium.io/en/stable/network/kubernetes/kubeproxy-free/)
documentation for how it handles Services.

The maximum transmission unit (MTU), the interfaces Cilium attaches to, its
BGP control plane and native routing are set under `spec.network.cilium`. See
[Cilium settings](#cilium-settings). The policies Stratum applies, and how to
deny traffic between namespaces, are under [Network policy](#network-policy).

## LoadBalancer Services

A `type: LoadBalancer` Service gets its address from Cilium's load-balancer IP
address management (LB-IPAM), out of a `CiliumLoadBalancerIPPool` you create.
On a flat layer 2 (L2) network, Cilium's *L2 announcements* make that address
reachable. One Cilium agent answers ARP requests for the address on the local
segment, and the other machines on the segment send their traffic for it to
that node. On a routed layer 3 (L3) fabric, advertise the addresses over BGP
instead, with `bgpControlPlane` in [Cilium settings](#cilium-settings).

L2 announcements are on in every cluster, but Cilium announces nothing until
you add a pool and a policy. For example, to announce addresses `192.0.2.200`
to `192.0.2.220` on interfaces whose names start with `eth`:

```yaml
apiVersion: cilium.io/v2
kind: CiliumLoadBalancerIPPool
metadata:
  name: lan
spec:
  blocks:
  - start: 192.0.2.200
    stop: 192.0.2.220
---
apiVersion: cilium.io/v2alpha1
kind: CiliumL2AnnouncementPolicy
metadata:
  name: lan
spec:
  interfaces: ["^eth[0-9]+"]
  loadBalancerIPs: true
```

The pool must hold free addresses on the same L2 segment as the interfaces the
policy names, outside any DHCP range. Without a `serviceSelector`, the policy
covers every LoadBalancer Service. Without a `nodeSelector`, any node can
answer. Cilium announces a Service that sets no `loadBalancerClass`, or sets
`loadBalancerClass: io.cilium/l2-announcer`.

!!! warning "Traffic is dropped with `externalTrafficPolicy: Local`"
    Cilium chooses the announcing node without regard to where the Service's
    pods run. With `externalTrafficPolicy: Local`, traffic can reach a node
    with no local endpoint and be dropped. Leave such Services on the default
    `Cluster` policy.

One node at a time announces each address: the holder of a Lease in
`kube-system` named `cilium-l2announce-<namespace>.<service>`. If that node
goes down, another agent takes the Lease once it expires, after 15 seconds,
and starts answering. All the traffic for one address passes through the node
that holds its Lease. Each agent renews its Leases every few seconds, and
those requests count against the agent's Kubernetes API rate limit. Test
before you announce hundreds of Services from one cluster.

A Stratum upgrade, or a change to [Cilium settings](#cilium-settings), that
changes the Cilium configuration restarts the Cilium agents one node at a time,
and restarts the Cilium operator. Existing connections keep flowing while an
agent restarts. No new pod starts on that node until the agent is back. On a
single-node cluster, that is the whole cluster.

## externalIPs on Services

A Service can list addresses in `spec.externalIPs`. Cilium then sends traffic
for each of those addresses, on the Service's ports, to the Service's pods. It
does not check whose address it is. If a Service lists a node's address and
port 6443, connections to the API server at that address go to the Service's
pods instead.

So only an administrator can set `externalIPs`. The ValidatingAdmissionPolicy
`stratum-service-external-ips` refuses these writes to everyone else:

- creating a Service with `externalIPs`, or adding an address to one;
- giving a Service that lists addresses a port or protocol it did not have.

Every other change to a Service stays allowed. `cluster-admin`, when bound with
a ClusterRoleBinding, passes the policy, and so does `system:masters`. A
[HelmChart](../cluster-admin/hardening.md#helmchart-installs-run-as-the-requester)
outside a privileged namespace installs as the person who requested it, so the
policy applies to that person. To give a Service an address of its own, prefer
a [LoadBalancer Service](#loadbalancer-services), whose address comes from a
pool you create.

Every control plane creates the policy and its binding when it starts, with
the operator on or off. It checks them every minute, and restores them if they
were changed or deleted.

### Allow externalIPs

To let someone else set `externalIPs`, grant them the permission `use` on
`externalips.stratum.ciq.com`, and list the addresses in `resourceNames`. For
example, to let the ServiceAccount `deployer` in the namespace `team-a` use
`192.0.2.50`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: external-ip-team-a
rules:
- apiGroups: [stratum.ciq.com]
  resources: [externalips]
  resourceNames: ["192.0.2.50"]
  verbs: [use]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: external-ip-team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: external-ip-team-a
subjects:
- kind: ServiceAccount
  name: deployer
  namespace: team-a
```

- The grant must be a ClusterRoleBinding. A RoleBinding does not pass the
  policy, even one to `cluster-admin`.
- The grant does not allow creating Services. The person also needs that right
  in their own namespace, and can use the address in every namespace where they
  have it.
- Write each address in `resourceNames` exactly as the Service lists it.
- One write can claim at most two addresses that are granted by name. Add more
  in further writes.
- Without `resourceNames`, the grant covers every address, with no limit on
  how many.

!!! warning "Never grant a node's address or the VIP"
    Whoever may use an address can take any port on it. On a node's address or
    the VIP, that includes the API server's port 6443 and the kubelet's port
    10250. A grant without `resourceNames` includes those addresses.

The policy does not cover the addresses in a LoadBalancer Service's status,
which Cilium also serves. Do not let tenants write `services/status`. The
built-in `edit` and `admin` roles cannot, but a role that allows every resource
in a namespace can.

### Services that already list externalIPs

The policy refuses only new changes. A Service that listed addresses before the
policy was in place, such as on a cluster upgraded from an earlier release,
keeps them. List those Services, and remove any address you did not intend:

```console
# /usr/local/bin/stratum kubectl get services -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,EXTERNAL-IPS:.spec.externalIPs
```

## CoreDNS

CoreDNS serves cluster DNS at the usual Service address.

### Where pods' upstream DNS comes from

CoreDNS answers cluster names itself. It forwards every other name to the
resolvers of the node it runs on, as the upstream Kubernetes default does.
Private zones, such as a Route 53 private hosted zone, split-horizon names and
corporate DNS, resolve in pods once they resolve on the nodes that run CoreDNS.

A pod queries the CoreDNS Service, and the replica that answers can be on
another node. CoreDNS can run on any node, controllers included. Make site DNS
resolvable on every node, or different replicas give different answers.

Only CoreDNS forwards through a resolver that Stratum chooses. The kubelet
keeps the node's `/etc/resolv.conf`. Every other pod that uses the node's DNS
(`dnsPolicy: Default`, and host-network pods such as the control plane)
resolves exactly as the node does, including through loopback resolvers such
as a local dnsmasq or systemd-resolved's stub.

Each time Stratum starts on a node, it chooses what that node's CoreDNS pods
forward through:

| The node's resolvers | CoreDNS forwards through |
| --- | --- |
| `/etc/resolv.conf` names only nameservers a pod can reach | the node's `/etc/resolv.conf`, as the kubelet hands it to the pod |
| `/etc/resolv.conf` names none a pod can reach, and `/run/systemd/resolve/resolv.conf` names only reachable ones (systemd-resolved's `127.0.0.53` stub) | a copy of `/run/systemd/resolve/resolv.conf` |
| the first of those two files that names a reachable nameserver also names unreachable ones | a copy with only the reachable nameservers |
| neither file names a nameserver a pod can reach | `8.8.8.8` and `1.1.1.1` |

For every row but the first, Stratum writes the copy to
`/var/lib/stratum/dns/resolv.conf`, which the CoreDNS pod mounts. For the first
row, it removes that file. A CoreDNS pod on a node that has not written the
file, such as a node not yet upgraded in a rolling upgrade, makes the same
choice itself when it starts, by the same rows.

A pod has its own network namespace, so some of the node's nameservers are
unreachable from inside one. Stratum leaves these out:

- A loopback or unspecified address, such as `127.0.0.53` or `0.0.0.0`. Inside
  the CoreDNS pod, that address is CoreDNS itself, so CoreDNS would forward to
  itself and stop.
- An IPv6 link-local address (`fe80::`). It names one of the node's links, not
  the pod's.
- Any other IPv6 address, unless the cluster is dual-stack. An IPv4-only pod
  has no IPv6 route.

A node tells whether its pods have IPv6 from the pod and service ranges it
recorded. A worker that joined from a release that did not record those ranges
counts as IPv4-only, and says so when it leaves an IPv6 nameserver out. If such
a worker needs IPv6 resolvers, rejoin it with the command
`stratum token create` prints. Stratum keeps an IPv4 link-local resolver, such
as the AWS VPC resolver `169.254.169.253`, because the node routes it.

When the choice is not the first row, Stratum logs it at each start: the file
CoreDNS forwards through, its nameservers, and every nameserver left out with
the reason, or a file it could not read. For example:

```text
stratum: CoreDNS forwards through /var/lib/stratum/dns/resolv.conf (10.0.0.2, from /run/systemd/resolve/resolv.conf); left out 127.0.0.53 from /etc/resolv.conf: loopback
```

For the last row, the line starts with
`WARN: neither /etc/resolv.conf nor /run/systemd/resolve/resolv.conf names a nameserver a pod can reach`.
Give the node a nameserver that pods can reach, then follow the steps below.

There is no cluster-level forwarder setting. The operator restores the CoreDNS
ConfigMap if you edit it by hand. To change where pods resolve:

1. Change the resolver on every node that can run CoreDNS.
2. Restart Stratum on each of those nodes, so that it chooses again from the
   new resolvers. This does not restart running pods.

    ```console
    # systemctl restart stratum
    ```

3. Delete the CoreDNS pods. CoreDNS reads its upstream only when it starts.

    ```console
    $ kubectl -n kube-system delete pod -l k8s-app=kube-dns
    ```

Do not skip step 2. A copy that Stratum wrote to
`/var/lib/stratum/dns/resolv.conf` takes precedence over the node's current
resolvers, and it stays until Stratum starts again. For example, if a node
behind systemd-resolved's stub moves to new upstream resolvers and Stratum has
not restarted, new CoreDNS pods still forward through the old ones.

## local-path is the default StorageClass

The operator applies the `local-path` provisioner at bring-up and marks its
StorageClass as the default. It provisions a `PersistentVolume` from a
directory under `/opt/local-path-provisioner` on the node that runs the pod.

!!! warning "A local-path volume is lost with its node"
    A volume that `local-path` provisions lives on one node. The pod that uses
    it is pinned to that node. If the node is lost, so is the data.

    For durable or shared storage, install a Container Storage Interface (CSI)
    driver and make its StorageClass the default.

Stratum ships no other storage backend.

`spec.storage.default` in `/etc/stratum/config.yaml` chooses whether the
cluster has this provisioner:

| Value | The cluster gets |
|---|---|
| `local-path`, or unset | the `local-path` provisioner, with its StorageClass marked as the default |
| `none` | no provisioner and no StorageClass |

```yaml
spec:
  storage:
    default: none
```

Any other value stops `stratum up` with an error that names both values. A
node upgrade loads the file with the new build before it restarts the node, so
a file with another value is refused there too.

Each control plane renders the bundled manifests from its own file, and the one
that leads the operator applies them, so set the same value on every control
plane. A worker's config file cannot set it.

!!! warning "Changing to `none` on a running cluster removes the provisioner"
    When a control plane restarts with `default: none`, the operator deletes
    the `local-path` provisioner and its StorageClass. Claims on the
    `local-path` class are no longer provisioned or cleaned up. Move workloads
    off `local-path` volumes before you change the value.

## Static volumes on a shared filesystem

A site with a shared parallel or network filesystem mounted at the same path
on every node, such as WEKA, Lustre, GPFS or NFS, can give pods directories of
it without a CSI driver. A cluster administrator creates a `PersistentVolume`
for each directory by hand, and a workload claims it by name. Nothing is
provisioned dynamically. The examples use a WEKA filesystem mounted at
`/mnt/weka` and a namespace called `team-a`.

Mounting the filesystem on the nodes is outside Stratum. Mount it on every
node that can run a pod that uses it, before those pods start.

### Turn the default StorageClass off

Set `spec.storage.default: none` on every control plane, as described under
[local-path is the default StorageClass](#local-path-is-the-default-storageclass).

A static volume does not need this, but without it a mistake is silent. While
`local-path` is the default StorageClass, Kubernetes gives a claim that names
no class the `local-path` class, and the claim binds to a new directory on one
node's own disk instead of the shared filesystem. With no default StorageClass,
such a claim stays `Pending` until a volume matches it.

### Create the volume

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
```

- **`hostPath.path`** is a directory inside the filesystem, not the mount
  point. With `type: Directory`, the kubelet refuses to start the pod when the
  directory does not exist. On a node where the filesystem is not mounted, the
  pod then waits instead of writing to an empty mount point on the node's own
  disk. Create the directory on the filesystem first.
- **`persistentVolumeReclaimPolicy: Retain`** keeps the data when the claim is
  deleted. The volume then becomes `Released` and does not bind again. To
  offer the directory again, delete the `PersistentVolume` and create it again.
- **`claimRef`** reserves the volume for one claim, by namespace and name. No
  other claim can bind it, in any namespace.
- **`storageClassName: ""`** keeps the volume out of every StorageClass.
- **`capacity`** is required, and a claim binds only a volume at least as
  large as its request, but nothing enforces it. Set quotas on the filesystem.
- **`accessModes`** are matched against the claim's and are not enforced
  either. Any number of pods on any node can mount the directory.

The volume has no node affinity, so a pod that uses it can run on any node. If
only some nodes mount the filesystem, add a `nodeAffinity` to the volume that
selects them by label:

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
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - key: example.com/weka
              operator: In
              values: ["true"]
```

!!! warning "Whoever can create a PersistentVolume can reach any path on a node"
    A `hostPath` volume in a pod spec is refused by the `baseline` and
    `restricted` Pod Security levels. A claim is not, whatever backs it. Keep
    permission to create and change `PersistentVolume` objects with cluster
    administrators, and give namespace users only claims.

    The node resolves symbolic links in the volume's path when it mounts it.
    A pod that can write to the directory holding another volume's directory
    can replace that directory with a link to anywhere on the node. Do not
    create one volume over a directory that contains another volume's
    directory, such as one over `/mnt/weka` beside one over
    `/mnt/weka/team-a`.

### Claim it

```yaml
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

`storageClassName: ""` asks for a volume with no class. It is not the same as
leaving the field out: a claim without the field takes the default
StorageClass when the cluster has one. `volumeName` binds the claim to that
volume and no other.

### Mount it in a pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: trainer
  namespace: team-a
spec:
  automountServiceAccountToken: false
  containers:
    - name: trainer
      image: registry.example.com/team-a/trainer:1.0
      volumeMounts:
        - name: shared
          mountPath: /data
          mountPropagation: HostToContainer
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: shared
```

`automountServiceAccountToken: false` leaves the ServiceAccount token out of
the pod. A pod that does not call the Kubernetes API does not need it, and the
[MCP server](../cluster-admin/mcp.md) refuses to apply a pod that mounts one.

`mountPropagation: HostToContainer` makes a filesystem that the node mounts
beneath the volume's directory after the container starts appear in the
container. It matters when the volume's path is above a mount point, for
example the volume over `/mnt/weka/team-a` on a node that mounts a second
filesystem at `/mnt/weka/team-a/scratch` later. The default, `None`, shows the
container only what was mounted when it started.

Propagation does not follow a remount of the filesystem that holds the
volume's directory. A container that started on `/mnt/weka/team-a` keeps the
filesystem as it was mounted then. If a node unmounts and remounts the
filesystem, delete the pods that use it on that node so that they start again
on the new mount.

The kubelet does not change the owner or the SELinux label of the files in a
`hostPath` volume: `fsGroup` does not apply to it, and a pod's
`seLinuxOptions` do not relabel it. The container's user needs permission on
the directory through the filesystem's own ownership and mode bits.

### SELinux

On a node that Stratum labels, an ordinary pod runs as `container_t` and
cannot read a directory with a host type. See
[Containers](../installation/configuration.md#containers). Give the shared
directory the `container_file_t` type at level `s0`, with no categories, so
that every pod can use it.

For a filesystem that stores SELinux labels, set the type in the policy and
relabel once, from one node:

```console
# semanage fcontext -a -t container_file_t '/mnt/weka(/.*)?'

# restorecon -RF /mnt/weka
```

`-F` resets the whole label, so a file that a container labeled before loses
its categories too. Add the `semanage` rule on every node, so that a later
`restorecon` there keeps the type.

For a filesystem that does not store labels, set one label for the whole mount
with the `context` mount option on every node:

```text
context="system_u:object_r:container_file_t:s0"
```

Check which of the two your filesystem and its client support. A pod that is
refused shows `Permission denied` on the mount, and the node's audit log shows
the denial:

```console
# ausearch -m AVC -ts recent
```

### Check it

```console
$ kubectl -n team-a get pvc shared
```

`STATUS` is `Bound` and `VOLUME` is `weka-team-a`. A claim that stays
`Pending` names the reason in its events:

```console
$ kubectl -n team-a describe pvc shared
```

With `default: none`, a claim that names no class and matches no volume reports
`no persistent volumes available for this claim and no storage class is set`.

### With the MCP server

The [MCP server](../cluster-admin/mcp.md) refuses to apply a pod that mounts a
claim on a `hostPath` or `local` volume. To let it apply pods that use these
volumes, start it with the directory they are under:

```console
# /usr/local/bin/stratum mcp --allow-write --allow-pv-path /mnt/weka
```

It still refuses to create or change a `PersistentVolume` or a claim. See
[What it will never do](../cluster-admin/mcp.md#what-it-will-never-do).

## etcd is the only datastore

The cluster stores its state in etcd, with TLS on every connection. Stratum
ships no other datastore. etcd has its own certificate authority, separate
from the Kubernetes root. See
[etcd's trust domain](../cluster-admin/hardening.md#etcds-trust-domain).

## Network configuration

```yaml
spec:
  network:
    podCIDR: 10.245.0.0/16      # the default
    serviceCIDR: 10.96.0.0/12   # the default
    clusterDomain: cluster.local  # the default
```

Set these before the first controller starts. On its first boot, the
controller records them in `/var/lib/stratum/pki/netconfig`: the pod CIDR, the
service CIDR and, only when it is not `cluster.local`, the cluster domain.
Joining control planes receive that file with the cluster certificates, so
every node agrees on the values. A joining node does not need `podCIDR`,
`serviceCIDR` or `clusterDomain` in its own config. It still reads
`spec.network.nodeIP`. If a joining control plane's config sets `podCIDR`,
`serviceCIDR` or `clusterDomain` to a value other than the cluster's, the join
is refused.

Once a node has the cluster's recorded CIDRs, they win on every start. If you
leave `spec.network` out, or leave one CIDR unset, Stratum does not reset it to
the default. If you set `podCIDR` or `serviceCIDR` to a different value, the
node keeps its recorded range and logs a warning on startup:

```text
stratum: WARNING: spec.network (pod "...", service "...") differs from this cluster's recorded CIDRs (pod ..., service ...); ignoring it -- changing them needs a cluster rebuild; if this node's recorded CIDRs are the wrong ones, restore /var/lib/stratum/pki/netconfig from another control plane
```

To change the CIDRs of a running cluster, rebuild it.

Before you upgrade an HA cluster with custom CIDRs from an older build, check
that every control plane recorded the same ranges. See
[HA clusters with custom CIDRs](../appendices/upgrade-reference.md#ha-clusters-with-custom-cidrs).

Host firewall rules that name the pod range must use the range set here. See
[Ports between nodes](../installation/index.md#ports-between-nodes).

For a dual-stack cluster, give both families in `podCIDR` and `serviceCIDR`,
as `"<v4>,<v6>"`.

### Cluster domain

`clusterDomain` is the DNS suffix of in-cluster names, as in
`kubernetes.default.svc.<clusterDomain>`. It sets the kubelet's
`clusterDomain`, the CoreDNS zone, the apiserver's service-account issuer and
audience, and a DNS name on the apiserver certificate. It must be a lowercase
DNS subdomain, such as `corp.internal`. Any other value stops `stratum up` with
an error.

A control plane that joins with `--join` takes the domain from the cluster. A
worker gets it from the `--cluster-domain` flag. A worker's config file may set
only `spec.network.nodeIP`, `spec.selinux` and `spec.node`, so a worker join refuses a file
that sets `clusterDomain`. On a cluster with a non-default domain,
`stratum token create` adds the flag to the worker join command it prints:

```console
# /usr/local/bin/stratum up --worker --server https://<endpoint>:6443 \
  --token <token> --discovery-token-ca-cert-hash sha256:<pin> \
  --cluster-domain 'corp.internal'
```

Run the printed command as it is. A worker that joins without
`--cluster-domain` uses `cluster.local`, and its pods get DNS search domains
that the cluster's CoreDNS does not serve.

!!! warning "You cannot change the cluster domain after init"
    Choose the domain before the first controller starts. The apiserver
    certificates, the service-account tokens already issued and every worker
    keep the original domain. To move to a different domain, build a new
    cluster.

A control plane added with `--join` inherits the cluster's domain, so leave
`spec.network.clusterDomain` unset in its config file. On a restart, Stratum
ignores a changed CIDR with a warning, but refuses a changed domain. If the
config sets a different domain from the one the cluster was initialized with,
`stratum up` refuses to start the control plane. A `--join` refuses either
change. A fresh join refuses it before it issues the node's certificates or
adds an etcd member. A re-run that resumes an interrupted join refuses it too,
although by then the earlier run has issued the node's certificates and may
have added its etcd member. Fix the config file and run the command again.

### Cilium settings

By default, Cilium runs a VXLAN tunnel, attaches to every interface it
detects, chooses its own MTU, and has no BGP control plane.
`spec.network.cilium` changes that. Every field is optional. A config without
the block runs the defaults.

| Field | Default | Sets in `cilium-config` |
|---|---|---|
| `mtu` | detected from the devices | `mtu`. 1280 to 65535. In tunnel mode, Cilium subtracts the tunnel overhead from it for pods. |
| `devices` | detected | `devices`: the interfaces Cilium's datapath and NodePorts attach to. A trailing `+` matches a prefix, as in `fe-nic+`. |
| `bgpControlPlane` | `false` | `enable-bgp-control-plane`. You create the peers, advertisements and address pools as your own `CiliumBGPClusterConfig`, `CiliumBGPPeerConfig`, `CiliumBGPAdvertisement` and `CiliumLoadBalancerIPPool` resources. Put peer authentication Secrets (`authSecretRef`) in `kube-system`, which the Cilium agent can read. |
| `routingMode` | `tunnel` | `routing-mode`. `native` routes pod traffic over the underlay without encapsulation. |
| `ipv4NativeRoutingCIDR` | none | `ipv4-native-routing-cidr`. Required with `routingMode: native`: the range pods reach without masquerading, usually the pod CIDR or the fabric's. |
| `ipv6NativeRoutingCIDR` | none | `ipv6-native-routing-cidr`. Required with `routingMode: native` on a dual-stack cluster, and refused on a single-stack one. |
| `autoDirectNodeRoutes` | `false` | `auto-direct-node-routes`. Native routing only. Installs a route to each node's pod CIDR, which works only when the nodes share an L2 segment. On an L3 fabric, leave it off and advertise the pod CIDRs over BGP. |

For example, an L3 fabric with BGP to the host and jumbo frames:

```yaml
spec:
  network:
    cilium:
      mtu: 9216
      devices: [fe-nic+, fblo]
      bgpControlPlane: true
      routingMode: native
      ipv4NativeRoutingCIDR: 10.245.0.0/16
```

`stratum up` writes the settings into the Cilium manifest, and the operator
applies them. The Cilium agents and the Cilium operator read the settings only
when they start, so a change to the block restarts them. The settings persist
across the operator's periodic re-apply, `stratum up` restarts and upgrades.

!!! warning "Every control plane must carry the same block"
    The Cilium settings are cluster-wide, but each control plane renders them
    from its own config file, and the one that leads the operator applies
    them. A control plane joining with `--join` is refused if its
    `spec.network.cilium` differs from the cluster's. To change the settings
    later, edit the block on every control plane, then restart `stratum up` on
    each. A worker's config file cannot set the block.

!!! warning "An explicit `devices` list must include the node IP's interface"
    NodePorts answer on every address of the interfaces Cilium attaches to.
    That includes the control-plane virtual IP (VIP) on the node that holds
    it. With auto-detection, NodePorts answer on the node IP, even a node IP
    on a loopback interface. With an explicit list, NodePorts work only on the
    listed interfaces. Leave a management network out of the list to keep
    NodePorts off it, but list the interface that carries the node IP, or
    Services break on that address.

!!! warning "Changing the routing mode interrupts pod traffic"
    Switching between `tunnel` and `native` on a running cluster restarts
    every agent onto a different datapath. Pods lose connectivity across nodes
    until every agent has restarted. Choose the routing mode before the first
    controller starts.

### Pin the devices on nodes with storage and InfiniBand networks

GPU and storage nodes often have more interfaces than the one that carries
Kubernetes traffic: a storage network, such as WEKA, and InfiniBand
interfaces. Cilium's auto-detection can select those interfaces too. NodePorts
then answer on their addresses, and Cilium's datapath handles their traffic.

To keep Cilium on the Kubernetes interfaces, list them in `devices`. For
example, the control planes use `ens1f0np0` and `ens2f0np0`, and the GPU
workers use `eno1`:

```yaml
spec:
  network:
    cilium:
      devices: [ens1f0np0, ens2f0np0, eno1]
```

Follow these rules:

- List the interface that carries the node IP on every node. See the
  warning "An explicit `devices` list must include the node IP's interface".
- Do not list the storage or InfiniBand interfaces.
- Give exact names. A trailing `+` matches every interface with that prefix,
  including interfaces that you did not intend, such as an unused second port
  on the same NIC.
- The list is cluster-wide. If node types name their Kubernetes interfaces
  differently, list the names of every type. Each node uses the listed names
  that it has and skips the others.
- Make sure that no name is a Kubernetes interface on one node type and a
  storage or InfiniBand interface on another. One cluster-wide list cannot
  tell them apart.

To see the devices that Cilium uses on a node, read the agent status on that
node:

```console
$ kubectl -n kube-system get pods -l k8s-app=cilium --field-selector spec.nodeName=<node> -o name
$ kubectl -n kube-system exec <cilium-pod> -c cilium-agent -- cilium-dbg status | grep KubeProxyReplacement
```

The interfaces in brackets are the devices.

## Network policy

Cilium enforces network policy. With the operator on, a cluster carries a
minimal policy for each of its own services that it runs, and `spec.networkPolicy.defaultDeny` denies traffic
between the namespaces you list. The operator applies all of these as
`CiliumNetworkPolicy` and `CiliumClusterwideNetworkPolicy` objects.

### Policies for the cluster's own services

The operator applies these with no configuration, one for each service the
cluster runs: the `local-path` policy only while `spec.storage.default` is
`local-path`, and the dashboard's only while the dashboard is on. With
`spec.operator: false` there are none.

| Policy | Namespace | Allows in | Allows out |
|---|---|---|---|
| `stratum-coredns` | `kube-system` | DNS on port 53, UDP and TCP, from the cluster; probes from the pod's node | the API server on port 6443; upstream resolvers on port 53 |
| `stratum-local-path-provisioner` | `local-path-storage` | probes from the pod's node | the API server on port 6443 |
| `stratum-dashboard` | `stratum-dashboard` | probes from the pod's node; port 8443 from anywhere, which its NodePort needs | the API server on port 6443 |

These policies only add allows. They set `enableDefaultDeny` to `false` in
both directions, so on their own they deny nothing and change no traffic. They
keep the services working if a default deny ever covers their namespace.

### Deny traffic between namespaces

List the namespaces to isolate under `spec.networkPolicy.defaultDeny`:

```yaml
spec:
  networkPolicy:
    defaultDeny:
      namespaces:
      - tenant-a
      - tenant-b
```

The list takes 1 to 64 namespace names, each once. `kube-system`,
`kube-public` and `kube-node-lease` are refused: the control plane, CoreDNS
and Cilium run there. The operator applies the policies, so the block is
refused with `spec.operator: false`. A namespace you do not list is not
affected. A Kubernetes conformance run uses namespaces it generates, which are
never in the list, so it runs as it does without the block.

The operator then applies these `CiliumClusterwideNetworkPolicy` objects:

- `stratum-default-deny`, which selects every pod in the listed namespaces.
- For each listed namespace, `stratum-allow-same-namespace-<namespace>`,
  which lets its pods exchange traffic with each other.

Both are cluster-wide, so neither waits for a namespace to exist. The operator
applies a namespace's allow before the deny takes the namespace in.

A pod in a listed namespace can still:

- exchange any traffic with pods in its own namespace
- receive traffic from its own node, which the kubelet's probes need
- receive traffic from the cluster's other nodes, which the API server needs
  to call an admission webhook or an aggregated API in the namespace
- reach CoreDNS on port 53
- reach the API server on port 6443, through the `kubernetes` Service or a
  control plane's own address

Everything else to and from the pod is denied. That includes a Service in
another namespace, listed or not, and addresses outside the cluster. It also
includes every other port on a control-plane node, such as the kubelet's and
etcd's: the API server's address is the node's own, and only port 6443 is
allowed there. It includes the API server's virtual IP too, on a cluster that
has one: a pod reaches the API server through the `kubernetes` Service.

Traffic from a node is allowed on any port, whichever process on the node
sends it. Cilium cannot tell the API server from another process on the same
node's network, and a webhook's port is whatever its Service names.

!!! warning "Every control plane must carry the same block"
    The setting is cluster-wide, but each control plane reads it from its own
    config file. The control plane whose `stratum up` started last sets what
    the cluster applies. Set the block on every control plane, then restart
    `stratum up` on each. A worker's config file cannot set the block.

### Allow traffic between two listed namespaces

Both ends are denied, so a flow between two listed namespaces needs two
policies: one that allows it into the target namespace, and one that allows it
out of the source namespace. For example, to let the `client` pods in
`tenant-b` reach the `server` pods in `tenant-a` on port 8080:

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-client-from-tenant-b
  namespace: tenant-a
spec:
  endpointSelector:
    matchLabels:
      app: server
  ingress:
  - fromEndpoints:
    - matchLabels:
        k8s:io.kubernetes.pod.namespace: tenant-b
        app: client
    toPorts:
    - ports:
      - port: "8080"
        protocol: TCP
---
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-server-in-tenant-a
  namespace: tenant-b
spec:
  endpointSelector:
    matchLabels:
      app: client
  egress:
  - toEndpoints:
    - matchLabels:
        k8s:io.kubernetes.pod.namespace: tenant-a
        app: server
    toPorts:
    - ports:
      - port: "8080"
        protocol: TCP
```

With only one of the two, the flow stays denied. A pod in a listed namespace
that calls a service in a namespace you did not list needs only the egress
policy, because nothing denies traffic into the unlisted namespace.

A `CiliumNetworkPolicy` of your own that has ingress rules denies all other
ingress to the pods it selects, and one with egress rules denies all other
egress from them. It does that on its own, whether or not
`stratum-default-deny` covers the pods, so it restricts them in a namespace
you did not list too.

### Allow traffic out of the cluster

Under the default deny, a pod in a listed namespace reaches nothing outside the
cluster. To allow a destination, add an egress policy in the pod's namespace
that names it by address, with `toCIDR`, or by DNS name, with `toFQDNs`. For
example, to let the `client` pods in `tenant-a` reach `192.0.2.10` on port
443:

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-client-to-192-0-2-10
  namespace: tenant-a
spec:
  endpointSelector:
    matchLabels:
      app: client
  egress:
  - toCIDR:
    - 192.0.2.10/32
    toPorts:
    - ports:
      - port: "443"
        protocol: TCP
```

A rule by DNS name needs a DNS rule beside it. The DNS rule sends the pod's
lookups through Cilium's DNS proxy, which learns the addresses the name
resolves to and admits only those. To let the same pods reach `api.example.com`
on port 443:

```yaml
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-client-to-api-example-com
  namespace: tenant-a
spec:
  endpointSelector:
    matchLabels:
      app: client
  egress:
  - toEndpoints:
    - matchLabels:
        k8s:io.kubernetes.pod.namespace: kube-system
        k8s:k8s-app: kube-dns
    toPorts:
    - ports:
      - port: "53"
        protocol: UDP
      - port: "53"
        protocol: TCP
      rules:
        dns:
        - matchPattern: "*"
  - toFQDNs:
    - matchName: api.example.com
    toPorts:
    - ports:
      - port: "443"
        protocol: TCP
```

Each policy opens only what it names, for the pods it selects. A rule by
address opens that address. A rule by DNS name opens the addresses the name
resolves to, because Cilium checks addresses, not names. So once a pod has
looked the name up, it can reach those addresses by the address itself, or by
another name that resolves to them, such as another site behind the same CDN.

A rule by address does not match the cluster's own nodes. To allow a node, use
`toEntities` with `host` or `remote-node`. See Cilium's
[DNS-based policy](https://docs.cilium.io/en/stable/security/policy/layer3/#dns-based)
documentation for the patterns `toFQDNs` accepts.

### When the policies appear

The policies need Cilium's custom resource definitions, which the Cilium
operator installs once it runs. On a new cluster, the policies appear shortly
after Cilium is up.

The operator renders the policies about every 20 seconds. You can list a
namespace before it exists. Its pods are covered by `stratum-default-deny`,
and can reach each other, from the moment you create them.

### Host-network pods are not covered

Cilium applies these policies to pods with their own network namespace. A pod
on the host network is outside them, because Stratum leaves Cilium's host
firewall off. That covers Cilium itself, kube-vip and the control plane's
static pods, and in Stratum PRO, Multus, node-exporter and the other
host-network pods it adds. Listing such a pod's namespace does not restrict
it.

### Inspect the policies

```console
$ kubectl get ccnp
$ kubectl get cnp -A
```

The first command lists `stratum-default-deny` and the
`stratum-allow-same-namespace-<namespace>` policies. The second lists the
policies for the cluster's own services, and any of your own.

The ConfigMap `stratum-network-policy` in `kube-system` holds the namespaces
the cluster currently applies the default deny to:

```console
$ kubectl -n kube-system get configmap stratum-network-policy -o yaml
```

### Export the policies

To hand the policies to a reviewer, or to keep them as a record, write every
policy on the cluster to one file:

```console
$ kubectl get ciliumclusterwidenetworkpolicies,ciliumnetworkpolicies,networkpolicies -A -o yaml > network-policies.yaml
```

The file holds `stratum-default-deny`, each
`stratum-allow-same-namespace-<namespace>`, the policies for the cluster's own
services, and every policy that you or a chart created. Cilium enforces all
three kinds the command lists: `CiliumClusterwideNetworkPolicy`,
`CiliumNetworkPolicy` and the Kubernetes `NetworkPolicy`.

### See dropped traffic

Stratum ships Cilium with Hubble off. Each Cilium agent still reports the
packets it drops on its node. To watch them, find the agent on the node of the
pod whose traffic is denied, then run `cilium-dbg monitor` in it:

```console
$ kubectl -n kube-system get pods -l k8s-app=cilium --field-selector spec.nodeName=<node> -o name
$ kubectl -n kube-system exec <cilium-pod> -c cilium-agent -- cilium-dbg monitor --type drop
```

A packet that a policy denies shows as `Policy denied`. Press Ctrl+C to stop.

A drop of the kubelet's probe that reads `identity world`, from the node's own
`cilium_host` address, means the node's kernel cannot load the modules Cilium's
iptables rules use. See
[Required packages](../installation/index.md#required-packages).

### Turn the default deny off

Remove `spec.networkPolicy` from the config file on every control plane, then
restart `stratum up` on each. The operator deletes `stratum-default-deny`
first, and each `stratum-allow-same-namespace-<namespace>` policy on its next
pass, about 20 seconds later, so traffic inside a namespace is never cut off
while the deny still covers it. The same goes for one namespace removed from
the list. The policies for the cluster's own services stay.

Policies you created yourself stay too, and they still restrict the pods they
select to what they allow. With the namespace's
`stratum-allow-same-namespace-<namespace>` policy gone, that no longer
includes the rest of the pod's own namespace. To open everything back up,
delete your own policies as well.

Only the operator deletes the policies, so keep it on until they are gone. A
restart that removes the block and sets `spec.operator: false` together is
refused, because the default deny would stay in force with nothing to remove
it. To turn both off:

1. Remove `spec.networkPolicy` on every control plane and restart
   `stratum up` on each, with the operator still on.
2. Wait until this reports `NotFound`:

    ```console
    # /usr/local/bin/stratum kubectl get ccnp stratum-default-deny
    ```

3. Set `spec.operator: false` and restart `stratum up`.

To take one namespace out, remove it from the list on every control plane and
restart `stratum up` on each.

Remove the block before you roll a control plane back to a release without
it. See [Roll back a node](../cluster-admin/upgrades.md#roll-back-a-node).
