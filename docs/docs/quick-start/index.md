# Quick Start

This page brings up a single-node cluster from the `stratum` binary, then adds a
worker. The first node runs both the control plane and your workloads, and it
needs no access to a container registry. You need a Linux host and root access
to it. For a production or multi-node install, see
[Installation](../installation/index.md) instead.

## Prerequisites

- A Linux host, amd64 or arm64, with cgroup v2. Stratum does not support
  cgroup v1.
- Linux kernel 4.19.57 or later. Kernel 5.10 or later is recommended.
- Root access to the host.
- A hostname that is a valid Kubernetes node name once lowercased: letters,
  digits and `-`, starting and ending with a letter or digit. See
  [Hostname](../installation/index.md#hostname).
- About 2 GB of free disk space for the binary and its unpacked payload.
- On Rocky Linux, Red Hat Enterprise Linux (RHEL) or Rocky Linux from CIQ
  (RLC), the SELinux policy packages and the tools `stratum uninstall` uses.
  Install them before the first `stratum up`, whatever the SELinux mode.
  Without them, `stratum up` refuses a host where SELinux is enforcing, and on
  a permissive host it only prints a warning and runs without its SELinux
  labels. See [Required packages](../installation/index.md#required-packages).

    ```console
    $ sudo dnf install selinux-policy-targeted container-selinux policycoreutils-python-utils libselinux-utils iproute-tc iptables bpftool
    ```

- On a host where firewalld is running, as it is by default on RLC, RHEL and
  some Rocky Linux images, the ports the nodes use to reach each other. A
  single node needs nothing opened, but a worker cannot join until the
  controller's firewall admits it. See
  [Host firewall](../installation/index.md#host-firewall).

## 1. Download the binary

Download Stratum from the [CIQ Portal](https://portal.ciq.com): sign in, open
Stratum, and follow its download page. You need two files: the binary and its
checksum file.

Pick the binary for the node's architecture. Run `uname -m` on the node:
`x86_64` means `amd64`, and `aarch64` means `arm64`. The binary is named for
it, for example `stratum-linux-amd64`.

Run the Portal's download commands one at a time, and check that each one
finishes without an error. A download that fails, for example with `401` or
`403`, can leave an empty file behind, and the checksum check then fails on
that file. If that happens, wait a few minutes and download again.

Check the binary against its checksum file. On an arm64 node, use
`stratum-linux-arm64`:

```console
$ sha256sum -c stratum-linux-amd64.sha256
```

It prints `stratum-linux-amd64: OK`.

## 2. Put the binary on the node

Install the binary as `/usr/local/bin/stratum`, then check that it runs:

```console
$ sudo install -m 0755 stratum-linux-amd64 /usr/local/bin/stratum

$ sudo /usr/local/bin/stratum version
```

Stratum runs as root, so this page runs it with `sudo` and by its full path,
`/usr/local/bin/stratum`. Type the full path even where `stratum` alone works
for you: `sudo` may not search `/usr/local/bin`. On stock Rocky Linux, for
example, sudo's `secure_path` leaves it out, so `sudo stratum` fails with
`command not found`. If you installed the binary somewhere else, use that path
in each command on this page.

## 3. Start a node

```console
$ sudo /usr/local/bin/stratum up
```

`stratum up` unpacks the payload, creates the cluster's certificates, imports
the container images and starts containerd and kubelet. It then starts etcd and
the control plane, and applies Cilium, CoreDNS and the `local-path`
StorageClass. The node registers as schedulable, so it runs workloads as well as
the control plane.

`stratum up` stays in the foreground as the node's supervisor, and it does not
return to the prompt. Run the commands in the next steps from a second
terminal. When the node has registered, `stratum up` prints
`stratum: node <name> registered after <time>; labeling it control-plane and stamping its version`.
Until then it is still working, even when it prints nothing for a while. If it
seems stuck, see
[If `stratum up` seems stuck](../installation/index.md#if-stratum-up-seems-stuck).

While `stratum up` runs in your terminal, `systemctl status stratum` shows the
service as inactive. That is expected: the node is running, just not under
systemd.

`stratum up` also installs and enables `stratum.service`, so the node starts
again after a reboot. See
[Reboot persistence](../installation/index.md#reboot-persistence).

!!! tip "Hand the node to systemd"
    Ctrl-C stops `stratum up`, and with it the node and its workloads. To run
    the node under systemd instead of in your terminal, press Ctrl-C, then run
    `sudo systemctl start stratum`.

## 4. Use the cluster

```console
$ sudo /usr/local/bin/stratum kubectl get nodes

$ sudo /usr/local/bin/stratum kubectl get pods -A
```

`stratum kubectl` is the bundled kubectl. On a controller it uses
`/var/lib/stratum/kubeconfig/admin.conf` unless you set `KUBECONFIG` yourself.
For a client on another machine, copy that file.

The node reaches `Ready` once Cilium is up. CoreDNS and the `local-path`
StorageClass follow.

## 5. Open the dashboard

The cluster runs a dashboard on port `30443` of every node. Once the node has
registered, `stratum up` prints the dashboard's address and the command for a
sign-in token, on lines that begin `stratum: dashboard`. Print the token, then
open `https://<node address>:30443` and paste it:

```console
$ sudo /usr/local/bin/stratum kubectl -n stratum-dashboard get secret stratum-dashboard-admin-token \
  -o jsonpath='{.data.token}' | base64 -d; echo
```

The browser warns about the certificate until you trust the dashboard
certificate authority (CA). See
[Connect to the dashboard](../cluster-admin/index.md#connect-to-the-dashboard)
for that, the firewall port, and the other ways to connect.

## 6. Add a worker

1. On the controller, mint a join token:

    ```console
    $ sudo /usr/local/bin/stratum token create
    ```

    It prints a complete join command, including the CA pin: the hash that lets
    the new node check that it reached your cluster.

2. On the new node, download and install the binary as in steps 1 and 2,
   then run the printed command. It has this form:

    ```console
    $ sudo /usr/local/bin/stratum up --worker --server https://<controller>:6443 \
      --token <token> \
      --discovery-token-ca-cert-hash sha256:<pin>
    ```

    On a cluster with a non-default pod CIDR, service CIDR or cluster domain,
    the printed command also carries `--pod-cidr`, `--service-cidr` or
    `--cluster-domain`. Keep them.

3. On the controller, check that the worker reaches `Ready`:

    ```console
    $ sudo /usr/local/bin/stratum kubectl get nodes
    ```

If the join fails with `connect: no route to host` for `<controller>:6443`,
and the message says `a firewall on the control plane or between the nodes may
be blocking 6443/tcp`, a firewall is rejecting the connection. The network
route is usually fine: firewalld rejects a connection it does not allow with an
ICMP "administratively prohibited" reply, and Linux reports that reply as
`no route to host`. `stratum up` on the controller prints a
`WARN: firewalld:` line naming the ports its firewall does not admit. Open the
[ports between nodes](../installation/index.md#ports-between-nodes) on both
nodes, and in any network firewall between them, then run the join command
again. Do not stop firewalld to get past it; see
[Host firewall](../installation/index.md#host-firewall) for why, and for a
tested firewalld configuration. The same message from `kubectl` on another
machine means the same thing for port `6443`.

If the join stops with
`worker join needs --server, --token and --discovery-token-ca-cert-hash`, the
command is missing one of the three. Run the printed command whole. To keep the
token out of your shell history, pass it with `--token-file <file>` or in
`$STRATUM_TOKEN` in place of `--token`.

A token expires after 24 hours by default. A join with an expired token waits
for about 30 seconds, then fails with
`cluster-info carries no jws-kubeconfig-<token-id> signature`. Run
`sudo /usr/local/bin/stratum token list` on the controller to see the live tokens and their
remaining lifetime, then mint a fresh one. `--ttl 0` mints a token that never
expires, which `stratum token list` shows as `never` and you delete by hand. Run
`stratum token create --help` for `--ttl` and the other flags.

To add control-plane nodes instead, see
[Growing to three controllers](../cluster-admin/high-availability.md#growing-to-three-controllers).
The certificate-key file that `stratum token create --control-plane` writes
decrypts the shared cluster CA material. Delete it from both nodes once the new
controller is `Ready`.

## Next

- [Stratum PRO](../pro/index.md): what the commercial edition adds, and how to
  try it
- [High Availability](../cluster-admin/high-availability.md): three controllers
  and a virtual IP
- [Hardening](../cluster-admin/hardening.md): the security controls every
  cluster runs
- [The dashboard](../cluster-admin/index.md#the-dashboard): connecting, tokens
  and configuration
- [Installation](../installation/index.md): for a production install, the
  topologies, configuration and the artifact
