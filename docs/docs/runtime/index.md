# Container Runtime

This page describes the container runtime Stratum runs on every node:
containerd and runc. It covers where the runtime keeps its files, how Stratum
configures it, how to change its runtime handlers on a running node, how to
recover from a containerd process Stratum did not start, and how to pull images
through a registry mirror.

## containerd and runc

Stratum ships containerd and runc, built from source, and its supervisor runs
containerd like any other component. The kubelet reaches containerd through
the Container Runtime Interface (CRI) socket.

| | |
|---|---|
| CRI endpoint | `/run/stratum/containerd/containerd.sock` |
| State | `/var/lib/stratum/containerd` and `/run/stratum/containerd` |
| Configuration | `/var/lib/stratum/config/containerd.toml` |
| cgroups | v2 only. `stratum up` refuses to start without the cgroup v2 hierarchy at `/sys/fs/cgroup` |
| Sandbox image | served from the payload, never pulled |

A pod runs under runc unless its `runtimeClassName` names a RuntimeClass from
[`spec.runtimeClasses`](../installation/configuration.md#runtimeclasses).

## Paths

Stratum's containerd keeps its socket and state under `/run/stratum` and
`/var/lib/stratum`, not at the containerd defaults. A containerd that a
distribution package installed can run on the same node without conflict, and
`stratum uninstall` removes Stratum's directories without touching the other
containerd's.

The kubelet's root directory is `/var/lib/stratum/kubelet`, not
`/var/lib/kubelet`. Point a tool that reads the kubelet's pod-resources API at
`/var/lib/stratum/kubelet/pod-resources/kubelet.sock`. On the upstream default
path it finds no socket, and some tools still run without an error. A GPU
metrics exporter, for example, then exports its metrics without the pod and
namespace they belong to.

Device plugins need no path change. The kubelet keeps the device-plugin
registration socket at `/var/lib/kubelet/device-plugins/kubelet.sock` whatever
its root directory. On an SELinux host, a pod that connects to either socket
must also run as `spc_t` or privileged. See the SELinux
[Containers](../installation/configuration.md#containers) section.

## The sandbox image comes from the payload

Every pod runs a `pause` container, the *sandbox image*. Upstream containerd
pulls it from `registry.k8s.io` when the first pod starts. Stratum points
containerd at the sandbox image in the payload instead, by the name the payload
registers, so no pod start needs a registry.

## Payload images and kubelet's pull-credential check

Before a pod uses an image that is already on the node, the kubelet can check
that the pod is allowed to pull it. Stratum exempts the payload registry's
namespace from that check. In release builds, the kubelet configuration sets
`imagePullCredentialsVerificationPolicy: NeverVerifyAllowlistedImages`, with
`ghcr.io/ctrliq/stratum/*` in `preloadedImagesVerificationAllowlist`. The
kubelet always uses a payload image from the node, even after something pulls
the same image under another name, such as `docker.io/library/busybox`.

The exemption covers every image under that namespace, not only the ones in
the payload. An image pulled under it with a pull secret can be used from the
node by any pod, without that secret.

Every other image is checked. An image the kubelet pulls, directly or through a
[registry mirror](#registry-mirrors), is checked against the credentials it was
pulled with, as upstream Kubernetes does by default.

The kubelet also checks an image you load onto a node by hand, for example with
`ctr images import`. Upstream's default policy never checks an image the
kubelet did not pull, so this differs from upstream Kubernetes. With `imagePullPolicy:
IfNotPresent` the check is a pull from the image's registry, which fails on an
airgapped node. With `imagePullPolicy: Never` the pod fails with
`ErrImageNeverPull` even though the image is on the node. To use an image from
the node, put its archive in `/etc/stratum/images.d` instead, as described in
[Images you stage on a node](#images-you-stage-on-a-node), or serve it from a
registry mirror. This applies to clusters you upgrade as well as new ones: every
`stratum up` rewrites the kubelet's configuration. See
[Images loaded onto a node by hand](../appendices/upgrade-reference.md#images-loaded-onto-a-node-by-hand).

## Images you stage on a node

A node that cannot reach an image's registry can still run it from an archive
you place in `/etc/stratum/images.d`. Copy the archive to every node that may
run the image, as a root-owned file whose name ends in `.tar`, then restart
Stratum on the node:

```sh
sudo install -D -m 0644 fleet-agent.tar /etc/stratum/images.d/fleet-agent.tar
sudo systemctl restart stratum
```

Each start does two things with these archives, as it does with the payload's:

- It imports them into containerd and pins their images, so the kubelet's image
  garbage collection does not remove them. An archive that has not changed
  since its images were last imported and pinned is not imported again.
- It adds the repository of every image they carry to
  `preloadedImagesVerificationAllowlist`, so the kubelet uses those images from
  the node without checking pull credentials. Only an archive whose images were
  imported and pinned is added.

The kubelet does not start until the import is done, so the first start after
you add or replace an archive keeps the kubelet down for as long as the import
takes: about two minutes for a 4 GB archive on a cloud SSD volume, and longer on
a slower disk. The Stratum log names each archive as its import begins. Later
starts skip an archive that has not changed. `stratum upgrade` imports the
archives that are not imported yet before it restarts anything on a node, so
an archive you staged without restarting Stratum does not hold the kubelet
down during the upgrade. See
[Images loaded onto a node by hand](../appendices/upgrade-reference.md#images-loaded-onto-a-node-by-hand)
for when their images become usable.

An archive that Stratum cannot read or import is skipped with a warning in the
Stratum log, and exempts nothing; the node still starts. If pinning fails, the
archive is imported and pinned again at the next start. The archive can be OCI or Docker format, as
`ctr images import` accepts, and must name its images: an archive exported by
digest alone exempts nothing.

The exemption covers the whole repository, not only the tags in the archive.
Any pod can then use an image of that repository that is on the node without
the pod's own pull credentials, including one pulled there with another pod's
pull secret. Stage only images every workload on the node may use.

Removing an archive stops its exemption at the next restart, but leaves its
images in containerd, pinned. Remove them with
`sudo /var/lib/stratum/bin/ctr -a /run/stratum/containerd/containerd.sock -n k8s.io images rm <name>`.

## Configuration

Stratum writes containerd's configuration, `/var/lib/stratum/config/containerd.toml`,
from containerd's own default. It sets the cgroup driver, the sandbox image
and `enable_selinux`. That setting is on only for a node Stratum has labelled
for SELinux; on a node that opted out with `spec.selinux: false`, or that lacks
the policy packages, it is off and containers are not confined. See
[Containers](../installation/configuration.md#containers). It is a normal containerd
configuration file that you can read. When the file lacks one of those
settings, Stratum replaces the whole file with a fresh default, so do not rely
on hand edits to it.
containerd reads the file when it starts, so a change takes effect on the next
`stratum up` or in-place upgrade.

Stratum sets the same cgroup driver for containerd and the kubelet: the systemd
driver when systemd is PID 1, and cgroupfs otherwise.

## Runtime handlers

A runtime handler is an extra OCI runtime that containerd can run a pod under,
such as `nvidia-container-runtime` or gVisor's `runsc`. A node declares its
handlers in
[`spec.node.runtimeHandlers`](../installation/configuration.md#node-labels-taints-and-runtime-handlers),
and Stratum writes them to `/var/lib/stratum/config/containerd.d/stratum-runtime.toml`.
containerd reads that file when it starts. Stratum's containerd configuration
imports it after `/etc/containerd/conf.d/*.toml`, so where a file there, such
as the one `nvidia-ctk runtime configure` writes, defines a runtime of the same
name, Stratum's definition wins.

To change a node's handlers without restarting the node, run
`stratum runtime apply` on it. It saves the handlers, writes the file, and
restarts containerd when the file changed, when the running containerd has not
loaded one of the node's handlers or still runs one the node no longer declares,
or when containerd cannot say which it loaded. Stratum asks the running
containerd through the same CRI status the kubelet reads. Then `apply` updates
the node's `runtime.stratum.ciq.com/<handler>` labels. Running containers keep
running while containerd restarts. An `apply` that stops after saving the
handlers and before writing the file leaves them saved, and the node's next
start or `apply` writes the file. Two changes to a node's handlers never run at
once. A second `apply` or `runtime restart` started while one runs is refused
and changes nothing, as during an upgrade. The label update that follows a
containerd start waits for an `apply` or `runtime restart` in progress.

The node carries a handler's label only once its running containerd reports
the handler loaded and has read Stratum's latest drop-in, so a RuntimeClass
never schedules a pod onto a node that cannot run it. While containerd cannot
be asked, the labels are not changed, and the update is retried. A change
written without a restart, such as by the MCP `runtime_apply` tool, removes
the node's runtime-handler labels until containerd restarts and reads the
drop-in, even if it reports some of the same handler names from an older
configuration.

On a worker, the handlers you give replace the ones it saved, and `--clear`
removes them all:

```console
# /usr/local/bin/stratum runtime apply --runtime-handler nvidia=/usr/bin/nvidia-container-runtime

# /usr/local/bin/stratum runtime apply --clear
```

A control plane reads `spec.node.runtimeHandlers` from its configuration file on
every start, so `stratum runtime apply` refuses those flags there. Edit the file
and run `stratum runtime apply` with no flags. On either role, `apply` with no
flags writes the node's handlers again, which restores the file if it was
removed. `apply` refuses a handler whose binary is not an executable file on the
node, and changes nothing.

`stratum runtime check` reports whether containerd will run the node's handlers.
It exits 1 when the file does not match the handlers the node saved, when the
running containerd has not loaded one of them or has not restarted since the
file last changed, which leaves a handler whose binary changed on its old binary, when a
handler's binary is missing,
when containerd's configuration does not import the file, when another file in
`/etc/containerd/conf.d` does not parse, which containerd refuses to start with,
or, on a control plane, when its configuration file declares other handlers than
the ones it saved. It also exits 1 when
`kernel.apparmor_restrict_unprivileged_unconfined` is `1` and Stratum's runc
does not run under the AppArmor profile `runc` (see
[AppArmor](../installation/configuration.md#apparmor)). It warns when there are
no CDI specs in `/etc/cdi` or `/var/run/cdi`, when another file in
`/etc/containerd/conf.d` defines one of the node's runtimes, when one changes
containerd's default runtime, which would run every pod without a
`runtimeClassName` under it, when the running containerd still runs a handler
the node no longer declares, and when containerd cannot say which handlers it
loaded.

`stratum runtime restart` restarts containerd on its own, for example after you
reinstall a handler's binary or after `runtime_apply`, and then updates the
node's handler labels. It refuses, and restarts nothing, when a file in
`/etc/containerd/conf.d` does not parse.

[GPUs](../cluster-admin/gpus.md) walks through the `nvidia` handler from the
configuration file to a pod that runs `nvidia-smi`.

## A containerd Stratum did not start

A containerd process left over from an earlier run can keep serving
`/run/stratum/containerd/containerd.sock` after the supervisor has lost track of
it. For example, a second `stratum up` killed part way can leave one behind. The
supervisor's own containerd then cannot bind the socket and exits. The
supervisor keeps restarting it, with a backoff of up to 30 seconds, while the
leftover containerd keeps serving pods.

When the supervisor's containerd exits and the socket is still live, the
supervisor prints this line once:

```text
supervisor: containerd exited but /run/stratum/containerd/containerd.sock is still served by another process — an orphan from an earlier run. This node is NOT healthy: ...
```

From then on, the supervisor reports containerd as `Foreign`, not as running. A
`Foreign` component fails the [upgrade and rollback health
gate](../appendices/upgrade-reference.md#the-node-health-gate). The supervisor keeps
restarting containerd. It clears `Foreign` once one of its own containerd
processes has stayed up for 5 seconds. That shows the process did not exit the
way it does when another process owns the socket. It does not prove that the
process holds the socket.

`stratum version --components` checks the same thing. It lists the versions of
the bundled components. When the CRI socket is live and the containerd serving
it reports a different version, it adds a line like this:

```text
WARN: containerd <installed version> is installed but the runtime serving /run/stratum/containerd/containerd.sock reports <running version> — another containerd, likely an orphan from an earlier run, holds the socket
```

It prints no warning when nothing serves the socket or when it cannot read
either version.

To recover, find the process that holds the socket, check it, and stop only
that process. Do not run `stratum uninstall` for this: it deletes the node's
state, including etcd data and certificates.

!!! warning "Stopping the wrong containerd stops the host's containers"
    Never kill a containerd that does not hold
    `/run/stratum/containerd/containerd.sock`. The host's own containerd, or the
    supervisor's short-lived child that is failing to start, is not the orphan.

1. Find the process that owns the socket. Match on the socket, not on the name
   `containerd`. A host that also runs Docker or the NVIDIA container toolkit has
   its own containerd, and a name match lists it too.

    ```console
    # ss -xlp 'src = /run/stratum/containerd/containerd.sock'
    ```

    If `ss` is not installed, use `fuser`:

    ```console
    # fuser -v /run/stratum/containerd/containerd.sock
    ```

2. Check what that process is. For an orphan from an earlier Stratum run, the
   path is a Stratum containerd, normally `/var/lib/stratum/bin/containerd`:

    ```console
    # readlink /proc/<pid>/exe
    ```

    After an upgrade the orphan's binary may have been replaced, so the path can
    end in ` (deleted)` or point at a backup copy such as
    `/var/lib/stratum/bin/containerd.bak-20260928-100000`. Both are still a
    Stratum containerd. A path anywhere else, such as `/usr/bin/containerd`, is
    not the orphan: leave it alone.

3. Stop only that process:

    ```console
    # kill <pid>
    ```

The supervisor's next restart takes over the socket. Run
`stratum version --components` again to confirm the warning is gone.

## Registry mirrors

Images in the payload never need a registry. To pull your own workload images
through a mirror, describe the mirror in `/etc/stratum/registries.yaml` on each
node. The format is the one RKE2 and k3s use, so an existing file works
without changes for the fields Stratum supports: `mirrors` endpoints, and
`auth` and `tls` under `configs`. A `configs` entry works with or without a
matching mirror: with none, images are pulled from that registry directly,
carrying its credentials and TLS settings. Stratum ignores a `rewrite` block
(see below).

In this example, `docker.io` and every other registry (`"*"`) pull through one
mirror. Entries under `configs` are keyed by the endpoint's `host:port`:

```yaml
mirrors:
  docker.io:
    endpoint:
      - "https://mirror.example.com:5000"
  "*":
    endpoint:
      - "https://mirror.example.com:5000"
configs:
  "mirror.example.com:5000":
    auth:
      username: <user>
      password: <password>
    tls:
      ca_file: /etc/pki/mirror-ca.crt
```

A `configs` entry can also stand alone, with no mirror at all — for a private
registry that is pulled from directly:

```yaml
configs:
  "registry.corp:5000":
    auth:
      username: <user>
      password: <password>
    tls:
      ca_file: /etc/pki/corp-ca.crt
```

The file can hold registry passwords, and Stratum does not change its mode.
Keep it owned by root with mode `0600`:

```console
# chown root:root /etc/stratum/registries.yaml

# chmod 0600 /etc/stratum/registries.yaml
```

Stratum translates the file into containerd's own registry configuration:
one `/etc/containerd/certs.d/<registry>/hosts.toml` per registry listed under
`mirrors` and per `configs` entry with usable auth or TLS — credentials, a CA
file, disabled verification, or a client certificate with its key (`_default`
for `"*"`) — and a drop-in, `/etc/containerd/conf.d/stratum-registry.toml`,
that points containerd at that directory. A `configs` entry's `auth` and `tls`
are written as root-level keys of that registry's `hosts.toml`: containerd
uses them when it talks to the registry itself, which it tries after any
mirror endpoints. For a loopback registry (`localhost` or a loopback address),
Stratum also writes a root-level `server = "https://<registry>"`, because
containerd would otherwise disable TLS verification for the registry it
configures implicitly. A `hosts.toml` that holds credentials is written with
mode `0600`.

Because a `configs` entry gets its own `certs.d` directory, containerd no
longer falls back to the `_default` catch-all (`"*"`) for that registry: a
`"*"` mirror's endpoints do not apply to a registry that has its own entry.

`configs."*"` applies only its `ca_file` and `insecure_skip_verify`. Its
`auth` and client certificate are not written, and `registry apply` and
`registry check` warn when they are set: the catch-all file cannot name a
server, and containerd turns TLS verification off for a loopback registry it
reaches that way, so the credentials could go to a local listener unverified.
Give each registry that needs credentials its own `configs` entry.

!!! warning "A configured registry's `hosts.toml` is replaced"
    For every registry listed under `mirrors` or `configs`, Stratum overwrites
    `certs.d/<registry>/hosts.toml`, including one you wrote by hand — a
    hand-written `hosts.toml` for a host that appears in `configs` (with or
    without a mirror) is replaced too. Entries for registries not in
    `registries.yaml` are left alone: when a mirror or registry config is
    removed, Stratum deletes only the files it generated.

Stratum applies the file each time the node starts. To apply a change without
restarting the node, preview it with `registry check`, which does not print
secrets, then write it with `registry apply`:

```console
# /usr/local/bin/stratum registry check

# /usr/local/bin/stratum registry apply
```

containerd reads `hosts.toml` on every pull, so changes to mirror endpoints,
credentials or TLS take effect at once. `apply` restarts containerd only when
the drop-in is created, changed or removed: on the first `apply`, and when the
last mirror or registry config is removed. Deleting `registries.yaml` and
running `apply` removes the mirrors and the drop-in, and restarts containerd.
When a file in `/etc/containerd/conf.d` does not parse, `apply` writes the
config but does not restart containerd, and names the file. Fix or remove it,
then run `stratum runtime restart`.

Credentials are sent as a static `authorization` header (Basic or Bearer).
Registries that require Docker Hub's token flow may still reject it with 401;
point a mirror at such a registry instead of authenticating to it directly.

!!! note "`rewrite` is not supported"
    containerd's registry configuration has no path rewriting. A `rewrite`
    block is reported as a warning and ignored.

### Pulls that containerd blocks

containerd 2.4.4 and 2.3.9 added a *destination policy*, which is on by default.
It limits where a registry can send containerd during a pull, through a
redirect, a token server address or a layer URL. An ordinary public or private
registry works as before, and so does a mirror of either kind: containerd judges
each mirror and registry on its own address.

These setups are blocked:

| Setup | Fix |
|---|---|
| An `https://` registry that returns `http://` redirect or token URLs, often because a proxy in front of it terminates TLS | Set the registry's external URL to `https://` |
| A registry on a public address whose token server or blob storage is on a private one | Serve them from public addresses, or give the registry a private address |
| A dual-stack registry that answers on a public IPv6 address and sends containerd on to a private IPv4 one | Use one kind of address for all of them |
| A registry on one kind of non-public address that sends containerd to another kind. Private, carrier-grade NAT (`100.64.0.0/10`), benchmarking (`198.18.0.0/15`), loopback, link-local and cloud metadata addresses each count as a separate kind | Move the token server or storage to the registry's kind of address, or to a public one |
| A registry reached through `HTTPS_PROXY` whose token server or storage is private and listed in `NO_PROXY` | If the registry is on the same kind of private address, add it to `NO_PROXY` too. If it is on a public address, use the fix for a public registry above |
| An image whose manifest lists a layer URL on another server, a mirror included, that uses `http://` or a non-public address. This applies even when the registry's own address is of the same kind | Serve that URL over `https://` from a public address, or push the layer to the registry so that containerd can get it there |

A blocked request usually fails the pull, but not always. After a blocked layer
URL, containerd tries the image's other URLs for that layer and then the
registry itself. After a blocked mirror, it tries the next mirror or the
registry. If those fail too, the pull can report their error instead, such as
`NotFound`. Look for the block in `/var/lib/stratum/log/containerd.log` on the
node. It names the URL or address and the reason, `scheme not permitted` or
`class not permitted`:

```console
# grep 'destination policy' /var/lib/stratum/log/containerd.log
```

If you cannot fix the registry yet, set containerd to log these requests
instead of blocking them.

!!! warning "This turns off a security fix for every registry"
    The policy fixes CVE-2026-53490. Without it, an untrusted registry can make
    containerd send requests to internal addresses, and can receive a token that
    one of them returns. This applies to every image the node pulls, not only
    those from the registry you are fixing.

    Turning it off also lets an `https://` registry send containerd to
    `http://`, and containerd can then send that registry's password or token
    unencrypted, where anyone on the network path can read it. This applies to
    registries you trust too.

On each node that pulls from the registry, create
`/etc/containerd/conf.d/destination-policy.toml`, and its directory if the node
has none:

```toml
version = 3

[plugins."io.containerd.transfer.v1.local"]
  enforce_destination_policy = false
```

Then restart containerd:

```console
# /usr/local/bin/stratum runtime restart
```

Once the registry is fixed, delete the file and restart containerd again.
Blocking stays off until you do both: upgrades, `stratum rollback` and
`stratum uninstall` all leave the file on the node. A containerd without the
policy ignores the file, but the next upgrade to one that has it starts with
blocking off.

If your own containerd drop-in sets `use_local_image_pull = true`, or an option
that makes containerd fall back to it, set
`enforce_local_pull_destination_policy = false` under
`[plugins."io.containerd.cri.v1.images"]` instead. Stratum's configuration does
neither. containerd's
[destination policy](https://github.com/containerd/containerd/blob/v2.4.4/docs/destination-policy.md)
page has the full rules.
