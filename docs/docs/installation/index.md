# Installation

This page installs Stratum on a node and brings up a single node or a
cluster of nodes and workers. It covers what each host needs first, including
the host firewall, and how to remove Stratum again. You need root on every node
and the `stratum` artifact. Settings beyond a first install, such as the node IP,
the systemd unit and SELinux labelling, are on [Configuration](configuration.md).

## The artifact

Stratum ships as one executable with an appended payload:

```
stratum
  ELF                supervisor + operator
  payload/bin        the component binaries
  payload/images     OCI archive of the container images
```

The artifact is the airgap package. It carries every component and image, so an
install needs no registry, no image list to pre-pull and no registry
credentials. An SELinux host also needs its distribution's SELinux policy
packages, from its own mirror; see [Required packages](#required-packages).

`stratum which` reports what a staged tree contains. `stratum stage --root <dir>`
unpacks the payload without starting anything.

## Prerequisites

| | |
|---|---|
| OS | Linux, **cgroup v2 only** |
| Privileges | root |
| Architecture | amd64 or arm64, both built natively |
| Network | none required for install; node IP autodetection needs a default route or a single global IPv4 address, see [Node IP](configuration.md#node-ip) |
| Firewall | firewalld may be running; see [Host firewall](#host-firewall) |
| Packages | on an SELinux host, the SELinux policy packages; on Rocky Linux 10 and RHEL 10, `kernel-modules-extra` for the running kernel; for `stratum uninstall`, `tc`, `iptables` and `bpftool`; see [Required packages](#required-packages) |
| Hostname | a valid Kubernetes node name once lowercased; see [Hostname](#hostname) |

### Required packages

On a host where SELinux is enabled, Stratum needs these packages from the
distribution's AppStream and BaseOS repositories:

* `container-selinux`, which defines the SELinux types for a container runtime
  and its files.
* `policycoreutils-python-utils`, which provides `semanage`.
* `libselinux-utils`, which provides `matchpathcon`. `policycoreutils`
  requires it, so it is installed wherever SELinux is.

```bash
sudo dnf install container-selinux policycoreutils-python-utils libselinux-utils
```

When SELinux is enforcing, `stratum up` refuses a new node without these
packages and names what is missing. A profile that requires SELinux refuses it
in permissive mode too. On any other host, and on a node that was brought up
before, `stratum up` prints a warning and continues. Stratum applies the labels
on the first start after you install the packages. To apply them straight
away, run `sudo systemctl restart stratum`. Stratum was tested with
`container-selinux` 2.245 on Rocky Linux 9.8.

Cilium installs iptables rules on every node, and the kernel must be able to
load the modules those rules use: `xt_mark`, `xt_comment`, `xt_CT`,
`xt_TPROXY`, `xt_addrtype`, and `nft_compat` or `ip_tables`. Rocky Linux 9 and
RHEL 9 ship them with the kernel. Rocky Linux 10 and RHEL 10 ship them in
`kernel-modules-extra`, which a cloud image does not include. Install the
package for the kernel that is running:

```console
# dnf install kernel-modules-extra-$(uname -r)
```

`dnf install kernel-modules-extra` without the kernel release installs the
modules of the newest kernel, and so does a package that pulls it in, such as
`iptables`. The node cannot load those until it boots that kernel.

`stratum up` refuses a new node whose kernel cannot load the modules, and names
the ones that are missing. On a node that was brought up before, it prints a
warning and continues.

Without the modules, Cilium cannot install its rules and treats the kubelet's
probes as traffic from outside the cluster. A network policy that admits the
node, such as the
[default deny](../networking-storage/index.md#deny-traffic-between-namespaces),
then drops the probes. The pods it covers never become Ready. Cilium installs
its rules as soon as the kernel can load the modules, and the node needs no
restart. Stratum was tested with `kernel-modules-extra` on Rocky Linux 10.3.

`stratum uninstall` needs three more tools to remove Cilium's datapath:

* `tc`, from `iproute-tc` on Rocky Linux and RHEL.
* `iptables-save` and `ip6tables-save`, from `iptables`.
* `bpftool`, from `bpftool`.

```bash
sudo dnf install iproute-tc iptables bpftool
```

Uninstall looks for these tools only in `/usr/sbin`, `/usr/bin`, `/sbin` and
`/bin`, never on your `PATH`. A tool installed anywhere else counts as missing.

### Hostname

Stratum registers each node under its short hostname, the part before the
first dot, in lowercase. A host named `HK-k8s-ctrl-01.example.com` registers as
the node `hk-k8s-ctrl-01`. Use the lowercase name wherever a command names the
node, such as `stratum kubectl get node hk-k8s-ctrl-01`.

The lowercase short name must be a valid Kubernetes node name: lowercase
letters, digits and `-`, starting and ending with a letter or digit. A name
with an underscore or a space is not. `stratum up` refuses such a host before
it changes anything on it, with an error that starts
`stratum up: this host's name "<hostname>" cannot name a Kubernetes node`.
Set a valid hostname, then run `stratum up` again:

```console
# hostnamectl set-hostname k8s-ctrl-01
```

Renaming a node after it joined affects workers and control planes
differently:

- A worker keeps the node name it registered under. Its restarts and
  `stratum upgrade` use that saved name.
- A control plane takes its name from the hostname again on every
  `stratum up`. After a rename to a valid hostname it registers as a new
  Node, and after a rename to a hostname that is not valid it refuses to
  start. `stratum upgrade`, `--check` included, refuses a control plane whose
  hostname no longer gives its registered name, before it changes anything.
  Set the hostname back to the registered name, then upgrade. A difference
  only in capital letters is not a rename.

Snapshots and backup evidence are named after the current hostname,
lowercased, whether or not it is a valid node name.

A control plane that an earlier release left unregistered because its hostname
had capital letters needs no change of hostname. Run `stratum up` again with
this release. It reissues the node's certificates for the lowercase name, and
the node registers.

### SELinux

Stratum installs and runs on an SELinux-enforcing host, which is the default
on Rocky Linux, RHEL and RLC. On every start, `stratum up` registers SELinux
file contexts for its paths and relabels its files, and each container runs
confined with its own label. [SELinux](configuration.md#selinux) on the
Configuration page lists what Stratum labels, how containers run and how to
turn labelling off.

### Data directory on another filesystem

`/var/lib/stratum` holds the binaries, images, etcd and pod volumes, and may
be too large for the root filesystem. It can be a separate filesystem mounted
at `/var/lib/stratum`, or a bind mount of a directory on another filesystem
(an `/etc/fstab` entry with the `bind` option).

Mount it before the first `stratum up`. `stratum uninstall` empties a mounted
`/var/lib/stratum` and leaves the mount in place.

On an SELinux host, Stratum labels the mounted directory on start as it does
one on the root filesystem. Every start also resets the labels of its binaries
in `/var/lib/stratum/bin`, whatever type they have. A bind mount of a directory
under `/home` needs this: the binaries get `home_bin_t` there, which a plain
`restorecon` keeps and the container runtime cannot be started from.

A symbolic link at `/var/lib/stratum` is not supported. The SELinux file
contexts are registered for the path `/var/lib/stratum`, and the relabel does
not follow a link.

### Host settings

`stratum up` prepares the host on every start:

* It loads the `overlay` and `br_netfilter` modules, and lists them in
  `/etc/modules-load.d/k8s.conf` so they load again after a reboot.
* It loads the modules Cilium's iptables rules use; see
  [Required packages](#required-packages).
* It turns swap off.
* It writes `/etc/sysctl.d/99-stratum.conf` with the settings pod networking
  needs (`ip_forward` and `bridge-nf-call-iptables`). A profile that declares
  sysctls gets its own drop-in beside it, `/etc/sysctl.d/99-stratum-<profile>.conf`.
* It raises `fs.inotify.max_user_instances` to at least 8192 and
  `fs.inotify.max_user_watches` to at least 524288. With the distribution
  default of 128 instances, a node with a few dozen pods runs out, and a
  workload fails with `too many open files`. A host already set higher keeps
  its value.
* It makes the root filesystem a shared mount (`mount --make-rshared /`, which
  applies to every mount under it) when it is private. systemd does this at
  boot, but other init systems do not, and containerd refuses the host-path
  mounts Cilium's pods make on a private root. A root that is already shared,
  or a slave, is left alone.
* When `kernel.apparmor_restrict_unprivileged_unconfined` is `1`, as on Ubuntu
  26.04, it loads an AppArmor profile named `runc` that covers Stratum's runc,
  so containers can signal their own processes. See
  [AppArmor](configuration.md#apparmor) on the Configuration page.

`stratum stage` and `stratum up` set their own umask to `022`, so the node's
file modes do not depend on the shell or unit that starts them. Hardened hosts,
such as those following a Center for Internet Security (CIS) benchmark, often
set root's umask to `027` or `077`. Without the fixed umask, containers that run
as a non-root user could not read their own image or mounted ConfigMaps, and
CoreDNS would crash-loop. Other `stratum` commands keep the caller's umask.
Files Stratum creates with an explicit `0600` or `0700` mode, such as keys, keep
that mode.

## Host firewall

Stratum does not configure a host firewall for you. On a host that runs
firewalld, `stratum up` adds the bindings pods on the node need, and you open
the ports nodes use to reach each other. Read this section before the first
`stratum up` on any host where firewalld is running.

!!! warning "Turning firewalld off removes the only filter on the host"
    Cilium, as Stratum configures it, runs with its host firewall off
    (`enable-host-firewall: "false"`). Nothing in the Stratum stack filters
    traffic to the node itself. With firewalld stopped, every listener in
    [What a node exposes](#what-a-node-exposes), including the API server and
    the kubelet, answers on every interface, the public one included. If pods
    cannot reach the API server or a worker cannot join, fix the firewalld
    configuration with the steps below instead of stopping firewalld. Protect
    the nodes with firewalld, a network firewall or security group, or both.

### What a node exposes

These listeners answer on every interface that no firewall filters:

| Port | Process | Nodes |
|---|---|---|
| 6443/tcp | kube-apiserver | control planes |
| 10250/tcp | kubelet | all |
| 9448/tcp | Stratum operator admission webhook | control planes |
| 9962/tcp | Cilium agent metrics | all |
| 9963/tcp | cilium-operator metrics | wherever the operator pod runs (any node) |
| 9964/tcp | cilium-envoy metrics | all |
| 8472/udp | Cilium VXLAN | all |
| 30443/tcp | the dashboard's NodePort (`spec.dashboard.nodePort`). Cilium answers it before netfilter, so firewalld does not filter it | all, while the dashboard is on |

etcd listens on `127.0.0.1` and the node IP only, so it is reachable wherever
the node IP is.

The three Cilium metrics ports serve Prometheus metrics over plain HTTP, with no
authentication. Nothing in Stratum connects to them, so they are not in
[Ports between nodes](#ports-between-nodes) and the firewalld check does not
look for them. Only a metrics collector has to reach them, on the IP of each
node it scrapes. If you run one, open `9962/tcp`, `9963/tcp` and `9964/tcp` to
the collector and to nothing else.

To admit each of these from only the networks that need it, see
[Limit who can reach the API server](#limit-who-can-reach-the-api-server).

### firewalld

RLC and RHEL ship with firewalld running, and so do some providers' Rocky Linux
images. firewalld puts an interface that belongs to no zone in the default
zone, which rejects pod traffic to the node. Without a binding for the pod
interfaces, CoreDNS and local-path-provisioner never become Ready and log
`dial tcp 10.96.0.1:443: connect: no route to host`.

When firewalld is running, `stratum up` adds two interface bindings on every
start, in both the runtime and the permanent configuration:

| Interface pattern | Zone | Purpose |
|---|---|---|
| `lxc+` | `trusted` | Cilium's host-side pod interfaces, so pods can reach services on their own node |
| `lxcbr+` | the host's default zone, unless you already bound `lxcbr+` to another zone that is not `trusted` | keeps the standard LXC bridge, `lxcbr0`, out of the `trusted` zone |

`stratum up` never runs `firewall-cmd --reload`. It records the bindings it
adds in `/var/lib/stratum/firewalld.json`. `stratum uninstall` removes only
those, and keeps any binding you made yourself.

On a node an earlier release brought up, `stratum up` also removes the
pod-range source binding that release added to the `trusted` zone, and prints
`firewalld: removed unsafe trusted source <range>`. It removes only a binding
it recorded as its own, so one you add yourself stays.

These bindings cover pods on the same node only. To set up the rest:

1. Allow the [ports between nodes](#ports-between-nodes) in the host firewall
   and in any network firewall between the nodes.
2. On every node, apply [a tested firewalld configuration](#a-tested-firewalld-configuration),
   which opens those ports to the node subnet and admits pods on other nodes.

When `stratum up` cannot add the `lxc+` binding safely, it does not add it,
prints a `WARN: firewalld:` line and starts the node anyway. Pods on that node then
cannot reach it. Fix the cause, then run `sudo systemctl restart stratum`:

| The warning says | Cause | Fix |
|---|---|---|
| `interface lxc+ belongs to zone "<zone>"` | you bound `lxc+` to another zone; Stratum does not move it | remove it from that zone, or make that zone admit pod traffic |
| `lxc+ also matches <interfaces>, which is not a Cilium pod interface` | a bridge or physical interface other than `lxcbr*` has a name that starts with `lxc` | rename that interface, or bind each Cilium interface by its exact name with `firewall-cmd --zone=trusted --add-interface=lxc<id>` |
| `cannot list interfaces to check what lxc+ would match` | `stratum up` cannot read `/sys/class/net` | check that `/sys` is mounted and readable by root |
| `cannot establish a non-trusted zone for lxcbr+` | the default zone is `trusted`, or `firewall-cmd` failed | set a default zone other than `trusted` |
| `lxcbr+ already belongs to trusted` | you bound `lxcbr+` to the `trusted` zone | move `lxcbr+` to a zone that is not `trusted` |
| `cannot check daemon state` | `firewall-cmd --state` failed | check that firewalld and its D-Bus service respond |

A veth you created yourself with a name that starts with `lxc` also matches
`lxc+`, and Stratum cannot tell it from a pod interface.

#### When `stratum up` warns about the ports between nodes

On every start, after it prepares the node, `stratum up` reads the running
firewalld configuration and checks that the
[ports between nodes](#ports-between-nodes) this node receives are admitted
from its own network. A control plane checks every port in that table; a
worker checks `10250/tcp`, `8472/udp`, `4240/tcp` and ICMP echo. Each node also
checks that its pod range is a source of a zone with target `ACCEPT`, such as
`trusted`, or that the default zone has target `ACCEPT`. A worker skips that
check when it has no saved pod range, as after a join without `--pod-cidr`.

The zones checked are the zone of the interface that holds the node IP, by
its name or a binding such as `eth+` (the default zone when the interface is
in none), and every zone with a source on
the node IP's network. A port counts as admitted when one of those zones has
target `ACCEPT`, lists the port or its protocol, or has a service that does,
directly or through the services it includes.
When none does, `stratum up` prints one line and starts the node anyway:

```text
WARN: firewalld: zone "public" does not admit 6443/tcp, 10250/tcp, 2379-2380/tcp, 9448/tcp, 8472/udp, 4240/tcp; pod range 10.245.0.0/16 from other nodes; ...
```

A single-node cluster does not need these ports, and the line can be ignored
there. Otherwise apply [a tested firewalld configuration](#a-tested-firewalld-configuration),
then restart Stratum with `sudo systemctl restart stratum` to check again.

The check reads the running configuration only. A port added without
`--permanent` passes the check and closes again on the next reload or reboot.
It does not evaluate rich rules or policies, and cannot tell which nodes an
ipset or MAC address source holds. When any of these could apply, the line
says `may not admit` instead of `does not admit`. It does not read direct
rules. No line means the zones admit the ports, not that every rule on the
path does.

| The warning says | Cause | Fix |
|---|---|---|
| `zone "<zone>" does not admit <ports>` | no zone that receives traffic from the node network opens those ports | open them, for example with the tested configuration |
| `pod range <range>` | no zone with target `ACCEPT` has the pod range as a source | add the pod range to the `trusted` zone, as the tested configuration does |
| `may not admit` | rich rules, an ipset or MAC source, a zone priority, a policy, or a pod-range source zone without target `ACCEPT` could change the result | check those rules by hand |
| `did not check the ports between nodes: <reason>` | `firewall-cmd` failed, printed output the check cannot read, took longer than 10 seconds, or no interface holds the node IP | fix the reason it names, then restart Stratum |

#### When `stratum up` warns about the API server port

A control plane also checks the opposite: whether firewalld admits the API
server port, `6443/tcp`, on an interface other than the one that holds the
node IP. It looks at every interface that is up and has an address another
host can send to, except Cilium's own (`cilium_*` and the `lxc*` pod
interfaces), finds the zone the interface is bound to, or the default zone
when it is bound to none, and reports each interface whose zone admits the
port. Two bindings can match one interface, as `lxc+` and `lxcbr+` both match
`lxcbr0`. firewalld does not prefer the exact name or the longer prefix. From
version 2.0 it applies the zone with the lowest ingress priority, and among
equal priorities the zone whose name sorts first, so `public` comes before
`trusted` and `trusted` before `work`; the check reads that one zone. An
earlier firewalld applies the binding that was added last, which
`firewall-cmd` does not show, so the check reads every matching zone and says
`may be admitted`. A global address or an IPv4 link-local one (`169.254.0.0/16`) counts.
An IPv6 link-local address alone does not, because every interface that is up
has one, so an interface with no other address is not reported even though a
host on its link can reach the API server at that address. A bridge or
physical interface whose name starts with `lxc` is checked like any other. A
service limited to a destination counts as admitting the port when the
destination covers any address on the node, the VIP included, other than a
loopback address. The line reads:

```text
WARN: firewalld: the API server port 6443/tcp is admitted from any address on eth1 (zone "public"), which does not hold the node IP. ...
```

The line is a prompt to look, not a failure, and the node starts either way.
A host cannot tell which of its networks you manage the cluster from, so the
check does not try to. It reports an interface's zone because that zone
admits a connection from any address no source zone claims. It never reports a
zone bound to a source, which admits only that source. If you do manage the
cluster from the network on that interface, admit that network by its source
instead, as [Limit who can reach the API server](#limit-who-can-reach-the-api-server)
describes, and the line goes away. If kube-vip announces the VIP on an
interface other than the node IP's (`spec.vip.interface`), that interface is
reported too when its zone admits the port.

The interface that holds the node IP is not reported, whatever its zone
admits: the other nodes reach the API server there. The check has the limits
of the one above. It reads the running configuration, and it says
`may be admitted` when a rich rule, a zone priority or a policy could change
the result. It does not find a port that only a rich rule or a direct rule
opens.

| The warning says | Cause | Fix |
|---|---|---|
| `the API server port 6443/tcp is admitted from any address on <interface> (zone "<zone>")` | the zone that interface falls into opens `6443/tcp`, lists a service that does, or has target `ACCEPT` | remove the port from that zone, and admit the networks that need it by source |
| `may be admitted` | a rich rule, a zone priority or a policy could change the result, or, on a firewalld earlier than 2.0, two bindings match the interface | check those rules by hand; for two bindings on the nftables backend, `nft list chain inet firewalld filter_INPUT_ZONES` lists them in the order firewalld tries them |
| `did not check which interfaces admit the API server port: <reason>` | the interfaces could not be listed, or a zone or service could not be read | fix the reason it names, then restart Stratum |

### Ports between nodes

On a multi-node cluster, nodes have to reach each other on their node IPs.
`stratum up` opens none of these ports, because which interfaces and zones face
the other nodes depends on your network:

| Port | From → to | Used by |
|---|---|---|
| 6443/tcp | every node → control planes | API server; workers join through it |
| 10250/tcp | control planes → every node | kubelet: `kubectl logs`, `exec` and `top` |
| 2379-2380/tcp | control plane ↔ control plane | etcd client and peer traffic |
| 9448/tcp | control plane ↔ control plane | Stratum operator admission webhook; an API server can call it on any control plane |
| 8472/udp | every node ↔ every node | Cilium VXLAN: pod traffic between nodes |
| 4240/tcp | every node ↔ every node | Cilium health checks |
| ICMP echo (types 8 and 0) | every node ↔ every node | Cilium health checks |

The table covers IPv4 and the Cilium configuration Stratum ships, a VXLAN tunnel
with kube-proxy replacement.

A control plane that announces the VIP over BGP (`spec.vip.bgp`) also opens
TCP 179, or each peer's `port`, from its node IP to its routers. kube-vip does
not listen on 179. See
[Announce the VIP over BGP](../cluster-admin/high-availability.md#announce-the-vip-over-bgp).

A control-plane join checks port 2380. If the existing control planes cannot
reach the joining node on it, the join removes the etcd member it added and
stops. See [If the join refuses](../cluster-admin/high-availability.md#if-the-join-refuses).

Pods also have to reach the node. A pod's call to the `kubernetes` Service
(`10.96.0.1:443`) reaches the API server as `<node IP>:6443`, from the pod's
own address. The `lxc+` binding admits a pod on the same node. A pod on another
node needs a rule for the pod range (`10.245.0.0/16` by default), which the
configuration below adds.

### A tested firewalld configuration

This configuration adds a `stratum` zone for traffic from the node subnet,
opens the ports between nodes in it, and trusts the pod range. Apply it on
every node, before or after `stratum up`.

1. Check which firewalld backend the node uses:

    ```bash
    sudo grep -E '^[[:space:]]*FirewallBackend[[:space:]]*=' /etc/firewalld/firewalld.conf
    ```

    `FirewallBackend=nftables` is the tested backend. When the file is readable
    and `grep` prints nothing (exit 1), firewalld uses nftables too. When
    `grep` reports an error, such as a missing file, the check says nothing
    about the backend.

    !!! warning "On the iptables backend, a reload can flush Cilium's rules"
        With `FirewallBackend=iptables`, `firewall-cmd --reload` can remove
        Cilium's rules along with firewalld's own, and break pod networking on
        a running node. On that backend, do not run the last command of the
        next step on a node that is running Stratum.

2. Run these commands. Replace `10.50.0.0/24` with your node subnet, and
   `10.245.0.0/16` with your pod range if you changed it.

    !!! warning "The `stratum` zone admits only what you add to it"
        After the reload, firewalld matches every connection from the node
        subnet against the `stratum` zone instead of the interface's own zone.
        Services that zone allowed no longer apply to those connections. The
        commands add `ssh`. Add any other port you use to manage the nodes from
        the node subnet before you run the reload.

    ```bash
    sudo firewall-cmd --permanent --new-zone=stratum
    sudo firewall-cmd --permanent --zone=stratum --add-source=10.50.0.0/24
    sudo firewall-cmd --permanent --zone=stratum \
      --add-port=6443/tcp --add-port=10250/tcp --add-port=2379-2380/tcp \
      --add-port=8472/udp --add-port=4240/tcp --add-port=9448/tcp
    sudo firewall-cmd --permanent --zone=stratum --add-service=ssh
    sudo firewall-cmd --permanent --zone=trusted --add-source=10.245.0.0/16
    sudo firewall-cmd --reload
    ```

    Keep `--add-service=ssh` in its own command. firewalld 2.4.3 rejects
    `--add-service` combined with `--add-port` with `argument --add-service:
    not allowed with argument --add-port`, and then adds neither.

3. Check the result:

    ```bash
    sudo firewall-cmd --zone=stratum --list-all
    sudo firewall-cmd --get-zone-of-interface=lxc+
    kubectl get pods -A
    ```

    The `stratum` zone lists the node subnet, the ports and `ssh`. Once
    `stratum up` has run, `lxc+` belongs to `trusted`. Every pod reaches
    `Running`, CoreDNS included.

How the configuration behaves:

- firewalld matches a zone bound to a source before a zone bound to an
  interface. The `stratum` zone does not compete with the zone NetworkManager
  assigns to each connection. Traffic from outside the node subnet, including
  the public interface, still falls into that interface's own zone.
- A zone with the default target, such as `public` or `stratum`, accepts ICMP
  unless you block it, so the health checks need no ICMP rule. The `drop` and
  `block` zones refuse ICMP too.
- Stratum never removes bindings you made, so these survive `stratum up` and
  `stratum uninstall`.
- On the nftables backend, reloading, restarting or stopping firewalld leaves
  Cilium's rules in place. Cilium keeps them in the `ip` `filter`, `nat`,
  `mangle` and `raw` tables, and firewalld manages only its own
  `inet firewalld` table.

!!! warning "The pod range is trusted on every interface"
    The `trusted` source binding admits every packet with a pod-range source
    address, whichever interface it arrives on. For this reason `stratum up`
    does not add it for you. Make sure nothing outside the cluster can send
    your nodes traffic from the pod range, for example by dropping it at your
    network firewall.

!!! note "What was tested"
    The configuration was tested on Rocky Linux 9.8 (firewalld 1.3.4, nftables
    backend, SELinux enforcing) with one control plane and two workers. Workers
    joined, pods, Services and DNS worked across nodes, `kubectl logs` and
    `exec` worked, and Cilium's health checks passed from every node. It kept
    working through `firewall-cmd --reload` and `systemctl restart firewalld`.
    The commands as shown, with `ssh` in its own command, were also tested on
    Rocky Linux 10.2 with firewalld 2.4.3. `9448/tcp` and the `lxc+` and
    `lxcbr+` bindings `stratum up` adds were not part of the multi-node test.

### Limit who can reach the API server

The API server listens on every address of a control plane, and no setting
binds it to one. The VIP, the other nodes, the node's own health checks,
certificate rotation, snapshots and upgrades all reach it on different
addresses of the same node, so a single listen address would break them. The
same holds for the other listeners in
[What a node exposes](#what-a-node-exposes). Limit who can reach them with the
host firewall instead.

Each listener, and who has to reach it:

| Port | Listener | Who must reach it | Admitted by |
|---|---|---|---|
| 6443/tcp | kube-apiserver, on control planes, at the node IP and the VIP | every node; pods, calling the `kubernetes` Service; the machines you run `kubectl` from | `stratum`; `trusted` and the `lxc+` binding; `stratum-mgmt` |
| 10250/tcp | kubelet, on every node | the control planes, for `kubectl logs`, `exec` and `top` | `stratum` |
| 2379-2380/tcp | etcd, on control planes | the other control planes | `stratum` |
| 9448/tcp | Stratum operator admission webhook, on control planes | the API server of any control plane | `stratum` |
| 8472/udp, 4240/tcp, ICMP echo | Cilium VXLAN and health checks, on every node | every node | `stratum` |
| 9962/tcp, 9963/tcp, 9964/tcp | Cilium agent, operator and Envoy metrics | a metrics collector outside the cluster, if you run one | `stratum-mgmt` |

The first five rows are the [ports between nodes](#ports-between-nodes), and
the `stratum` zone of the tested configuration admits them from the node
subnet. Nothing in Stratum connects to the Cilium metrics ports. They serve
Prometheus metrics over plain HTTP with no authentication, to any address
that can reach them: `9962/tcp` and `9964/tcp` on every node, and `9963/tcp`
on the node that runs the cilium-operator pod. A collector that runs as a pod
reaches all three from the pod range and needs no rule here.

These are listeners in the host's network namespace: the Cilium pods run with
`hostNetwork: true`, and the API server, kubelet and operator are host
processes or host-network pods. firewalld filters them. A NodePort is
different; see [NodePorts are not closed by firewalld](#nodeports-are-not-closed-by-firewalld).

The steps below admit each group by its source address and close the ports
to every other address, on every interface. Do them on every node. A worker
has no API server, so leave `6443/tcp` out of step 2 there.

1. Apply [a tested firewalld configuration](#a-tested-firewalld-configuration)
   first, on every node. It opens every one of the
   [ports between nodes](#ports-between-nodes), 6443 included, to the node
   subnet, and trusts the pod range. That is what keeps the node IPs, the VIP
   and the pods admitted. Without it, closing 6443 in the next steps cuts the
   workers and the other control planes off.

2. Add a zone for the management network. Replace `192.0.2.0/24` with the
   network you manage the cluster from.

    ```console
    # firewall-cmd --permanent --new-zone=stratum-mgmt

    # firewall-cmd --permanent --zone=stratum-mgmt --add-source=192.0.2.0/24

    # firewall-cmd --permanent --zone=stratum-mgmt --add-port=6443/tcp

    # firewall-cmd --permanent --zone=stratum-mgmt --add-port=9962-9964/tcp

    # firewall-cmd --permanent --zone=stratum-mgmt --add-service=ssh
    ```

    Leave the `9962-9964/tcp` line out when no collector on that network
    scrapes Cilium. As with the `stratum` zone, a connection from the
    management network is matched against this zone only. Add any other port
    you use from that network: a collector that also scrapes the kubelet
    needs `10250/tcp`. Leave `ssh` out if you do not log in from it.

    When the management network is the node subnet, skip this step: the
    `stratum` zone already admits 6443 from it. The metrics ports are then
    closed to it. Opening them in the `stratum` zone opens them to every host
    on the node subnet.

3. Find every zone bound to an interface that admits one of the ports, and
   remove it there. `stratum up` names the ones that admit 6443 on a control
   plane, as
   [When `stratum up` warns about the API server port](#when-stratum-up-warns-about-the-api-server-port)
   describes. It does not look for the other ports. To look yourself:

    ```console
    # firewall-cmd --get-active-zones

    # firewall-cmd --zone=public --list-all
    ```

    Look at the default zone too, and at each zone with an `interfaces` line.
    Such a zone admits 6443 when its `ports` list `6443/tcp` or a range that
    holds it, when its `protocols` list `tcp`, which opens every TCP port,
    when its `services` list `kube-apiserver`, `kube-control-plane` or
    `kube-control-plane-secure`, or when its target is `ACCEPT`. Remove what
    you find, and any of the other ports in the table above, for example:

    ```console
    # firewall-cmd --permanent --zone=public --remove-port=6443/tcp

    # firewall-cmd --permanent --zone=public --remove-service=kube-apiserver

    # firewall-cmd --permanent --zone=public --remove-protocol=tcp
    ```

    Removing a port does not close a zone whose target is `ACCEPT`, which
    admits every port. Move each interface out of such a zone instead, into
    one that does not open these ports, and if the default zone is such a
    zone, set another:

    ```console
    # firewall-cmd --permanent --zone=public --change-interface=<interface>

    # firewall-cmd --set-default-zone=public
    ```

    Leave the `lxc+` binding in `trusted` alone, and the pod range source
    there. Pods reach the API server through them.

    A node that also has an LXC bridge needs one more look. `lxcbr0` matches
    both `lxc+` and `lxcbr+`, and
    [which zone firewalld applies](#when-stratum-up-warns-about-the-api-server-port)
    depends on its version. Where it applies `trusted`, the containers behind
    the bridge reach every listener whatever these steps close, and
    `stratum up` keeps naming `lxcbr0 (zone "trusted")`. On firewalld 2.0 or
    later that happens when the zone that holds `lxcbr+` has a name that sorts
    after `trusted`, such as `work`. Move the binding to a zone whose name
    sorts before it and that does not open these ports:

    ```console
    # firewall-cmd --permanent --zone=public --change-interface=lxcbr+
    ```

    On an earlier firewalld the binding added last applies, and these steps
    do not settle which one that is. Treat the containers behind the bridge
    as able to reach the node's listeners there.

4. Reload, unless the node uses the iptables backend and is running Stratum
   (see [the backend check](#a-tested-firewalld-configuration)):

    ```console
    # firewall-cmd --reload
    ```

    Without the reload, the `--permanent` changes above are not in effect, and
    restarting Stratum does not load them. On the iptables backend they take
    effect when the node next boots: reboot one node at a time, and do step 5
    on each after it is back.

5. Check the result. From a machine on the management network, the API server
   answers on a control plane's node IP and on the VIP. `401 Unauthorized` is
   an answer: the port is open. So does a metrics port you opened.

    ```console
    $ curl -k https://<control-plane-ip>:6443/healthz

    $ curl -k https://<vip>:6443/healthz

    $ curl -s http://<node-ip>:9964/metrics | head -1
    ```

    From a machine on any other network, the same commands fail with
    `No route to host`, which is how firewalld's reject reads. On the control
    plane, `sudo systemctl restart stratum` no longer prints the
    `the API server port 6443/tcp is admitted` line, unless it names an LXC
    bridge as step 3 describes, and `kubectl get nodes` still lists every
    node `Ready`.

How the zones behave:

- firewalld matches a zone bound to a source before a zone bound to an
  interface, as long as every zone keeps the ingress priority of 0 it starts
  with. A connection from the node subnet or the management network is
  judged by its source, whichever interface it arrives on. Every other
  connection falls into the zone of the interface it arrives on, which no
  longer admits these ports.
- The VIP needs no rule of its own. It is one more address on the control
  plane that holds it, and a connection to `<vip>:6443` passes the same zones
  as one to the node IP. Workers and joining control planes reach it from the
  node subnet. kube-vip's ARP announcements are not IP packets, and the zones
  do not filter them. A VIP announced over BGP opens its sessions outward, as
  [Ports between nodes](#ports-between-nodes) says.
- Every host on the node subnet can still reach the API server and the other
  ports between nodes, because the nodes themselves must. If machines that
  are not nodes share that subnet, replace the subnet source of the `stratum`
  zone with one source for each node address.
- If the nodes are on more than one subnet, add each subnet as a source of
  the `stratum` zone.
- The zones match on source address only. Where another network can send
  packets with a source address from the management network, the node subnet
  or the pod range, filter those at the network firewall as well.
- The steps do not limit ICMP echo. A zone with the default target answers
  it from any address, the interface's own zone included, so a node still
  answers ping from every network. To stop that, add
  `--add-icmp-block=echo-request` to the interface's zone. The `stratum` zone
  must keep answering it, for Cilium's health checks.
- `10250/tcp`, `2379-2380/tcp` and `9448/tcp` are closed to the management
  network unless you open them in `stratum-mgmt`, and the metrics ports are
  closed to the node subnet.

!!! note "What is checked"
    Stratum's integration suite applies these zones to a single control
    plane with a VIP, with one interface on the node subnet, one on a
    management network and one on a third network. It checks that a machine
    on the node subnet reaches the API server on the node IP and on the VIP,
    the kubelet and the admission webhook; that the management network
    reaches the API server and the metrics ports but not `10250/tcp` or
    `9448/tcp`; that the third network reaches none of them; and that
    `stratum up` stops naming the extra interfaces once the zones are
    applied. It does not cover a multi-node cluster, a VIP announced over
    BGP, or the iptables backend.

#### NodePorts are not closed by firewalld

Cilium replaces kube-proxy (`kube-proxy-replacement: "true"`) and answers a
NodePort in the eBPF program attached to the node's interfaces, before the
packet reaches netfilter. A firewalld zone therefore does not close a
NodePort, and no `--remove-port` takes the dashboard's `30443/tcp` off an
interface. This applies to every NodePort and LoadBalancer Service, not only
the dashboard.

To take the dashboard off the node addresses, set its NodePort to `0` in
`/etc/stratum/config.yaml` on every control plane, and restart Stratum on
each with `sudo systemctl restart stratum`:

```yaml
spec:
  dashboard:
    nodePort: 0
```

The dashboard is then served on a ClusterIP only. Reach it with a
port-forward, which travels through the API server and so through the zones
above. See [Without a NodePort](../cluster-admin/index.md#without-a-nodeport).

For other NodePorts, filter the port in a network firewall or security group
in front of the nodes, or keep Cilium off the interface: with an explicit
`spec.network.cilium.devices` list, NodePorts answer only on the listed
interfaces. See [Cilium settings](../networking-storage/index.md#cilium-settings).

### Troubleshooting: `no route to host` to port 6443

firewalld rejects a packet with an ICMP "administratively prohibited" reply,
which Go reports as `connect: no route to host`. When a pod logs
`dial tcp 10.96.0.1:443: connect: no route to host`, check the host firewall
before the routes.

A join retries an unreachable control plane for up to two minutes. When the
last attempt failed with `no route to host`, it stops with:

```text
... dial tcp <control-plane-ip>:6443: connect: no route to host (control plane still unreachable after 2m0s, <n> attempts); a firewall on the control plane or between the nodes may be blocking 6443/tcp, or the control plane is down: open the ports between nodes on both nodes ("Ports between nodes" in the Stratum installation docs), then run the join again
```

A firewall that drops packets instead of rejecting them, such as the `drop`
zone, makes the connection time out before it is set up. The join gives the
same hint then, after a timeout error instead of `no route to host`. A
timeout after the connection is set up gets no hint: that is a control plane
slow to answer. `stratum up` on the control plane also warns about closed
ports; see
[When `stratum up` warns about the ports between nodes](#when-stratum-up-warns-about-the-ports-between-nodes).

To see what firewalld rejects, log denied packets on the receiving node and
read the kernel log. Changing the setting reloads firewalld, so use these
commands only on the nftables backend while Stratum runs (see
[the backend check](#a-tested-firewalld-configuration)):

```bash
sudo firewall-cmd --set-log-denied=all
sudo journalctl -k | grep _REJECT
sudo firewall-cmd --set-log-denied=off
```

On the iptables backend, do not change the setting on a running node. Read
what is already logged instead:

```bash
sudo firewall-cmd --get-log-denied
sudo journalctl -k | grep _REJECT
```

If the first command prints `off`, firewalld logs no rejects, and the kernel
log shows none.

An entry such as `filter_IN_public_REJECT ... DPT=6443` names the zone that
rejected the packet and the port it was for.

## Topologies

**Node (default).**

```bash
sudo /usr/local/bin/stratum up
```

One node that is both control plane and workload host. The control plane runs
as kubelet-managed static pods, and the node is registered and schedulable. Use
it for a single-node cluster or a hyperconverged deployment. For a dedicated
control-plane machine, taint the node after it registers:

```bash
kubectl taint nodes <node> node-role.kubernetes.io/control-plane:NoSchedule
```

To add more control planes, see [High availability](../cluster-admin/high-availability.md).

**Worker (workload-only).**

```bash
sudo /usr/local/bin/stratum up --worker --server https://<endpoint>:6443 \
  --token <token> --discovery-token-ca-cert-hash sha256:<pin>
```

Run `stratum token create` on a control plane to print this command. It puts
the cluster's virtual IP (VIP) after `--server` when one is configured, and
otherwise the address of the control plane you run it on. With a VIP, the
worker still reaches the API server when that control plane fails; see
[High availability](../cluster-admin/high-availability.md#set-the-vip).
`stratum token create` refuses, rather than prints, a VIP or control-plane
address that another host cannot dial: a loopback, all-zeros or multicast
address, the broadcast address (`255.255.255.255`), a value that is not an IP
address, or a link-local address, which is not routed beyond its own network
link. To name another endpoint, such as a load balancer, run
`stratum token create --server https://<endpoint>:6443`. The command prints the
URL you give with `--server` as it is, without checking it.

On a cluster with a non-default pod CIDR, service CIDR or cluster domain,
`stratum token create` adds `--pod-cidr`, `--service-cidr` or
`--cluster-domain` to the command. Run the command it prints as it is.

`stratum token create` and `stratum token list` act as the person who runs
them. They take the kubeconfig from `--kubeconfig`, else `KUBECONFIG`, else
`~/.kube/config`. With none of those, they use the control plane's
`/var/lib/stratum/kubeconfig/admin.conf`. The API server checks the request
against the role of the user in that kubeconfig. A join token is a Secret in
`kube-system`, so `stratum:operator-l2` and `stratum:viewer` cannot mint or
list tokens: bind the person to `cluster-admin`; see
[User roles](../cluster-admin/hardening.md#user-roles). `stratum token create`
refuses a kubeconfig for another cluster, because it publishes this control
plane's CA and certificates into the cluster the kubeconfig names. If RBAC
itself is broken, run it as root with
`--kubeconfig /var/lib/stratum/kubeconfig/super-admin.conf`.

Run `stratum token create` as root on a control plane. It reads this node's
state, and checks the kubeconfig against this node's own cluster through the
node's admin kubeconfig. The kubeconfig decides only whose role the API server
checks. `sudo` resets the environment, so name your own kubeconfig:

```console
$ sudo /usr/local/bin/stratum token create --kubeconfig ~/.kube/config
```

A worker reads only its node IP, `spec.selinux` and `spec.node` from
`/etc/stratum/config.yaml`. Do not copy a control plane's file to a worker; see
[On a worker](configuration.md#on-a-worker).

### If a worker's certificate request stays pending

The worker's kubelet asks for its client certificate with the join token. The
Stratum operator approves the request only when no other node holds that node
name. A name stays claimed after its Node or certificate signing request (CSR)
is deleted, so a token cannot obtain a second certificate for a name that was
already used.

While the request waits, the joining worker prints the request's name, the
node name, and its own description of why the request waits and what to do. It
does not print the text recorded on the request. A first join prints this in
the terminal that runs `stratum up`; after a reboot the worker runs as the
`stratum` unit, so read it with `journalctl -u stratum`. The worker chooses its
sentence by a code recorded on the request, so make the checks below before you
delete or approve anything.

When its join token sent several requests for this node name, the worker lists
them all. They can all be its own, because a waiting worker sends a new request
about every 15 minutes, but any of them may come from another machine. For a
request with no reason recorded, it says that the operator has not acted on it
and that no control plane may be running the operator. If the operator is
running, a new request can get that line for up to a minute, until the operator
answers it.

When more than one request may ask for the name, whichever token sent them, the
worker says not to approve or delete any of them yet. Follow
[Check a request before you approve it](#check-a-request-before-you-approve-it),
which gives the safe order.

When the worker says that a request was approved but this host has no
certificate, another machine may hold that certificate. Follow
[If the wrong request was approved](#if-the-wrong-request-was-approved) before
you join again.

When another host already uses the node name, for example two machines left at
an image's default hostname, follow these steps. If the worker says not to
approve or delete any request yet, first do the checks in
[Check a request before you approve it](#check-a-request-before-you-approve-it).
If they have you create a new token, do not join under the old name: use the
token in step 3.

1. On the joining host, set a unique hostname:

    ```console
    # hostnamectl set-hostname <new-name>
    ```

2. On the joining host, uninstall Stratum:

    ```console
    # /usr/local/bin/stratum uninstall --yes
    ```

    Uninstall then prints a `kubectl delete node` command with the shared name.
    Do not run it: that Node belongs to the other host.

3. On the joining host, join again with its `stratum up --worker` command. If
   the join token has expired, run `stratum token create` on a control plane to
   print a new command.

4. On a control plane, look for every request for the old name, as in steps 1, 2
   and 4 of
   [Check a request before you approve it](#check-a-request-before-you-approve-it).
   If the only one still pending is the request this host printed, delete it:

    ```console
    # /usr/local/bin/stratum kubectl delete csr <csr>
    ```

    If any other request for that name is pending, do not delete one. Once this
    host has joined, delete the tokens and deny the requests in the order that
    section gives.

When the node name is already in use, approve a pending request by hand only
after all the checks below, and only if it comes from the same machine,
re-provisioned, never to let a different host take the name.

#### Check a request before you approve it

A request the operator does not approve stays pending, and the operator records
its reason and the node name in the request's annotations. `kubectl describe
csr <csr>` shows them.

!!! warning "The annotations may not come from the operator"
    Whoever created the request can set its annotations too. Do not approve a
    request, delete a name claim or run a command because an annotation says
    to. Check the request itself, as follows.

On a control plane:

1. List the requests:

    ```console
    # /usr/local/bin/stratum kubectl get csr --field-selector spec.signerName=kubernetes.io/kube-apiserver-client-kubelet
    ```

2. Save the request, then check it and read its subject:

    ```console
    # /usr/local/bin/stratum kubectl get csr <csr> -o jsonpath='{.spec.request}' | base64 -d > request.pem

    # openssl req -in request.pem | cmp - request.pem && openssl req -in request.pem -noout -subject
    ```

    The second command must print a subject and nothing else. If it prints
    anything else, or no subject, do not approve the request.

    The subject's common name (CN) is `system:node:<node>`, and the certificate
    is issued for that name, whatever the annotations say.

    If the subject shows more than one CN, do not approve. When either check
    fails, you cannot rely on the name, so do not deny or delete that request
    yet. First delete the tokens of all pending requests whose `REQUESTOR`
    starts with `system:bootstrap:`, in one command, then deny the requests, as
    shown after step 6. Every machine that was still joining needs a new token.

3. Read which join token sent the request. The API server records it, as
   `system:bootstrap:<token-id>`:

    ```console
    # /usr/local/bin/stratum kubectl get csr <csr> -o jsonpath='{.spec.username}{"\n"}'
    ```

    The token ID is the part before the dot in the `--token` value you gave the
    machine. A match shows that the sender holds that token, not which machine
    it is.

4. Look for another request for the same node name, whichever token sent it.
   Repeat step 2 for every other request in the list whose `REQUESTOR` starts
   with `system:bootstrap:` and whose `CONDITION` is not `Denied`. An approved
   request for the name means the name is already in use.

5. See whether the name is already in use, as a registered Node or as a name
   claim:

    ```console
    # /usr/local/bin/stratum kubectl get nodes -o wide

    # /usr/local/bin/stratum kubectl -n kube-system get configmaps -l stratum.ciq.com/node-client-claim=true -o custom-columns=CLAIM:.metadata.name,NODE:.data.nodeName,OWNER:.data.csrName
    ```

    A match in either list means the name is already in use: the request can be
    approved only if it comes from the same machine, re-provisioned, which you
    confirm in step 6. The operator records the claims, so a name without one
    may still have been used before, for example with `spec.operator: false` or
    before the cluster ran a release that records claims.

6. Confirm with whoever runs the intended machine that it is joining under this
   name now, and ask whether the name was used before. If it was, or step 4
   or 5 shows the name is in use, also confirm that it is the same machine,
   re-provisioned.

If another pending request asks for the same node name, more than one machine
was given the token, or you cannot tell which machine sent the request, do not
approve any request for that name, and do not delete one. A waiting worker sends
a new request about every 15 minutes, so several requests from one token can all
be its own, and only the newest can still work. The requests do not show which
machine sent them, so start over with a new token in that case too.

First finish the checks on the name and the machine, steps 5 and 6, because you
have 15 minutes to approve the new request. Then delete the tokens of all
pending requests for the name in one command, before you deny any of them: once
only one request is left, the operator can approve it by itself. If one of those
tokens also sent a pending request for another name, delete the tokens of all
pending requests instead, as in step 2.

```console
# /usr/local/bin/stratum kubectl -n kube-system delete secret bootstrap-token-<token-id> bootstrap-token-<other-token-id>
```

If the command fails for any token, delete that token at once. Then list the
requests and check that none for the name is `Approved`. If one is, see
[If the wrong request was approved](#if-the-wrong-request-was-approved).

Then deny any that stay pending. On the intended machine, stop the `stratum up`
that is still waiting, with Ctrl-C or, when it runs as the unit,
`systemctl stop stratum`. Run `stratum token create` on a control plane, and
join only that machine with the new token. Its new request then carries the new
token ID. If that request stays pending, check it from step 1 and approve it
within 15 minutes of the join: a machine that waits longer sends another
request.

When the checks pass, repeat steps 1 and 4 just before you approve. If another
request for the name has arrived, approve none and start over as above.

If the name was never used, approve the request:

```console
# /usr/local/bin/stratum kubectl certificate approve <csr>
```

When the name is in use or was used before, follow
[Reusing a node name](configuration.md#reusing-a-node-name) instead, which also
covers the old node's credential and the name claim.

If a request you do not expect is not the only one pending for its name, or its
token sent other pending requests, start over as above. If it is the only one,
delete its token, then deny it:

```console
# /usr/local/bin/stratum kubectl -n kube-system delete secret bootstrap-token-<token-id>

# /usr/local/bin/stratum kubectl certificate deny <csr>
```

The operator denies a request whose join token has expired or been deleted.
Rejoin that machine with a new token. A rebuilt machine whose old Node is still
registered is held once you approve its request, and takes no new workloads
until you release it; see
[A reinstalled worker is held when it rejoins](configuration.md#a-reinstalled-worker-is-held-when-it-rejoins).

#### If the wrong request was approved

An approved request gives its sender a certificate for that node name. The
certificate cannot be revoked: denying or deleting the request, or deleting the
token or the Node, does not withdraw it. Unless you have confirmed that the
intended machine joined with that request, treat the certificate as held by
another host.

First, whether or not you control that host, delete the join token that sent the
request. While the token is valid, whoever holds it can get another machine
approved under any unused node name. Read the token ID from the request, as in
step 3 of
[Check a request before you approve it](#check-a-request-before-you-approve-it).
If other requests whose `REQUESTOR` starts with `system:bootstrap:` are pending,
delete their tokens in the same command: once only one request for a name is
left, the operator can approve it by itself. Then confirm that the tokens are
gone:

```console
# /usr/local/bin/stratum kubectl -n kube-system delete secret bootstrap-token-<token-id> bootstrap-token-<other-token-id>

# /usr/local/bin/stratum kubectl -n kube-system get secret bootstrap-token-<token-id> bootstrap-token-<other-token-id>
```

The second command must answer `NotFound` for every token. If it lists one,
delete that token at once. Then deny any request that stays pending. Deleting a
token stops new requests from that token. It does not withdraw a certificate
already issued.

Kubernetes deletes signed requests after about an hour. If the request is
already gone, list the live tokens with `/usr/local/bin/stratum token list`, and
delete every token you cannot rule out, in the same command as the tokens of the
pending requests. Nodes that have already joined are not affected; a join still
in progress needs a new token.

The same token may have had other names approved. List the requests again, and
read the node name of every approved one that this token sent from the
certificate it was issued:

```console
# /usr/local/bin/stratum kubectl get csr <csr> -o jsonpath='{.status.certificate}' | base64 -d | openssl x509 -noout -subject
```

Then compare the registered Nodes and the name claims with the machines you
know, as in step 5 of the same checks, and confirm each claimed name against
when that machine actually joined. Treat the certificate for any name you do not
recognize in the same way.

If you control that host:

1. On that host, run `/usr/local/bin/stratum uninstall --yes`, which deletes its
   certificate and key. Check that it finishes without an error. If it refuses
   or fails, the key may still be on the host: fix what it names and run it
   again until it succeeds; see [Uninstall](#uninstall).
2. On a control plane, delete the Node if that host registered one. Leave the
   name claim in place, so that the operator does not approve another request
   for the name without you:

    ```console
    # /usr/local/bin/stratum kubectl delete node <node>
    ```

3. Join the intended machine under a different hostname: stop the `stratum up`
   that is still waiting, set the hostname, uninstall Stratum, then join with a
   new token from `stratum token create`, not the one you deleted.

If you do not control the host, or its key may have been copied, these steps do
not end its access. Its certificate keeps working until it expires or a cluster
CA rotation completes `finalize`, and while its holder can reach the API server
it can renew the certificate, including under the new CA. Disconnect the host
from the network, and do not rely on a CA rotation alone. Before you start a
rotation, keep every copy of the key away from the API server, until the
certificate expires or `finalize` completes. If you cannot, treat the cluster as
compromised.

## If `stratum up` fails

When `stratum up` stops with an error, or a node does not register, collect
the following from the node before you change anything, and attach it to your
report:

1. Save the output of `stratum up`. When the node runs under systemd, save its
   journal instead:

    ```console
    # journalctl -u stratum --no-pager > stratum-journal.txt
    ```

2. Record the version and the host's name:

    ```console
    # /usr/local/bin/stratum version

    # hostname
    ```

3. On a control plane, list the nodes the cluster knows, when the API server
   answers:

    ```console
    # /usr/local/bin/stratum kubectl get nodes -o wide
    ```

4. Copy the supervised components' logs from `/var/lib/stratum/log/`:
   `kubelet.log`, `containerd.log` and, on a control plane, `operator.log`. A
   node that does not register usually says why in `kubelet.log`.

[Logs](../cluster-admin/index.md#logs) lists where the other logs are.

## Reboot persistence

On a systemd host, `stratum up` installs and enables
`/etc/systemd/system/stratum.service` every time it starts. After a reboot,
systemd runs `stratum up` again and the node rejoins the cluster without anyone
logging in. The unit runs `stratum up --config <path>` on a control plane and
`stratum up --worker` on a worker, never the join flags.
[The systemd unit](configuration.md#the-systemd-unit) covers the unit's
environment file, a masked unit and how to keep a node from starting at boot.

## Uninstall

`stratum uninstall` removes Stratum from one node. Without `--yes` it lists what
it would stop and delete, and changes nothing:

```bash
sudo /usr/local/bin/stratum uninstall          # shows what it would stop and delete
sudo /usr/local/bin/stratum uninstall --yes    # does it
```

!!! warning "Uninstall deletes the node's etcd data and cluster state"
    `--yes` stops every container Stratum runs on the node and deletes `/var/lib/stratum`,
    which holds the node's etcd data, certificates and keys. It cannot be
    undone. On a single-node cluster, take a snapshot first; see
    [Snapshot & Restore](../cluster-admin/snapshot-restore.md).

Before you uninstall a node that belongs to a larger cluster:

- Drain it from a control plane, so its pods move and their disruption budgets
  hold: `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`.
- For a control plane, remove its Node and its etcd member from a remaining
  control plane; see [Removing a member](../cluster-admin/high-availability.md#removing-a-member).
  The operator removes a worker's Node about 2 minutes after the worker is
  gone. Without an operator, run `kubectl delete node <node>` yourself.

Uninstall checks the node before it changes anything and refuses while another
maintenance operation runs. If a step fails, it carries on, names the failure
and exits nonzero; run it again to finish.

Uninstall also refuses in a private PID namespace, such as a container started
without `--pid=host`: there it cannot see whether another kubelet or container
runtime on the host shares what it would remove. Run it on the host. If you
have checked the host yourself, add `--assume-no-foreign-runtimes`; `--yes`
and `--force` do not imply it. While another kubelet or container runtime runs,
such as RKE2 or k3s, uninstall keeps `/etc/cni/net.d`, says so and exits
nonzero.

If `stratum uninstall --yes` still cannot finish, clean up by hand:

1. Stop the node and keep it from starting at boot:

    ```bash
    sudo systemctl disable --now stratum
    ```

2. Reboot the node. A reboot clears the network namespaces, Cilium's links,
   rules and BPF pins, and the pod cgroups that Stratum's containers left.
3. Run `sudo /usr/local/bin/stratum uninstall --yes` again, and run any `firewall-cmd` or
   `firewall-offline-cmd` command it prints.
4. If it still fails, remove the firewalld bindings and delete what uninstall
   deletes, then reload systemd. On a host running firewalld, check which zone
   holds each pod binding:

    ```bash
    sudo firewall-cmd --get-zone-of-interface=lxc+
    sudo firewall-cmd --get-zone-of-interface=lxcbr+
    ```

    Remove each binding you did not make yourself, in both the runtime and the
    permanent configuration:

    ```bash
    sudo firewall-cmd --zone=<zone> --remove-interface=<pattern>
    sudo firewall-cmd --permanent --zone=<zone> --remove-interface=<pattern>
    ```

    On an SELinux host, remove Stratum's file contexts next, before you delete
    `/var/lib/stratum`, which holds `selinux-contexts`, the record
    of the contexts Stratum registered. Print the record and the local
    customizations:

    ```bash
    sudo cat /var/lib/stratum/selinux-contexts
    sudo semanage fcontext -l -C
    ```

    Delete each file context, then each equivalence, that the record lists and
    `semanage` still shows exactly as recorded, as
    [Opting out](configuration.md#opting-out) shows. Skip the lines that start
    with `policy`. Leave a context that differs from the record, and any the
    record does not list: Stratum does not own them. Then relabel the binary,
    which stays:

    ```bash
    sudo restorecon /usr/local/bin/stratum
    ```

    Then delete the files. Uninstall leaves `/usr/local/bin/stratum` in place.
    Leave `/opt/local-path-provisioner` alone if it holds volume data.

    ```bash
    sudo rm -rf /var/lib/stratum /etc/stratum /run/stratum /var/log/stratum /var/lib/stratum-helm /etc/cni/net.d /etc/containerd/certs.d
    sudo rm -f /etc/systemd/system/stratum.service /etc/containerd/conf.d/stratum-registry.toml /etc/sysctl.d/99-stratum*.conf /etc/modules-load.d/k8s.conf /usr/local/bin/stratum.bak-*
    sudo systemctl daemon-reload
    ```
