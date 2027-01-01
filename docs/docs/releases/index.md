# Releases & Support

## Version string

```
v1.36.4-stratum.3
 │       │
 │       └── the Stratum build number for this Kubernetes patch
 └────────── the Kubernetes version this release is built from
```

The Kubernetes version leads because it is the question asked most often and it
determines the support window. The suffix increments when Stratum ships a change
against an unchanged Kubernetes build.

```console
$ stratum version
```

## What a release contains

Every release is the same single artifact, for amd64 and arm64, both built
natively. Each carries its own component binaries and images, so a release is
self-describing: the artifact *is* the version.

Published alongside it: an SBOM, signatures, and provenance for the build.

## Support model

Stratum follows upstream Kubernetes rather than setting its own cadence. Upstream
publishes a minor roughly every four months and maintains each for about fourteen,
so roughly three minors are supported at any time.

A Stratum release for a given Kubernetes minor lands **behind** the upstream date,
deliberately: each build is validated — conformance, HA failover, upgrade and
restore — before it is published. Shipping late with evidence is preferred to
shipping on the upstream date without it.

Within a supported minor, patch releases pick up upstream Kubernetes and etcd
patches including CVE fixes, and correct defects in Stratum's own code.

!!! warning "Pre-release"
    Stratum has not cut its first tagged release. The version scheme and support
    model described here apply **from the first tagged release onward**. Until
    then, treat every build as a development snapshot with no support window and
    no upgrade guarantee.

## Upgrading between releases

See [Upgrades & Rollback](../cluster-admin/upgrades.md). The short version:
one minor at a time, no downgrades, no cross-major changes. A cluster upgrade
refuses all three. A one-node upgrade refuses only a downgrade, and
[only when a binary with that check runs it](../appendices/upgrade-reference.md#single-node-refusals).

### Changes awaiting release

A worker can no longer get a serving certificate for the API server's VIP, a
control plane's address or another node's. The operator approved a kubelet
serving certificate for any address the node listed in its own status, which
the node writes itself. It now records each node's addresses when it first sees
the node, and denies a request for anything but the node's name and those
addresses. Two cases need you:

- A worker you move with `--node-ip` gets no new serving certificate until you
  [clear its record](../installation/configuration.md#the-saved-address).
- A new node on an address that a Node still registered has recorded gets none
  until you delete that Node.

Every control plane runs its own operator, and one on an earlier release still
approves by the old rule, so this holds once all of them are upgraded. The
upgrade does not revoke certificates already issued, and it records what each
node reports at that moment. See
[Disable the operator](../cluster-admin/hardening.md#disable-the-operator-and-remove-its-admission-webhook)
for how to check the records. A pending kubelet serving request also no longer
stops `certs rotate-ca` at `finalize`.

`stratum upgrade` on one node refuses a Kubernetes version older than the
node's, patch versions included, and exits 1 before it upgrades anything.
Before, only `--cluster` refused. With `--from`, the installed `stratum` checks
the version the upgrade binary installs before it hands off, so it also refuses
an older binary that lacks the check. Such a binary can still downgrade a node
when you run it directly, or when the installed `stratum` lacks the check too.
`stratum rollback` is unchanged. See
[Single-node refusals](../appendices/upgrade-reference.md#single-node-refusals).

A worker that is reinstalled and joins again while its old Node is still
registered is now held. Its certificate request already waited for you to
approve it; when you do, the operator adds
`stratum.ciq.com/unverified=true:NoSchedule` to the node, so it takes no new
workloads until you run `stratum node release`. Before, such a node registered
without its join's taints and only warned. A worker joining under a new name is
not held. During an upgrade, a rejoined node is held once the operator
that leads is an upgraded one. See
[A reinstalled worker is held when it rejoins](../installation/configuration.md#a-reinstalled-worker-is-held-when-it-rejoins).

A build of Stratum can give a worker join default taints, which a join that
names no taint registers with; `stratum up --worker --no-default-taints` joins
without them. Stratum itself sets none, so nothing changes for its own builds.
See
[Node labels, taints and runtime handlers](../installation/configuration.md#node-labels-taints-and-runtime-handlers).

On a control plane where firewalld runs, `stratum up` now prints a
`WARN: firewalld:` line that names each interface, other than the one that
holds the node IP, whose zone admits the API server port `6443/tcp` from any
address. The line is a prompt to look, and the node starts either way. The
installation docs gain firewalld zones that admit the API server and the
other listeners on a node from the node subnet, the pod range and a
management network only. See
[When `stratum up` warns about the API server port](../installation/index.md#when-stratum-up-warns-about-the-api-server-port)
and
[Limit who can reach the API server](../installation/index.md#limit-who-can-reach-the-api-server).

Every cluster has two user roles, ClusterRoles to bind to people:
`stratum:operator-l2`, which reads most objects and can cordon, taint, drain,
hold and release nodes, and `stratum:viewer`, which only reads. Neither can
read Secrets, change RBAC, impersonate or exec into a pod, and the
ValidatingAdmissionPolicy `stratum-node-maintenance` holds the node edits of
`stratum:operator-l2` to the cordon, the hold annotations, and taints other
than `NoExecute` and `node.kubernetes.io/out-of-service`.
Bind the roles to a certificate's user name or group, and bind administrators
to `cluster-admin`. See
[User roles](../cluster-admin/hardening.md#user-roles). The operator applies
them from the bundled stack `node-mark`.

An access proxy can reach a cluster through the new ClusterRole
`stratum:access-proxy`. Its agent acts by impersonation for the people you
list, in the group `stratum:operators-l2` or `stratum:viewers`, and only for
the requests `stratum:operator-l2` can make. The agent cannot act in
`system:masters` or any other group, or for a ServiceAccount or a node. A
listed person's own bindings apply too, so list only names that have no
binding of their own. Under the CIS profile, the audit log names both the
agent and the person. See
[Access through a proxy](../cluster-admin/hardening.md#access-through-a-proxy).

Only an administrator can now put `stratum.ciq.com/control-plane` on a Node,
or change or remove it. The new ValidatingAdmissionPolicy
`stratum-node-control-plane-label`, which every control plane puts in place,
refuses every credential that lacks the permission `label-control-plane` on
`nodes.stratum.ciq.com`, a node's own and that of a pod that may patch Nodes
included. So a worker cannot use those credentials to pass itself off as a
control plane to the workloads, upgrades and certificate rotations that select
control planes by that label. A pod that can get an administrator's
credential can still change the label. cilium-operator can, through the
dashboard's admin token or a privileged DaemonSet in `kube-system`, and it can
run on a worker. See
[Broad rights](../appendices/rbac-matrix.md#broad-rights). To let a role of
your own change the label, grant it that permission.
The policy does not remove a label a node already set on itself. See
[Control-plane labels](../cluster-admin/hardening.md#control-plane-labels) to
check for one.

`stratum node hold`, `stratum node release`, `stratum token create` and
`stratum token list` act as the person who runs them, through `--kubeconfig`,
else `KUBECONFIG`, else `~/.kube/config`, else the control plane's
`admin.conf`. The API server checks the request against that person's role,
and an API audit log, as the CIS profile writes, names them. Earlier releases
acted through `super-admin.conf`, which RBAC does not check. Minting or listing
tokens needs `cluster-admin`, and `stratum token create` refuses a kubeconfig
for another cluster. `stratum token create` still runs as root on a control
plane, so under `sudo`, name your own kubeconfig with `--kubeconfig`. Pass
`--kubeconfig /var/lib/stratum/kubeconfig/super-admin.conf` only when RBAC
itself is broken. See
[Releasing and holding a node](../installation/configuration.md#releasing-and-holding-a-node)
and [Topologies](../installation/index.md#topologies).

A build of Stratum can add a release guard, a check a node must pass before
`stratum node release` releases it. Stratum itself adds none, so its own
`release` is unchanged. Where a guard refuses a node or cannot check it,
`release` changes nothing, and `--force` releases the node anyway and records
who overrode the guard and what it said in the
`stratum.ciq.com/release-forced` and `stratum.ciq.com/release-forced-reason`
annotations. See
[Releasing and holding a node](../installation/configuration.md#releasing-and-holding-a-node).

A control plane can announce the VIP over BGP with its own peering:
`spec.vip.bgp` takes `localASN`, `peers` (address, `asn`, and optionally `port`
and `multihop`), and optionally `routerID`, `sourceAddress`, `holdTime` and
`keepaliveTime`. Only kube-vip's lease holder binds the VIP, on `lo`, and
announces it as a /32. A control plane joining a cluster that announces its VIP
differently from its own `spec.vip` is refused before any certificate is issued
or etcd is touched.
`bgp: true` alone, which never announced the VIP because kube-vip had no peers,
is now refused at load, and `stratum upgrade` refuses to upgrade a control plane
whose config still has it: remove `bgp: true` (both releases load the config
without it), upgrade, then add the block. Without `spec.vip.bgp` nothing
changes. An earlier release refuses a cluster config that carries the new
block, so `stratum rollback` refuses to roll a control plane back onto one
while its config has the block: remove `spec.vip.bgp` first. See
[Announce the VIP over BGP](../cluster-admin/high-availability.md#announce-the-vip-over-bgp).

An upgrade records the release it replaces in its backup set, and
`stratum rollback` refuses a control plane whose config sets a key that release
does not read, naming the key and both releases, instead of restoring a
`stratum` that refuses the config on every start. A rollback onto a release
that reads the key is not refused. A backup set that restores a release from
before this one has no record, and is refused for any such key.

A rollback, by `stratum rollback` or after a failed upgrade, no longer starts
the previous etcd, API server or scheduler while the newer one still runs, which
could kill etcd. It stops kubelet and the control-plane pods it replaces, and
waits for them to exit, before it restores their manifests. With two control
planes, or three with one down, the API can be unavailable for up to about three
minutes during each rollback. The `stratum` binary now goes back last, and stays
on the new version if the rollback fails before that: do not restart it or
reboot before you run `stratum rollback` again. `stratum rollback` also refuses
a control plane when it cannot tell which config the node restarts with, or when
that config does not load. See
[Roll back a node](../cluster-admin/upgrades.md#roll-back-a-node).

With the operator on, a cluster now carries a minimal `CiliumNetworkPolicy`
for each of its own services that it runs: CoreDNS, the `local-path`
provisioner and the dashboard. They only
add allows, so on their own they change no traffic. A new key,
`spec.networkPolicy.defaultDeny.namespaces`, denies traffic to and from the
pods in the namespaces it lists, apart from traffic within the namespace, DNS,
the API server on port 6443, and traffic from the cluster's nodes, which
carries the API server's calls and the kubelet's probes. Set it on every control plane and restart `stratum up` on each.
Without the key nothing is denied. An earlier release refuses a cluster config
that carries the new key, so `stratum rollback` refuses to roll a control plane
back onto one while its config has the key: remove `spec.networkPolicy` first. A control plane rolled back to an earlier
release deletes the policies once it leads the operator, so the default deny
fails open after a rollback. The stack name `network-policy` is now taken:
Stratum refuses to start while a directory of that name under the operator's
manifests directory holds a manifest, so move your own stack to another name
before you upgrade.
See [Network policy](../networking-storage/index.md#network-policy).

A control plane can take an encrypted *node-state bundle* beside each etcd
snapshot: its PKI, `node.yaml`, `/etc/stratum` and its manifests, which a
snapshot does not hold and a replacement control plane cannot start without.
Name a recipient under `spec.snapshots.nodeState.recipients` and the bundle is
taken, uploaded and pruned with every snapshot. `stratum snapshot keygen` makes
the key pair, and `stratum snapshot restore-node-state` puts a bundle back on a
replacement machine, pinned with `--ca-sha256` to the cluster CA fingerprint
each save prints. Without a recipient nothing changes. An earlier release
refuses a cluster config that carries the new key. See
[Back up node state with every snapshot](../cluster-admin/snapshot-restore.md#back-up-node-state-with-every-snapshot).

`stratum uninstall` refuses to run where it can't see the host's processes,
such as a container started without `--pid=host`, because there it can't tell
whether another kubelet or container runtime shares what it would remove.
`--assume-no-foreign-runtimes` overrides that once you have checked the host.
It also keeps `/etc/cni/net.d` when another kubelet or runtime is running. See
[Uninstall](../installation/index.md#uninstall).

`stratum uninstall` no longer fails on hosts whose bpftool can't list the root
cgroup's programs, such as bpftool 7.4 and earlier on a kernel with tcx. It
checks the kernel's loaded programs instead, and still reports a Cilium cgroup
program that stays loaded. See [Uninstall](../installation/index.md#uninstall).

`stratum upgrade --from` gives the upgrade binary the installed binary's
SELinux label before handing off to it, so systemd can execute it wherever it
was staged; `--dry-run` and `--check` leave the label alone. Stratum also
registers that label for `stratum*` files in `/var/lib/stratum/upgrade`, so
`restorecon` gives a staged binary a label systemd can execute. Copying a file
in does not label it: run `restorecon` or `chcon` before running it directly
from a systemd unit. On a node with SELinux, the first start of this release
registers the new file context and relabels `/var/lib/stratum` once, as a
change to Stratum's file contexts always does. See
[Upgrades & Rollback](../cluster-admin/upgrades.md#upgrade-one-node).

The CIS profile and its auditor are part of Stratum PRO. The engine keeps the
profile seam, the controls that are on in every cluster and the mechanisms a
profile is built from, but registers no profile of its own.
`stratum up --profile cis`, and a node whose saved state records the `cis`
profile, refuses to start before it stages a payload or rewrites a file, and an
upgrade of a `cis` node to this engine release refuses before swapping any
binary; move such a node onto a Stratum PRO binary with
`stratum upgrade --from`, one node at a time. `stratum hardening check`,
`stratum hardening encrypt-existing` and the MCP tools `hardening_check` and
`hardening_encrypt_existing` are not in this engine, the dashboard has no
Hardening screen, and `/api/v1/config` has no `cisProfile` field. See
[The CIS profile and `hardening check`](../cluster-admin/hardening.md#the-cis-profile-and-hardening-check)
and [Stratum PRO](../pro/index.md).

`stratum upgrade --cluster` imports the upgrade binary's images on every Ready
node before it upgrades the first one. The add-ons roll out to every node as
soon as one control plane is upgraded, and a node still on the previous release
had no way to get their images: the mirror serves no anonymous pulls and an
airgapped node reaches no registry, so the new Cilium pods could not start
there and that node's drain stalled. The run imports them only when it is
started from a release with this change, so start it from the new binary. See
[Add-ons during a rolling upgrade](../appendices/upgrade-reference.md#add-ons-during-a-rolling-upgrade).

A `HelmChart` can take values from Secrets in its namespace with
`spec.valuesSecrets`, so a password need not sit in the `HelmChart`, where
anyone who can read it can read the password. Only a `HelmChart` in a
privileged namespace (`kube-system` by default) may use it. See
[Values from Secrets](../cluster-admin/hardening.md#values-from-secrets).
Earlier releases do not know the field: an operator on one upgrades such a
chart without the Secret values and drops the field, during a rolling upgrade
or after a rollback. See
[HelmCharts that take values from Secrets](../appendices/upgrade-reference.md#helmcharts-that-take-values-from-secrets).

A cluster upgrade no longer leaves an unconfined node behind. Before it drains
any node, it checks every Ready node that still needs this build for the
container-selinux, policycoreutils, policycoreutils-python-utils and
libselinux-utils packages, and refuses to start — naming the nodes — when an
enforcing node, or one whose profile requires SELinux, lacks any of them.
Install the packages on the named nodes, or set `spec.selinux: false` in the
node's config file (a node whose profile requires SELinux has no opt-out), and
re-run. A permissive node without the packages is not refused, and is warned
when it next starts. `upgrade --check` reports the same refusal as exit code
11. See
[SELinux confinement](../appendices/upgrade-reference.md#selinux-confinement).

A change of the operator's leader no longer deletes a manifest stack you added
on only some control planes. Before, a new leader without the files deleted the
stack's objects, PersistentVolumeClaims and their data included. Now only a
control plane that applied the stack deletes it. If that control plane is gone
for good, the objects stay. Once you delete its Node, the leader logs them so
you can delete them by hand. On any cluster, the operator now also keeps an
object whose `stratum.ciq.com/stack` label names another stack, and an object of
a stack you added that no longer has the label or that you created again by hand;
if no stack records it, delete it by hand. A control plane reinstalled under the
same name still needs its stacks put back before it rejoins.

**Before you upgrade an HA cluster**, copy every stack you added to
`/var/lib/stratum/manifests/` on every control plane, with the same files on
each. Until every control plane runs this release, a failover to one on an
earlier release can still delete a stack whose files are missing there, and its
data. See
[Manifests in an HA cluster](../cluster-admin/index.md#manifests-in-an-ha-cluster).

The dashboard's node shell is on by default. A cluster whose config leaves out
`spec.dashboard.enableNodeShell` offers a root shell on its nodes to any
dashboard user whose RBAC can create privileged pods, the `cluster-admin`
sign-in token included, from the first restart on this release. Set
`enableNodeShell: false` on every control plane before upgrading to keep it
withheld. See
[The dashboard](../cluster-admin/index.md#the-dashboard).

Cluster certificate commands now stop gracefully on the first SIGHUP, as they
do on SIGINT and SIGTERM. `stratum certs rotate-ca --cluster` and
`stratum certs migrate-etcd-ca --cluster` stop at the next step boundary and
allow cleanup to run; previously SIGHUP terminated them immediately. A second
signal forces termination. Follow the command's recovery guidance before
resuming. See the [certificate lifecycle upgrade notes](../cluster-admin/certificates.md#upgrading-from-an-earlier-release).

`stratum certs migrate-etcd-ca --cluster` now waits, with pauses that add up to
about 90 seconds, for a member whose etcd refused the connection or accepted it
but did not answer TLS — what a just-power-cycled control plane looks like
before it rejoins [raft](../appendices/glossary.md) — and, if it still refuses, names the steps to take. See
[the etcd trust domain](../cluster-admin/hardening.md#etcds-trust-domain).

The kubelets have their own client CA. On a cluster created by this release,
a certificate the cluster root signs, `admin`'s included, no longer reaches a
kubelet's API, and the API servers reach the kubelets with an RBAC identity
rather than `system:masters`. A cluster created earlier keeps the cluster root
as its kubelets' client trust until `stratum certs migrate-kubelet-client-ca
--cluster --yes` moves it. See the
[certificate lifecycle upgrade notes](../cluster-admin/certificates.md#upgrading-from-an-earlier-release).

kube-vip no longer runs as `system:masters`. Its certificate names the user
`system:kube-vip` with no group, and the Role `kube-system/stratum:kube-vip`
grants it only its election Lease. Its pod no longer mounts the directory
holding the admin kubeconfig. See
[kube-vip's identity](../cluster-admin/hardening.md#kube-vips-identity).

kube-scheduler's pod mounts only its own kubeconfig, which moves to
`/var/lib/stratum/kubeconfig/scheduler/`. It no longer mounts the PKI
directory or the directory holding the admin kubeconfigs. An upgrade writes the
new file before restarting kube-scheduler. See
[kube-scheduler's files](../cluster-admin/hardening.md#kube-schedulers-files).

NodePorts answer on every address of the interfaces Cilium attaches to, as
kube-proxy's do, including a kube-vip VIP. Before, Cilium served them on each
node's primary address only, so a NodePort reached through the VIP answered
only from the controller holding it. Upgrading restarts the Cilium agents
once, one node at a time.

On hosts booted without systemd, `/` was not a shared mount, and containerd
refused the host-path mounts Cilium's pods make ("not a shared or slave
mount"), so the node never became Ready. `stratum up`
now makes `/` a shared mount with `mount --make-rshared /` when it is private;
a root that is already shared, or a slave, is left alone, and a failing mount
warns without stopping the start.

Every cluster runs a dashboard, on NodePort `30443` of every node unless
`spec.dashboard` moves or disables it. A cluster where another Service already
holds that port keeps the other Service and serves the dashboard on a ClusterIP until the port is free. Set
`spec.dashboard.nodePort` on every control plane to give the dashboard a
NodePort of its own. See
[Connect to the dashboard](../cluster-admin/index.md#connect-to-the-dashboard).

`admin.conf` is no longer `system:masters`. Its certificate carries the group
`stratum:cluster-admins`, which the ClusterRoleBinding `stratum:cluster-admins`
binds to `cluster-admin`, so deleting that binding revokes every `admin.conf`
without a CA rotation. A new root-only `super-admin.conf` keeps
`system:masters` for Stratum's own clients and for recovery. See
[admin.conf and super-admin.conf](../cluster-admin/hardening.md#adminconf-and-super-adminconf).

An upgraded cluster moves off `system:masters` on its own. On each control
plane's first start of this release, once the bindings the new certificates
need exist, Stratum reissues every leaf and restarts that control plane's
components, one control plane at a time. Copies of `admin.conf` made before the
upgrade keep `system:masters` until they expire or the cluster CA is rotated. See
[Upgraded clusters and system:masters](../cluster-admin/hardening.md#upgraded-clusters-and-systemmasters).

HelmCharts whose `spec.repo` is an `oci://` reference install. Previously every one
failed with `unable to lookup chart ..., missing registry client`; only
`http(s)://` repositories and `chartContent` worked.

`stratum uninstall` now removes the local-path provisioner's volume directory
`/opt/local-path-provisioner`, which `stratum up` creates on SELinux hosts and
the provisioner creates on its first volume, and which earlier uninstalls left
behind. It is removed only when it is an empty plain directory: when it holds
anything, such as the data of volumes the provisioner made, or is a mount point
or a symlink, uninstall keeps it and prints the path and the reason.

etcd's data directory `/var/lib/stratum/etcd`, and the copies a snapshot restore
keeps beside it, are now 0700 on every cluster. A host tool that reads them
without root, such as a backup or monitoring agent, loses access once the node
restarts on this release. Run such a tool as root, or give it access another
way, before upgrading.

`stratum uninstall --yes` removes the `OLD_CILIUM_*` iptables and ip6tables
chains a Cilium agent leaves behind when it stops after renaming its chains
and before deleting the renamed ones; previously those chains survived the
uninstall and a re-run reported the node clean. The same uninstall no longer
saves `/run/stratum-uninstall-netns.json` as incomplete because a container or
pod sandbox was removed between listing it and reading its spec: one that a
second listing no longer names is gone, with no namespace to detach.
Previously one such container made every re-run fail with the same error until
a reboot.

A HelmChart fetched from an HTTP(S) repository now authenticates against the
operator's `/var/lib/stratum/helm/repositories.yaml`: the entry whose URL
names the same repository supplies the username and password and the CA and
client-certificate files, and its credentials reach another host only when the
entry sets `pass_credentials_all: true`. Previously the credentials of a
`spec.repo` fetch were never sent, so a private HTTP repository was reachable
only inline (`chartContent`) or as a named `repo/chart` reference whose index
was already cached.

**Breaking:** `stratum mcp --transport http` requires `--token-file`, and
refuses to start without it. Loopback was no boundary: any local user or
`hostNetwork` pod on the node could call the server's tools, which run as root.
Before upgrading a node that serves MCP over HTTP, create a token file of mode
`0600`, owned by the user that runs the server, holding at least 32 characters (`openssl rand -hex 32`), add
`--token-file` to the command or unit that starts the server, and have each
client send `Authorization: Bearer <token>`. The stdio transport is unchanged.
See [Running it over HTTP](../cluster-admin/mcp.md#running-it-over-http).

This release exposes the engine's backup evidence — the effective snapshot
policy, the local and remote catalogs, the deduplicated census that counts
every backup once across both stores, and the maintenance diagnostics — as
one bounded read from the CLI, the Go API and MCP, and starts a node-owned
publisher that records a summary of it every minute. See the
[prepared release notes](backup-evidence.md).

`spec.storage.default` now takes only `local-path` or `none`, and Stratum
refuses a cluster config with any other value. Earlier releases accepted any
value and ran every value but `local-path` as `none`, with no default
StorageClass. `stratum upgrade` refuses a control plane whose config has such a
value, before it changes anything: set `none` to keep the cluster as it runs,
then upgrade. See
[local-path is the default StorageClass](../networking-storage/index.md#local-path-is-the-default-storageclass).

`stratum up` refuses a new node whose kernel cannot load the modules
Cilium's iptables rules use, and names the missing ones. A node that was
brought up before gets a warning and starts. Rocky Linux 10 and RHEL 10 ship
the modules in `kernel-modules-extra`, which a cloud image does not include.
Without them, Cilium treats the kubelet's probes as traffic from outside the
cluster. A network policy that admits the node, the default deny included,
then drops the probes. On a node that was brought up before this release,
install the package for the running kernel. Cilium then installs its rules, and
the node needs no restart. See
[Required packages](../installation/index.md#required-packages).

**Check before upgrading:** Cilium v1.20.6 rejects some `CiliumNetworkPolicy` and
`CiliumClusterwideNetworkPolicy` objects that earlier versions accept: those with
certain `endPort`, ICMP `type` or CIDR values, such as an `endPort` beside
a named port, or `type: "8"` in quotes. The upgrade can still succeed, but Cilium
stops enforcing the whole policy, its egress and deny rules included. A workload that
no other policy selects can become open to all traffic. Before you upgrade from a
build with an earlier Cilium, find and resolve any policy whose latest edit Cilium
already rejected: see
[Check for rejected policies](../appendices/upgrade-reference.md#check-for-rejected-policies).
`False` under `VALID` alone does not mean that. Then find and fix the policies
Cilium v1.20.6 rejects, as the page below describes: some obvious edits open
traffic that was blocked. Rolling back does not restore a policy
whose latest edit was already rejected. Stratum's own policies are not
affected. See
[Cilium policies that v1.20.6 rejects](../appendices/upgrade-reference.md#cilium-policies-that-v1206-rejects).

The Cilium update ships a new Envoy image, so `cilium-envoy` restarts. That briefly
interrupts allowed HTTP traffic under a Cilium Layer 7 (L7) policy. In one upgrade
test from Cilium v1.20.5, on arm64 with three control planes and one worker, that
traffic dropped for up to 12 seconds during the upgrade and up to 10.5 seconds
during rollback. Those are results from one test, not limits: yours can take
longer. Denied traffic stayed blocked. Traffic without an L7 policy showed no
drops, apart from single failed DNS probes during the upgrade.
