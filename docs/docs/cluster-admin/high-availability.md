---
description: "Three controllers behind a VIP, and managing etcd membership."
---

# High Availability

A highly available (HA) Stratum cluster runs three controllers. Each controller
runs the Kubernetes control plane and one member of the etcd cluster.
kube-vip, a static pod on each controller, holds a *[virtual IP (VIP)](../appendices/glossary.md)* on one
controller at a time and moves it to another when that controller fails.
Workers and `kubectl` reach the API server at the VIP. This page sets the VIP,
joins controllers, moves an existing single-controller cluster onto a VIP,
removes an etcd member, and recovers an interrupted join.

## Requirements

- **Three controllers.** etcd needs a majority of its members to serve reads
  and writes. Two members tolerate no failures: losing either one loses
  quorum, and the cluster stops accepting writes. Go from one controller to
  three.
- A free address for the VIP. With the default ARP mode, the address must be
  on the same L2 segment as the controllers. On a routed network, kube-vip
  announces it over BGP instead: see
  [Announce the VIP over BGP](#announce-the-vip-over-bgp).
- The controllers can reach each other on ports 6443 and 2379-2380. See
  [Ports between nodes](../installation/index.md#ports-between-nodes).
  `stratum up` warns on each controller whose firewalld does not admit them.
  A join that gets `no route to host` from the control plane says a firewall
  may be blocking the port it dialed.

## Set the VIP

Set the VIP in `/etc/stratum/config.yaml` on the first controller, before it
starts:

```yaml
spec:
  vip:
    address: 192.168.1.10
```

| Field | Default | Meaning |
|---|---|---|
| `address` | none | the VIP |
| `interface` | the interface that holds the node's default route | the interface kube-vip announces the VIP on, in ARP mode |
| `bgp` | none (ARP) | this controller's BGP peering, to announce the VIP over BGP instead of ARP: see [Announce the VIP over BGP](#announce-the-vip-over-bgp) |

Every kubeconfig Stratum writes targets the VIP, so losing a controller does
not change the address any client uses. `stratum token create` puts the VIP in
the join commands it prints, after `--server` for a worker and after `--join`
for a controller. A node joined with the printed command still reaches the API
server when the controller that minted its token fails.

If the controller is already running without a VIP, follow
[If a controller was already running standalone](#if-a-controller-was-already-running-standalone)
instead.

## Announce the VIP over BGP

When the controllers do not share an L2 segment, for example one controller
per rack, ARP cannot move the VIP between them. Give each controller a
`spec.vip.bgp` block instead, naming the routers it peers with:

```yaml
spec:
  vip:
    address: 10.0.0.20
    bgp:
      localASN: 64512
      holdTime: 9
      keepaliveTime: 3
      peers:
        - address: 10.0.1.1
          asn: 64500
```

| Field | Default | Meaning |
|---|---|---|
| `localASN` | required | this controller's AS number, 1-4294967295 |
| `peers` | required | 1 to 8 routers this controller opens a session to |
| `peers[].address` | required | the router's IPv4 address |
| `peers[].asn` | required | the router's AS number |
| `peers[].port` | `179` | the router's BGP port |
| `peers[].multihop` | `false` | the router is not directly connected |
| `routerID` | the node IP | this controller's BGP router ID, an IPv4 address unique among the controllers; required on a controller whose node IP is IPv6, which `stratum up` and the join refuse without it |
| `sourceAddress` | kube-vip's choice | the local IPv4 address the sessions are opened from |
| `holdTime` | `30` | seconds without a keepalive before a router drops the session and its routes |
| `keepaliveTime` | `10` | seconds between keepalives; less than `holdTime` |

How it behaves:

- **Only the lease holder announces.** kube-vip's leader election picks one
  controller; that controller binds the VIP on `lo` and announces it as a /32.
  The others keep their sessions up and announce nothing. There is no ECMP.
- **Failover** takes the lease duration (15 seconds) plus the routers'
  convergence. A holder that fails without closing its sessions leaves its
  route until the routers' hold timer expires, so set a short `holdTime`,
  such as 9 with `keepaliveTime` 3.
- **Peering is per controller.** Each controller has its own block, since
  controllers in different racks peer with different routers. Every router
  must accept a session from each controller it peers with, and accept the
  VIP's /32 (an eBGP import policy on most routers).
- **Sessions are outbound** from each controller to its peers on TCP 179, or
  the peer's `port`; kube-vip does not listen.
- **IPv4 only.** The VIP, the peers, `routerID` and `sourceAddress` are IPv4.
  `interface` must be unset or `lo`: the VIP is always bound to `lo`.
- **Changing the block** restarts kube-vip on that controller only, the next
  time Stratum starts there. Change the lease holder last; while it restarts
  the VIP moves to another controller.
- **Cilium's BGP control plane** (`spec.network.cilium.bgpControlPlane`) opens
  its own sessions. Two sessions from the same address to the same router
  collide: peer Cilium with other routers, or set `sourceAddress` to a
  different local address.

`bgp: true` with no block, which earlier releases accepted, never announced
the VIP: kube-vip had no peers. Stratum now refuses it at load, and
`stratum upgrade` refuses to upgrade a controller whose config still has it.
The running release refuses the block in turn, so do not write the block
first: remove `bgp: true` (both releases load the config without it), upgrade,
then add the block and restart the controller.

## Growing to three controllers

Join each new controller from a running one. Mint a new control-plane token
for each join.

!!! warning "Join controllers one at a time, or the join loses quorum"
    Start the next controller's join only after the previous one is `Ready`
    in `kubectl get nodes`. Adding a member takes etcd from one voter to two
    before the new member starts. Until it starts, the cluster cannot serve
    quorum reads or writes, including the API server's. A second join started
    alongside the first, for example from automation that joins every
    controller in parallel, refuses, most often with
    `HA join: cannot reach etcd at <ip>: context deadline exceeded`. The
    refusal adds no member, so re-run the same join command once the first
    controller is `Ready`.

1. On a running controller, mint a control-plane token:

    ```console
    # /usr/local/bin/stratum token create --control-plane
    ```

    The command prints the controller join command with the token and the CA
    pin. It writes the *certificate key*, the secret that lets a joining
    controller decrypt the shared CA material, to a `0600` file, and prints
    the file's path rather than the key.

2. Copy the certificate key file to the joining controller, for example with
   `scp`.

3. On the joining controller, run the printed join command, with the path of
   the copied key file:

    ```console
    # /usr/local/bin/stratum up --join https://<vip>:6443 \
      --token <token> \
      --discovery-token-ca-cert-hash sha256:<pin> \
      --certificate-key-file <path-to-copied-key-file>
    ```

    The joining controller downloads the shared CA material over an encrypted
    channel, generates its own certificates, and joins etcd as a learner, a
    member with no vote. Once its etcd has caught up, the controller promotes
    it to a voter. Until then the cluster's quorum does not count it, so the
    existing controllers keep serving while it starts.

4. Check that the new controller is `Ready`:

    ```console
    $ kubectl get nodes
    ```

5. Repeat steps 1 to 4 for the third controller. etcd accepts one learner at
    a time. A join started while the previous controller is still a learner
    retries for up to 90 seconds, then stops without adding anything; re-run
    it once the previous controller is `Ready`.

A control-plane token can read the shared CA material, so it prints only the
controller join command. Join workers with a separate token from
`stratum token create`.

A joining controller takes the cluster's VIP from the shared certificates, so
it needs no `spec.vip` of its own. It puts the VIP in its apiserver certificate
and starts kube-vip, so it can take over the VIP when the controller that holds
it goes away. The shared certificates carry only the VIP's address. If kube-vip
should announce the VIP on a different interface on this controller, set
`spec.vip.interface`. On a cluster that announces the VIP over BGP, give the
joining controller its own `spec.vip.bgp` block, with its own peers: the join
refuses a controller whose `spec.vip` would announce the VIP differently from
the cluster, before any certificate is issued or etcd is touched.

The join reaches etcd directly, at the existing controllers' own addresses,
not through the VIP. `token create --control-plane` publishes those addresses
with the shared certificates, and the joining controller adds itself through
whichever one answers.

### Join tokens and the shared certs

The shared CA material lives in the `stratum-certs` Secret in `kube-system`,
encrypted. Only a token in the control-plane bootstrap group can read it. On a
cluster upgraded from an earlier release, see
[HA join tokens and the shared certs](../appendices/upgrade-reference.md#ha-join-tokens-and-the-shared-certs).

A control-plane token has the same default 24-hour lifetime as a worker token.
`--ttl` sets a different lifetime, and `--ttl 0` mints a token that does not
expire. Every control-plane token owns `stratum-certs`, so Kubernetes deletes
the Secret once the last of those tokens expires or is deleted.
`stratum token list` shows the tokens that are still live.

Each `token create --control-plane` adds its own entry to `stratum-certs`,
encrypted under its own certificate key. Earlier join commands keep working
for a controller that joins with this release. A controller running an earlier
release reads only the newest entry, so it can join only with the most
recently minted command.

Each mint also removes the entries of join commands whose token has expired or
been deleted. The operator does the same on each pass unless it is turned off
(`spec.operator: false`). `stratum-certs` holds a few dozen pending
control-plane join commands at most. A mint past that limit is refused before
it writes `stratum-certs`. The refusal names the live token IDs, and the mint
revokes the token it created. To make room, do one of these:

- Delete the tokens you no longer need, then mint again:

    ```console
    $ kubectl -n kube-system delete secret bootstrap-token-<id>
    ```

- Retire every pending control-plane join command at once with
  `sudo /usr/local/bin/stratum certs rotate --rekey-shared --yes`.

`stratum certs rotate --rekey-shared --yes` re-encrypts the shared material
under a fresh certificate key, without issuing a token or rotating the CA. No
earlier certificate key decrypts it afterwards, so every pending control-plane
join command stops working. It writes the new key to a file. `stratum certs
check` shows how long the current key has been in place. On a cluster built
by an early release, `stratum-certs` can have no owner, so Kubernetes never
deletes it. Re-key it when you no longer trust the key that was in place.

### After a CA rotation or migration

A `certs rotate-ca --cluster` run re-encrypts the shared material under a fresh
key and retires every pending control-plane join command. So does a
`certs migrate-etcd-ca --cluster` or `certs migrate-kubelet-client-ca --cluster`
run on a cluster with more than one controller. A join command minted before
such a run fails with `decrypt shared certs (wrong certificate-key?)` before it
adds the node to etcd. Mint a new one once the run has completed.

Every `stratum token create`, for a worker or with `--control-plane`, refuses
while one of these runs is in progress, and while a `rotate-ca --cluster`
rotation is unfinished. Finish the run, then mint the token.

### If the join refuses

A join with `spec.vip` checks the VIP before it adds itself to etcd. Something
at the VIP on port 6443 must present a certificate from this cluster's CA that
covers the VIP, and the VIP must not be a node's own address. The node-address
check covers both address families. It reads the existing controllers' Node
records through the join server. If the VIP fails, the join names the VIP it
checked and adds nothing to etcd.

After the join adds itself to etcd, it waits up to 30 seconds for an existing
controller to connect to its etcd peer port, 2380. etcd makes every member
connect to a new member at once, so no connection means the existing
controllers cannot reach the joining node. Its member would stay a learner,
and no other controller could join. The join removes the member again and
stops.

What to do depends on the refusal:

- `cannot check whether VIP <vip> is a controller's node address`: the join
  could not read the controller Node records, or a controller has not
  registered its Node yet. Restore API access, or wait for that controller to
  register, then re-run the join.
- `the VIP <vip> does not answer as this cluster's apiserver`: if
  `spec.vip.address` in the joining node's config is wrong, set it to the
  cluster's VIP, the address the other controllers' kubeconfigs target. If it
  is right, bring the VIP up on the existing controllers first. The refusal
  lists the steps, which are steps 1 to 3 of
  [If a controller was already running standalone](#if-a-controller-was-already-running-standalone).
  Then re-run the join.
- `cannot check that the VIP <vip> serves this cluster`: the check never
  reached the VIP, because the join could not read a cluster CA from the
  kubeconfigs under `/var/lib/stratum/kubeconfig`. The problem is on the
  joining node, not with the address. Leave `spec.vip.address` as it is, fix
  what the refusal reports for each of those files, and re-run the join.
- `spec.vip.address <vip> is an existing controller's node address, not a VIP`,
  or `this node's own address`: the address is a node's own, for example the
  host copied from the `--join` URL. Set `spec.vip.address` to the cluster's
  VIP and re-run the join.
- `a client certificate issued to a join token holds this node's name`: a
  worker joined under this name, or someone used a join token to ask for its
  certificate. Whoever has that certificate can act as this node, so the join
  adds nothing to etcd. See
  [If a join token holds the node name](#if-a-join-token-holds-the-node-name).
- `reserve the node name <name>`: the join could not record its name through
  the join server. Restore API access and re-run the join.
- `the join command was minted by a stratum release that predates the
  member-add fence grant`: run `sudo /usr/local/bin/stratum token create --control-plane` on
  a controller that runs this release, and re-run the join with the new
  command.
- `no other control plane connected to this node's etcd peer URL <url>`:
  usually a firewall blocks port 2380 between the controllers. The refusal
  says when firewalld is running on the joining node. Open 2379-2380/tcp to
  the other controllers in the joining node's firewall and in any network
  firewall between them, then re-run the join. See
  [Ports between nodes](../installation/index.md#ports-between-nodes). Do not
  stop firewalld to get past it. If the ports are open, check that `<url>` is
  on an address the other controllers can reach. On a node with several
  network interfaces, set `spec.network.nodeIP` to that address, as
  [Node IP](../installation/configuration.md#node-ip) describes.

A joined controller whose etcd member is still a learner after 5 minutes
prints `this node's etcd member is still a learner after 5m0s`. The usual cause
is the same blocked port, for example when only some controllers reach the new
one. Open the ports the warning names. The learner catches up without a new
join.

Mint join commands on a controller that runs this release. A join command
minted by an earlier release carries no VIP. A controller that joins with it
serves an apiserver certificate without the VIP, unless its own `spec.vip`
names it.

### If a join token holds the node name

A joining controller reserves its node name in the cluster, so that no join
token gets a certificate for it. A name stays taken after its Node is deleted;
see [Reusing a node name](../installation/configuration.md#reusing-a-node-name).

The refusal names the certificate request and the claim that hold the name. If
no machine of yours ever joined under it, treat the join token as stolen.
[Delete the token that sent the request](../installation/index.md#if-a-workers-certificate-request-stays-pending)
and find out who had it. Do not use the name again: nothing you delete in the
cluster stops a certificate from working, and whoever has it can renew it.

Give the new controller another name when you can: set the hostname with
`hostnamectl set-hostname <new-name>`, run
`sudo /usr/local/bin/stratum uninstall --yes`, and join again.

Use the same name only if its certificate was on a machine of yours that you have
since wiped or uninstalled, such as a worker you turn into a controller. Free
the name on an existing controller with the commands the refusal prints, and
re-run the join:

```console
# /usr/local/bin/stratum kubectl delete csr <csr> --ignore-not-found

# /usr/local/bin/stratum kubectl delete node <name> --ignore-not-found

# /usr/local/bin/stratum kubectl -n kube-system delete configmap <claim> --ignore-not-found
```

A controller that joined under such a name before Stratum checked for it keeps
running. The operator logs
`WARN: node <name> is a control plane, but a client certificate issued to a join token holds its name`
to `/var/lib/stratum/log/operator.log` on each controller when it starts, and
does not approve kubelet serving certificate requests under that name. If the
certificate was on a machine you have since wiped or uninstalled, delete the
request and the claim as above, but keep the Node, which is now the
controller's. The claim's `csrName` is the request's name. The operator then
claims the name for the registered Node. In any other case, remove the
controller and join it again under another name.

## If a controller was already running standalone

A cluster that began as a single controller has kubeconfigs that point at that
node rather than at a VIP. Bring the VIP up first, then move the clients onto
it.

1. On the controller, add the VIP to `/etc/stratum/config.yaml`:

    ```yaml
    spec:
      vip:
        address: 192.168.1.10
    ```

    kube-vip announces it on the interface that holds the node's default
    route. Set `interface` under `vip` if it belongs on another one, for
    example when the node IP is on a different NIC.

2. Restart Stratum on the controller:

    ```console
    # systemctl restart stratum
    ```

    The restart reissues the apiserver certificate with the VIP in it, starts
    kube-vip, and points the controller's own kubeconfigs at the VIP.

3. Check that the VIP answers as the cluster's apiserver:

    ```console
    # curl --cacert /var/lib/stratum/pki/ca.crt https://192.168.1.10:6443/healthz
    ```

    This prints `ok`.

4. On each worker that joined before the VIP existed, move its clients:

    ```console
    # /usr/local/bin/stratum ha-repoint --vip 192.168.1.10
    ```

5. Once for the whole cluster, from a controller, move Cilium onto the VIP:

    ```console
    # /usr/local/bin/stratum ha-repoint --vip 192.168.1.10 --cilium
    ```

`ha-repoint` changes nothing until the VIP passes the check in step 3. It
refuses unless something at the VIP on port 6443 presents a certificate from
this cluster's CA that covers the VIP. This keeps a node from losing every API
client, and Cilium from losing the API server on every node, when nothing
serves the VIP.

Then join the new controllers as in
[Growing to three controllers](#growing-to-three-controllers).

## Removing a member

To remove a controller, remove its etcd member as well as shutting it down.
Otherwise etcd keeps counting the departed node toward quorum. Run these
commands on a surviving controller. `stratum etcdctl` connects to the etcd
member on the node you run it on.

1. List the members and find the departed member's ID:

    ```console
    # /usr/local/bin/stratum etcdctl member list -w table
    ```

2. Remove it:

    ```console
    # /usr/local/bin/stratum etcdctl member remove <ID>
    ```

!!! warning "A destroyed member that is not removed costs you quorum"
    etcd counts a destroyed node toward quorum until you remove its member.
    Three members, with one destroyed and not removed, tolerate no further
    failures.

## When a join is interrupted

A `stratum up --join` that fails, or whose node dies during the join, can
leave the node's etcd member in the cluster while the node's own state
(`/var/lib/stratum/config/node.yaml`) was never written. Before it adds the
member, the join writes a journal to
`/var/lib/stratum/config/join-intent.json`. The journal records the member's
name, peer URL and ID, and the prepared configuration. Stratum removes it once
a later start confirms this node's local etcd data, or once a failed join has
removed the member it added.

To recover, re-run the same join command. The re-run reads the journal and
checks it against the cluster's member list:

- The recorded member is still listed: the join adopts it and finishes without
  adding a second member. It first waits for the other controllers to reach
  the member's peer port, as a fresh join does. If they cannot, and an
  earlier run already saved this node's state, the join keeps the member and
  stops. Open the ports, then re-run the join. This works only from the
  address the journal recorded. If the node would join at a different address, the join refuses
  and tells you to remove the member.
- A member list backed by quorum confirms that the recorded member is absent:
  the join proceeds as a fresh one.
- The reply to the member add was lost: the member list decides. The join
  adopts a member that was added. It retries an add that never landed once,
  and only when a member list backed by quorum confirms the member is absent.

When etcd has no quorum, the join can still resume a matching recorded member
from the node's retained trust and prepared configuration, and the surviving
member's view of the membership. Resuming requires the recorded CA pin,
hostname, address, profile and VIP. The join refuses a fresh add, or a cleanup
of a stale journal, when it cannot confirm the member is absent. A journal
written by an earlier release has no prepared configuration, and needs a
working API server to resume.

While the journal exists and the node has no saved state, a bare
`stratum up`, without `--join`, refuses to start. Starting would bring the node
up as a separate single-member cluster while the joined cluster still counts it
toward quorum. Re-run the join instead.

Remove the journal by hand only after a member list backed by quorum confirms
that the recorded member is absent.
[Removing a member](#removing-a-member) needs a working quorum. If adding the
second voter lost quorum, resume the joining node at its recorded address. If
the node or its local recovery material is permanently lost, recover the
cluster from a snapshot. See [Snapshot & Restore](snapshot-restore.md).
