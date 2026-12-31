---
description: "Flags, refusals, objects, timings and per-release checks behind stratum upgrade and stratum rollback."
---

# Upgrade Reference

This page lists the detail behind [Upgrades & Rollback](../cluster-admin/upgrades.md):
the flags, the rules a cluster upgrade checks first, the objects and files an
upgrade leaves, and the checks for clusters on an earlier build. Use it to look
up a value or to read a symptom. The upgrade procedures are on the Upgrades &
Rollback page.

## Flags

`stratum upgrade`:

| Flag | Default | What it does |
|---|---|---|
| `--from <path>` | this binary's own payload | the upgrade binary, the new `stratum` binary staged on the node; required with `--cluster` |
| `--target <version>` | one node: the `--from` binary's version, else this binary's; `--cluster`: the version of the binary that starts the run | the bare Kubernetes version, `vMAJOR.MINOR.PATCH` |
| `--cluster` | off | roll the whole cluster; run it on a control-plane node |
| `--yes` | off | required with `--cluster`, unless `--dry-run` is set |
| `--workers-max-unavailable <n>` | `1` | with `--cluster`, how many workers upgrade at once; control planes always upgrade one at a time |
| `--drain-grace <seconds>` | `60` | with `--cluster`, the drain's grace period |
| `--soak <seconds>` | `15` | how long to wait before the health gate |
| `--skip-snapshot` | off | skip the pre-upgrade etcd snapshot a control plane takes |
| `--dry-run` | off | print the plan and change nothing |
| `--check` | off | report whether this node needs the upgrade, and change nothing; see [Exit codes of `--check`](#exit-codes-of-check); not with `--cluster` |

`stratum rollback`:

| Flag | Default | What it does |
|---|---|---|
| `--etcd-snapshot <file>` | none | also restore etcd from this snapshot; a single control plane only |
| `--yes` | off | required with `--etcd-snapshot`, unless `--dry-run` is set |
| `--soak <seconds>` | `15` | how long to wait after the rollback before the health gate |
| `--dry-run` | off | print the plan and change nothing |

## Preflight refusals

Before it changes anything, `upgrade --cluster` refuses when one of these holds.
The skew checks compare the target with the *lowest* node version, because
every node converges on the target. The downgrade check compares it with the
*highest*.

| Refusal | Cause |
|---|---|
| `target must be vMAJOR.MINOR.PATCH (e.g. v1.36.2), got "<target>"` | the target is not a bare version |
| `--target takes the bare Kubernetes version: use --target <base>, not "<target>" (the build suffix is not part of it)` | the target carries a build suffix such as `-stratum.0` or `-rc.2` |
| `cross-major change not allowed (target <t>, cluster at <v>)` | the target changes the major version |
| `downgrade not allowed (target <t> < highest node <v>)` | the target is below the highest node, patch versions included |
| `cannot skip minor versions (target <t>, lowest node <v>; upgrade one minor at a time)` | the target is more than one minor above the lowest node |
| `control-plane not quorum-healthy: <ready>/<total> CP nodes Ready` | half or fewer of the control planes are Ready |
| `control-plane has no margin: …` | a control plane is NotReady, and draining another would leave etcd without quorum. Three control planes with one NotReady are refused. Bring the NotReady one back, or upgrade it on its own with `stratum upgrade --from`, then retry |
| `node <node> has an unfinished upgrade to <v> …` | a node's interrupted upgrade went to a different version. Finish it with that `--target`, or run `stratum rollback` on that node |

### Single-node refusals

`stratum upgrade` without `--cluster` makes these version checks before it
upgrades anything. `--dry-run` and `--check` make them too. Each refusal exits
`1`.

| Refusal | Cause |
|---|---|
| `--target <t> does not match the upgrade binary <path>, which installs Kubernetes <v> — wrong artifact staged?` | the binary does not install the `--target` version |
| `downgrade not allowed (target <t> < this node <v>); nothing was upgraded. …` | the upgrade binary installs an older Kubernetes version than the node's kubelet, patch versions included |
| `cannot tell which Kubernetes version the upgrade binary <path> installs: …; nothing was upgraded` | the installed `stratum` ran `<path> version --components` before handing off, and got no `MAJOR.MINOR.PATCH` Kubernetes version |

The downgrade check has these limits:

- It runs in the installed `stratum` before the handoff, and in the upgrade
  binary. If neither has the check, the node is downgraded. The same happens when
  you run an upgrade binary without the check directly.
- It compares Kubernetes versions only. An older Stratum build of the same
  Kubernetes version is installed.
- If the node's kubelet version cannot be read, an upgrade goes ahead without the
  check. `--check` exits `1` instead.
- A single node does not check for a skipped minor version or a newer major
  version.

`stratum rollback` restores the previous version from backups, so the check does
not apply to it.

## Exit codes of `--check`

`sudo /usr/local/bin/stratum upgrade --from <binary> --check` asks whether this node already
runs the upgrade binary's version and build. It changes nothing.

| Exit code | Meaning | What a cluster upgrade does |
|---|---|---|
| `0` | the node already runs this version and build | leaves the node alone |
| `10` | the node needs the upgrade | upgrades it |
| `11` | the node refuses the upgrade: see [SELinux prerequisites](#selinux-prerequisites) and [AppArmor prerequisite](#apparmor-prerequisite) | refuses to start, before any node is drained |
| `1` | the upgrade binary installs an older Kubernetes version than the node runs, or the command failed or cannot tell, for example while another upgrade or rollback runs on the node | stops at that node without draining it |

## Plan states

`upgrade --cluster --dry-run` prints one state for each node:

| State | Meaning |
|---|---|
| `upgrade` | the node is behind `--target` and is upgraded |
| `check build (not drained if it already runs this build)` | the node is at `--target`; a short Job compares its installed `stratum` with the staged one, byte for byte, and the node is upgraded only if they differ |
| `finish (interrupted after its kubelet swap)` | an earlier upgrade to `--target` was interrupted after the kubelet was replaced; the run completes it |
| `skip (NotReady: its build cannot be checked; the run ends with an error naming it)` | the node is at `--target` but NotReady |

## The staged binary check

Each node runs its own copy of the file at `--from`. The run pins every copy to
the build of the copy on the node it runs on. It refuses to start if that
binary does not report its build ID or its version.

- Every node's copy must be the same build: the same source, built the same
  way (build tags, dashboard assets), on every architecture.
- A node of the same architecture as the node running the rollout must hold
  exactly the same bytes.
- A short Job checks each Ready node before it is cordoned. A node with another
  binary staged refuses, and the rollout stops without draining it.
- A NotReady node behind `--target` cannot run that Job. The upgrade checks its
  binary after the drain, and a mismatch leaves the node cordoned.

The installed `stratum` that starts the rollout makes the build check, not the
`--from` binary. An installed `stratum` from a release without the check drains
every node, and installs the new build only if the `--from` binary has the
check.

## What a cluster upgrade creates

| Object | Name | Purpose |
|---|---|---|
| Lease | `kube-system/stratum-cluster-upgrade` and `kube-system/stratum-cluster-maintenance` | allow one cluster maintenance run at a time: an `upgrade --cluster`, a certificate rotation, renewal or CA migration. A refusal names the holder as `<host>/<pid>/<id>` |
| Job | `stratum-upgrade-<node>`, labeled `stratum.ciq.com/upgrade=<node>` | runs the staged binary on that node |
| Node label | `stratum.ciq.com/control-plane=true` | marks control planes, which upgrade first and one at a time |
| Node label | `node-role.kubernetes.io/control-plane`, with an empty value | the Kubernetes role label, set beside the one above: `kubectl get nodes` shows the node as `control-plane`, and charts that prefer or select control planes find it. The upgrade does not read it |
| Node annotation | `stratum.ciq.com/upgrade-cordoned=<kind>@<holder>` | who owns the node's cordon during the upgrade; see [Cordon ownership](#cordon-ownership) |
| Node annotation | `stratum.ciq.com/upgrade-in-progress=<version>` | set before a node's Job starts, removed once the node is back Ready at that version and has passed its [post-upgrade checks](#post-upgrade-node-checks) |
| Node annotation | `stratum.ciq.com/k8s-version=<version>` | the Kubernetes version the node runs |
| Node annotation | `stratum.ciq.com/version=<version>` | the Stratum build the node runs |

- Long node names. When `stratum-upgrade-<node>` would exceed 63 characters
  (a node name over 47), Stratum truncates the Job name and adds a hash suffix.
  When the node name is not a valid label value, for example over 63
  characters, the label value is `node-<hash>`. Every Job carries the node's full
  name in its `stratum.ciq.com/node` annotation.
- The leases. The run holds them for 60 seconds at a time and renews them
  every 20 seconds. A second `upgrade --cluster` refuses while they are held, and
  the error names the holder. If the first run's process is gone, the leases
  expire within 60 seconds. You do not need to delete them.
- The annotations. A node that still has `upgrade-in-progress` was
  interrupted during its upgrade. The next run finishes it, or refuses if it
  was going to a different version. Every node sets `k8s-version` and `version`
  on its own Node each time its kubelet starts, and a cluster upgrade sets them
  when it finishes a node.
- The control-plane labels. Every control plane labels its own Node when it
  starts, with `stratum.ciq.com/control-plane=true` and with
  `node-role.kubernetes.io/control-plane`, so a control plane that came up on
  a release that set only the first gets the second at its next start. The
  role label is not a taint: a control plane still runs workloads unless you
  [taint it](../installation/index.md#topologies). A
  worker cannot give itself either label, through `spec.node.labels` or with
  its own credential; see
  [Control-plane labels](../cluster-admin/hardening.md#control-plane-labels). If no
  Node has `stratum.ciq.com/control-plane=true`, the upgrade reads the etcd
  member list to tell control planes from workers, and refuses if it cannot
  read it.

## How the rollout proceeds

- Control planes upgrade first, one at a time, so etcd keeps its quorum.
  Workers follow, up to `--workers-max-unavailable` at once.
- Before it touches any node, the run imports the upgrade binary's images on
  every Ready node, up to four at a time. A node that cannot import them stops
  the run before anything is cordoned. A NotReady node is skipped with a warning.
- Each node is drained before it is upgraded. The drain uses the eviction API,
  so the API server enforces PodDisruptionBudgets however many nodes drain at
  once.
- CoreDNS has no PodDisruptionBudget, so the run drains at most one node that
  hosts a CoreDNS replica at a time. It drains that node only once another
  replica is Ready on another Ready node. It waits up to 5 minutes, then stops
  with the node cordoned. On a single-node cluster it prints
  `<node> is the only node; CoreDNS is down while it drains` and goes on.
- The first node failure stops new upgrades from starting. Nodes already in
  flight finish.
- The run ends with `Cluster upgrade complete: <n> upgraded, <m> already on this build`.

## Add-ons during a rolling upgrade

The operator renders the add-ons (Cilium, CoreDNS, the storage class, the
dashboard) from the binary the leading control plane runs. Once that control
plane is upgraded, the new manifests roll out to every node, including workers
still on the previous release. The add-ons are built to run on the oldest node
in the cluster, so this state is supported for the rest of the roll.

Those pods need the new release's images on nodes still on the previous
release. The images come from the upgrade binary's payload, because the mirror
the manifests name serves no anonymous pulls and an airgapped node reaches no
registry. `upgrade --cluster` imports them on every Ready node first; see
[How the rollout proceeds](#how-the-rollout-proceeds).

- A NotReady node skipped by the import may not start the new add-on pods until
  it is upgraded. If it is Ready again by its turn, its drain can stall until the
  drain times out. Re-run the cluster upgrade once it is Ready; the re-run
  imports its images first.
- Only a run started from a release with the import step imports the images.
  Start the run from the new binary. An upgrade binary without the step cannot
  import them either: the run warns and goes on.
- Upgrading node by node with `stratum upgrade`, and no `--cluster`, has no
  import step. Each node imports the new images only during its own upgrade.
  Until then, the new add-on pods cannot start on that node unless a
  [registry mirror](../runtime/index.md#registry-mirrors) serves their images.
  Without the Cilium agent, new pods there get no network, and pods being
  removed can stay `Terminating`. Use `upgrade --cluster`, or upgrade the
  remaining nodes right after the first control plane.
- CoreDNS on a node still on the older release picks its upstream resolver from
  the node's own resolvers (see
  [Where pods' upstream DNS comes from](../networking-storage/index.md#where-pods-upstream-dns-comes-from)),
  so names keep resolving. If pods on such a worker lose DNS during a roll,
  `kubectl -n kube-system logs <coredns pod> -c upstream-resolv` shows what that
  pod chose.

## Cordon ownership

The run uncordons only the nodes it cordoned. A node that is already cordoned
when the run reaches it is drained and upgraded, and stays cordoned afterwards.
This holds for a halted run, a re-run and the upgrade Job's own uncordon.

The run records who owns each cordon in the node's
`stratum.ciq.com/upgrade-cordoned` annotation, as `<kind>@<holder>`. The holder
is the run's identity on the lease, `<host>/<pid>/<start time>`, for example
`v1.37.1@ctl1/48211/1791249600000000000`. Do not set or edit the annotation.
The run removes it when the node finishes.

| Kind | Meaning |
| --- | --- |
| the target version, such as `v1.37.1` | the run cordoned a schedulable node, and undoes that cordon when the node finishes |
| `preexisting` | the node was already cordoned; the run leaves it cordoned |
| `released` | the node's upgrade Job already undid the run's cordon; a cordon added after that is yours |

- Only a kind that is a valid version counts as the upgrade's own. Any other
  value, including a misspelled kind or one with extra whitespace, counts as an
  administrator's cordon.
- A value with no `@<holder>` was written by an older `stratum`. The run reads
  it by its kind alone.
- A run that takes over the lease from a halted run takes over that run's
  claims, even if the halted run targeted a different version.
- A run never finishes a node whose claim names another run.
- If you cordon a node while the run has it cordoned, `kubectl cordon` changes
  nothing, so the run still uncordons the node. Cordon it again after the node
  finishes.
- Each cordon and uncordon write is checked against the version of the Node the
  run read. If something else changed the Node, the run reads it again and
  decides again.
- A node at `--target` that already runs the build can still carry a cordon
  from a halted run. If that cordon is the upgrade's own, the run uncordons the
  node and removes the annotation. The cordon is the upgrade's own when the kind
  is a valid version, or when there is no claim and the node has an
  `upgrade-in-progress` annotation. A run started by an older `stratum` does not
  record whether the node was already cordoned, so a node you cordoned before
  that older run also counts as the upgrade's own and is uncordoned. A claim left on a node that is no longer
  cordoned is marked `released`.

### Uncordoning after a halted run

When a controller's upgrade Job passes its last health gate, it uncordons its
own node if the node is cordoned and the cluster upgrade owns that cordon. It
then sets `upgrade-cordoned` to `released@<holder>` and logs:

```text
stratum upgrade: uncordoned <node> (the cluster upgrade that cordoned it may have halted)
```

- The `upgrade-in-progress` annotation stays on the node until you re-run the
  cluster upgrade.
- Workers do not uncordon themselves, because upgrading a worker does not
  restart the API server.
- When the cluster declares
  [post-upgrade node checks](#post-upgrade-node-checks) and has more than one
  control plane, a controller's Job leaves the cordon for the run to undo once
  the node's checks pass.
- A run started by an older `stratum` records no `upgrade-cordoned` annotation.
  The Job then treats the cordon as the upgrade's own when `upgrade-in-progress`
  names the target. That older run does not record whether the node was already
  cordoned, so the Job also uncordons a node you cordoned before the run. To
  keep a cordon you set, start the run from the upgrade binary.
- If the Job cannot reach the API server within 4 minutes, the upgrade still
  succeeds and the Job logs this warning:

    ```text
      WARN: could not check whether <node> is still cordoned: <error>; if the cluster upgrade cordoned it (you did not cordon it yourself before the upgrade), run: /usr/local/bin/stratum kubectl uncordon <node>
    ```

    Run the command with `sudo`, and only if the cluster upgrade cordoned the
    node. It uses the full path because `sudo` may not search `/usr/local/bin`.
    On Rocky Linux 9, for example, `sudo stratum` fails with `command not found`.

## The node health gate

After the host binaries are swapped, the upgrade waits for the node to pass a
health gate. `stratum rollback` uses the same gate, and restores the `stratum`
binary only after it passes. If the gate fails during an upgrade, the node rolls
back on its own. The gate passes only when all of these hold:

- every host process is running under the supervisor, and none is
  [`Foreign`](../runtime/index.md#a-containerd-stratum-did-not-start)
- the containerd answering the container runtime interface (CRI) socket
  reports the version of the containerd installed on disk
- on a controller, the API server is healthy
- the kubelet version in the node's `nodeInfo` matches the kubelet installed on
  disk

| Timing | Value |
|---|---|
| each version check, in an upgrade | 30 seconds |
| the whole gate, in `stratum rollback` | 60 seconds, shared by every check, including the wait for host processes |

The gate reads `nodeInfo` with the node's own kubelet credential, so workers
are checked the same way as controllers.

## Post-upgrade node checks

A cluster can declare checks that `upgrade --cluster` runs on a node after its
upgrade and before the run uncordons it, for example a hardware diagnostic on
the nodes that carry an accelerator. Stratum ships no checks. They live in an
optional ConfigMap, `kube-system/stratum-upgrade-node-checks`, with one key
per check. The procedure is in
[Check nodes before they return to service](../cluster-admin/upgrades.md#check-nodes-before-they-return-to-service).

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: stratum-upgrade-node-checks
  namespace: kube-system
data:
  accel-diag: |
    nodeSelector: example.com/accelerator=true
    command: ["/usr/bin/accel-diag", "--quick"]
    timeoutSeconds: 600
```

Each key under `data` names one check. Its value is a YAML document with these
fields and no others:

| Field | Default | Meaning |
|---|---|---|
| `nodeSelector` | none; required | a label selector, in `kubectl get -l` syntax, matched against the node's labels when its checks start, after its upgrade |
| `command` | none; required | a list: a binary and its arguments. The first element is an absolute path to a binary on the node. It runs without a shell |
| `timeoutSeconds` | `900` | how long the check's Job may run, `1` to `86400`. `0`, or leaving it out, means `900` |

The run refuses the whole ConfigMap, and changes nothing, when any entry breaks
these rules. The error names the check:

| Error, after `kube-system/stratum-upgrade-node-checks: check "<name>": ` | Cause |
|---|---|
| `nodeSelector is required` | `nodeSelector` is missing or blank |
| `nodeSelector: <parse error>` | `nodeSelector` is not a valid label selector |
| `command is required` | `command` is missing or an empty list |
| `command: "<path>" is not an absolute path to a binary on the node` | the first element of `command` does not start with `/` |
| `timeoutSeconds <n> is out of range 1-86400 (0 or unset is 900)` | `timeoutSeconds` is negative or above 86400 |
| `error converting YAML to JSON: …` | the value is not valid YAML, or sets a field twice |
| `error unmarshaling JSON: …` | a field has the wrong type, such as a `command` that is a string and not a list, or the value has a field not in the table above, such as `image` |

A ConfigMap with `binaryData` set is refused too, with
`binaryData is set; each check is a YAML document under data`.

### Naming the checks a run executes

Whoever can create, update or patch ConfigMaps in `kube-system` chooses a
command that a cluster upgrade runs as root on the nodes it selects, so a run
executes only the checks its operator names: `--node-checks <name>,…` on
`upgrade --cluster`, or `node_checks` on the MCP `upgrade_apply` tool. A real
run refuses, before it cordons any node, when:

| Error | Cause |
|---|---|
| `kube-system/stratum-upgrade-node-checks declares the post-upgrade check(s) <names>, which --node-checks does not name; …` | the ConfigMap declares a check the operator did not name |
| `--node-checks names <names>, which kube-system/stratum-upgrade-node-checks does not declare` | a named check is not in the ConfigMap, or there is no ConfigMap |

The dry run never refuses for this; it prints `this run would refuse: <error>`
after the check lines. `--node-checks` catches a check created without the
operator, not a named check whose command someone with update rights changed:
read the plan's check lines before you confirm, and treat write access to
this ConfigMap as cluster-admin. `--node-checks` without `--cluster` is
refused.

### When the checks run

- The run reads the ConfigMap once, after the preflight and before it changes
  anything. A change to the ConfigMap during a run takes effect at the next
  run. With no ConfigMap, there are no checks. If the run cannot read it, it
  stops with `read kube-system/stratum-upgrade-node-checks: <error>` before any
  node is cordoned.
- The plan, `--dry-run` included, has one line for each check:
  `after each node's upgrade, before its uncordon: check <name> on nodes matching <selector>: <command>`.
- For each node, the checks start once the node is Ready and, on a control
  plane, the API server is healthy. The run reads the node's labels then, and
  runs every check whose selector matches, one at a time, in the order of
  their keys. Before each check, it renews both
  [upgrade leases](#what-a-cluster-upgrade-creates), and stops if either is
  no longer its own.
- Each check prints `==> Post-upgrade check <name> on <node>`, and
  `<node> passed check <name>` when its command exits `0`. Once every
  matching check has passed, the run records the node as upgraded and
  uncordons it.
- Workers that upgrade at the same time, under `--workers-max-unavailable`,
  run their checks at the same time, each on its own node.
- The ConfigMap is cluster-wide, so the checks apply whichever control plane
  starts the run, and to a run started through the MCP server's
  `upgrade_apply`. The MCP server refuses to write the ConfigMap; see
  [MCP Server](../cluster-admin/mcp.md).

### The check Job

A check runs as the node's `stratum-upgrade-<node>` Job, labeled
`stratum.ciq.com/upgrade=<node>`, the same name and label as its
[upgrade Job](#what-a-cluster-upgrade-creates). The check's Job replaces the
node's upgrade Job, so from then on that Job's log is the check's.

| Property | Value |
|---|---|
| container | `check` |
| node | pinned to the node by name; tolerates every taint |
| priority class | `system-node-critical` |
| image | the payload's `nsenter` image, already on the node; nothing is pulled |
| how the command runs | `nsenter -t 1 -m -u -i -n -p -- <command>`: as root, privileged, in the host's mount, UTS, IPC, network and PID namespaces |
| retries | none; a non-zero exit fails the check |
| deadline | the Job's `activeDeadlineSeconds` is `timeoutSeconds`. The run waits up to a minute longer, then counts the check as failed |

### When a check fails

A check whose Job fails, or does not finish within its deadline, stops the run
as any node failure does:

```text
post-upgrade node check failed: <name> on <node>: post-upgrade check <name> Job stratum-upgrade-<node> failed (logs: kubectl -n kube-system logs job/stratum-upgrade-<node>). <node> runs <target>, but it is not recorded as upgraded, and it is left cordoned. Read why: <path> kubectl -n kube-system logs job/stratum-upgrade-<node>. Once the node is fixed, re-run <orchestrator> upgrade --cluster --target <target> --from <path> --node-checks <names> --yes, which runs the check again before it uncordons the node
```

A check that runs past `timeoutSeconds` is stopped by its Job's deadline and
reported the same way, with the Job controller's reason after `failed`:
`failed (DeadlineExceeded: Job was active longer than specified deadline)`.
The Job controller deletes the check's Pod then, so its log may be empty. The
message reads `did not complete in time` in place of `failed (…)` only when the
run cannot see the Job finish within a minute of its deadline, for example
during an API server outage.

Before the error, the run prints the last 20 lines of the check's log, each as
`<node> check <name>: <line>`. A check that printed nothing gives
`<node> check <name> printed nothing`, and one whose log cannot be read gives
`WARN: could not read check <name>'s log on <node>: <error>`.

- The node runs the new version, but the run does not record it as upgraded:
  the node keeps its `upgrade-in-progress` annotation, so the next run treats
  its upgrade as unfinished. The node's remaining checks do not run.
- The run cordons the node again under the upgrade's claim. A node that was
  already cordoned stays cordoned. If that cordon fails, the message says so
  and gives the `kubectl cordon` command to run instead of
  `it is left cordoned`.
- The failed Job stays for inspection. `<path>` is the run's `--from` binary,
  and `<orchestrator>` the binary that ran the rollout: an upgrade binary that
  predates the checks would finish the node without them. `--node-checks`
  repeats the names the run was given.
- A re-run plans the node as `finish (interrupted after its kubelet swap)`,
  takes it through the upgrade again, runs its checks again, and uncordons it
  once they pass.

A check that never ran is not a failed check. When the run cannot create the
check's Job, refuses to replace a Job that is still running, or is stopped, it
halts with the ordinary
[recovery steps](../cluster-admin/upgrades.md#recover-from-a-halted-cluster-upgrade).
With checks declared, those steps offer only the re-run.

### Limitations of the checks

- **One control plane.** On a cluster with one control plane, that node's own
  upgrade Job uncordons it, because the run may not outlive that node's
  upgrade. Its checks run after it can take pods again. If a check fails, the
  run cordons it again, but pods scheduled there in between are not evicted.
- **An upgrade binary that cannot keep the cordon.** With more than one control
  plane, each control plane's upgrade Job leaves the node cordoned for the run
  to uncordon once its checks pass. The run first asks the upgrade binary
  whether it can. When it cannot, the run prints
  `WARN: the upgrade binary <path> cannot leave a control plane cordoned for its checks, …`
  and every control plane's checks run after it is schedulable, as with one
  control plane. When the binary does not answer, the run stops before it
  changes anything.
- **Control planes keep the cordon whether or not a check selects them.** With
  any check declared and more than one control plane, every control plane's
  upgrade Job leaves its cordon to the run, even when no selector matches it.
  If the run stops between a control plane's upgrade and its uncordon, that
  control plane stays cordoned until a re-run.
- **A check runs a host binary.** `command` must name a binary installed on the
  node, and runs in the host's namespaces. A check has no image of its own, and
  cannot run a tool that is shipped only as a container image unless something
  on the host starts it.
- **The MCP `upgrade_plan` tool does not show the checks.** It neither lists
  the declared checks nor reports a malformed ConfigMap. `upgrade_apply` with
  `scope: cluster` reads the ConfigMap like `upgrade --cluster` does, runs only
  the checks its `node_checks` names, and refuses a malformed ConfigMap, or a
  check it does not name, before it changes anything.
- **Only cluster upgrades run checks.** A one-node `stratum upgrade` and
  `stratum rollback` run none.

## The supervisor restart

Replacing `/usr/local/bin/stratum` does not replace the running `stratum up`,
the supervisor that starts containerd, the kubelet and the operator. The last
step of a successful upgrade, and of `stratum rollback`, restarts the
supervisor on the installed `stratum` and runs the health gate again. Running
containers keep running. Restarting the supervisor restarts the operator with
everything else it runs; when the supervisor is not restarted, the operator is
restarted on its own after this step.

- A supervisor that supports it restarts itself in place and keeps its process
  ID.
- An older supervisor is restarted with `systemctl restart stratum` when systemd
  runs it. When you started it by hand, the upgrade warns and leaves it
  running. Stop it and start it again without the join flags:
  `sudo /usr/local/bin/stratum up --worker` on a worker, or `sudo /usr/local/bin/stratum up --config <path>`
  on a controller, adding `--profile <name>` if it runs a profile.
- If systemd cannot say whether it runs the supervisor, or the unit's
  `ExecStart` runs a binary other than `/usr/local/bin/stratum`, the upgrade
  reports an error and leaves the supervisor running. When the run changed the
  node, a controller's operator is still restarted on the installed build.
- A rerun of `stratum upgrade` on a node already at its target still restarts a
  supervisor that does not run the installed `stratum`. `stratum upgrade --check`
  reports such a node as needing the upgrade.
- The exception is an older supervisor you started by hand. The first upgrade
  or rollback that warns about it records that process. After that, a rerun on
  that node, its `--check` and its `--dry-run` repeat the warning and change
  nothing, and `--check` reports the node as current. A rerun of
  `stratum upgrade --cluster` shows the warning under the node's name and does
  not drain the node. Restarting the supervisor as described above ends the
  warning.
- If the supervisor does not come back on the installed `stratum` with every
  process running within 3 minutes, or the gate after it fails, the upgrade
  reports it and keeps the installed build. It does not roll back.

`sudo /usr/local/bin/stratum version --components` and the MCP `cluster_status` tool report a
supervisor that does not run the installed `stratum`. Both need root to ask the
supervisor.

## What an upgrade leaves behind

| Path | Contents |
|---|---|
| `<file>.bak-<stamp>` | the file an upgrade replaced; `<stamp>` is UTC, `YYYYMMDD-HHMMSS` |
| `/usr/local/bin/stratum.bak-<stamp>` | the previous `stratum` binary |
| `/var/lib/stratum/bin/*.bak-<stamp>` | the previous host binaries |
| `/var/lib/stratum/upgrade/manifests-bak-<stamp>` | the previous control-plane manifests |
| `/var/lib/stratum/upgrade/build-bak-<stamp>` | the release of the previous `stratum` binary, which `stratum rollback` checks the config against; absent when that binary predates the record |
| `/var/lib/stratum/upgrade/in-progress.json` | the running upgrade's backup stamp and target, from its first change until the health gate passes |
| `/var/backups/etcd/pre-upgrade-<stamp>.db` | the etcd snapshot a control plane takes before it changes anything, unless `--skip-snapshot` is set |

- All backups with the same stamp form one *backup set*. `stratum rollback`
  restores the newest set. After each successful upgrade, only the two newest
  sets are kept.
- A node with `in-progress.json` had an upgrade interrupted. `stratum upgrade`
  to the same target finishes it, and `stratum rollback` undoes it. If the file
  cannot be read, both commands refuse and name it. Check the `*.bak-<stamp>`
  backups, then delete the file by hand.
- The upgrade removes `in-progress.json` before it rewrites the host-process
  configs and arguments. A failure in that last step leaves no file. A rerun
  then treats the node as at the target, and `stratum rollback` does not restore
  those configs. Check the `stratum upgrade` output for an error after the
  health gate.

## etcd storage version during a rollback

An upgrade can move etcd to a newer minor version. The newer etcd moves its data
to its own storage version, and the older etcd refuses to start on that data.
Before it restores the older etcd, a rollback compares etcd's storage version
with the version it restores. The automatic rollback after a failed upgrade does
the same.

| Situation | What the rollback does |
|---|---|
| storage version not above the restored etcd's | goes ahead as usual |
| single control plane, newer storage version | runs etcd's own downgrade and waits up to 2 minutes for the storage version to come down, then restores; writes since the upgrade are kept; `stratum rollback --dry-run` shows the downgrade it would run |
| more than one control plane, newer storage version | refuses and changes nothing; the error names the version to downgrade to, as `<major>.<minor>` |
| etcd does not answer | stops etcd and reads the storage version from disk, keeping etcd's manifest at `/var/lib/stratum/upgrade/etcd-manifest-stopped.yaml` while it is stopped |

When etcd does not answer and its data is newer, or cannot be read, the rollback
puts etcd's manifest back and refuses. Only a running etcd can downgrade its
data, so get etcd answering on its current version and run the rollback again.
If the rollback fails while etcd is stopped, its error names the kept manifest,
and running `stratum rollback` again uses it.

## Checks for clusters on an earlier build

Each section below applies only when you upgrade from a build that predates the
behaviour it names.

### HA clusters with custom CIDRs

This applies to a high-availability (HA) cluster that uses a custom
`spec.network.podCIDR` or `serviceCIDR`, when its control planes run a build
from before the recorded CIDRs took precedence. On those builds, a control plane
that joined with `--join` could take the default CIDRs on a restart. The new
build keeps whatever a node has recorded, so an upgrade would keep the defaults
on that node. See
[Network configuration](../networking-storage/index.md#network-configuration)
for how the CIDRs are recorded.

1. Before you change any node, work out the cluster's pod and service CIDRs.
   Any controller on the affected builds could have recorded the defaults, so
   cross-check these sources:

    - `spec.network` in the `config.yaml` the cluster was first installed
      with, if you still have it.
    - The `kubernetes` Service's ClusterIP, the first address of the service
      CIDR:

        ```console
        $ kubectl get svc -n default kubernetes -o jsonpath='{.spec.clusterIPs}{"\n"}'
        ```

    - Each node's `.spec.podCIDRs`, which are inside the pod CIDR:

        ```console
        $ kubectl get nodes -o custom-columns=NAME:.metadata.name,PODCIDRS:.spec.podCIDRs
        ```

    - The CIDR flags on every control plane, from step 2, and each control
      plane's `/var/lib/stratum/pki/netconfig`. The file's first line is the
      pod CIDR and its second line is the service CIDR. A control plane
      that shows different ranges from the other sources has drifted, and
      step 3 fixes it.

    If the sources other than the control planes do not agree on one pod CIDR
    and one service CIDR, stop. See the last paragraph of this section.

2. On every control plane, check that both CIDR flags match the CIDRs from
   step 1:

    ```console
    # grep -h -e --service-cluster-ip-range -e --cluster-cidr \
      /var/lib/stratum/config/manifests/kube-apiserver.yaml \
      /var/lib/stratum/config/manifests/kube-controller-manager.yaml
    ```

3. On each control plane whose flags differ, set both CIDRs from step 1 in
   its `/etc/stratum/config.yaml`, or the file its unit passes with
   `--config`. The older build applies `spec.network` on every start, so
   copying `netconfig` alone does not survive a restart:

    ```yaml
    spec:
      network:
        podCIDR: <cluster pod CIDR>
        serviceCIDR: <cluster service CIDR>
    ```

    Restart Stratum with `sudo systemctl restart stratum`, and repeat step 2
    on that node. After the upgrade these values match the recorded CIDRs, so
    you can leave them in place. They produce no warning.

4. Check that every address in each Service's `.spec.clusterIPs` is inside
   the service CIDR of its IP family. Skip `ExternalName` Services and
   headless Services, whose cluster IP is `None`:

    ```console
    $ kubectl get svc -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,TYPE:.spec.type,IPS:.spec.clusterIPs
    ```

5. On every node, check that the kubelet's `clusterDNS` is the `kube-dns`
   Service's ClusterIP:

    ```console
    # grep clusterDNS /var/lib/stratum/config/kubelet.conf
    ```

6. On every node, pick an existing pod whose image has `nslookup`. It must not
   use the host network, must have `dnsPolicy: ClusterFirst`, and must have no
   custom `dnsConfig`. For a suitable pod this prints `ClusterFirst` (or
   `false ClusterFirst`) and nothing after it:

    ```console
    $ kubectl get pod -n <namespace> <pod> -o jsonpath='{.spec.hostNetwork} {.spec.dnsPolicy} {.spec.dnsConfig}{"\n"}'
    ```

    Check that its resolver is the `kube-dns` ClusterIP and that a lookup
    succeeds:

    ```console
    $ kubectl exec -n <namespace> <pod> -- cat /etc/resolv.conf

    $ kubectl exec -n <namespace> <pod> -- nslookup kubernetes.default
    ```

If the sources in step 1 disagree, or any check still fails after step 3, on a
control plane or a worker, stop. The cluster needs a separate recovery before
you upgrade it, and this documentation does not cover that recovery.

### Clusters whose config sets `clusterDomain`

This applies when you upgrade from a build that predates custom-domain support.
Those builds accepted `spec.network.clusterDomain` and ignored it, so every
cluster they initialized runs on `cluster.local`, whatever its config file says.

!!! warning "A mismatched clusterDomain stops the control plane from starting"
    After the upgrade, `stratum up` refuses to start a control plane whose
    config file sets a domain other than the one the cluster runs on. It fails
    with:

    `spec.network.clusterDomain "corp.internal" does not match this cluster's domain "cluster.local" recorded in /var/lib/stratum/pki/netconfig: the cluster domain cannot be changed after init; remove the field or set it to "cluster.local"`

    A CIDR that differs from the recorded one only produces a warning. A
    different domain is refused.

Before you upgrade, check the config file on every control plane (by default
`/etc/stratum/config.yaml`). If it sets `clusterDomain` to anything other than
`cluster.local`, remove the line or set it to `cluster.local`. The cluster keeps
running on `cluster.local` either way, because an existing cluster cannot change
its domain. Workers need no change: a worker takes the domain from the
`--cluster-domain` join flag, never from its config file.

A cluster initialized with a non-default `clusterDomain` cannot be rolled back
to a release that predates custom-domain support, because that release cannot
read or keep the domain the cluster records. A cluster on `cluster.local` rolls
back normally.

### Images loaded onto a node by hand

This applies when you upgrade from a build that predates the kubelet
pull-credential policy. Those builds left the kubelet on upstream's default,
which never checks an image the kubelet did not pull. The new build checks every
image outside the payload registry's namespace, as described in
[Payload images and kubelet's pull-credential check](../runtime/index.md#payload-images-and-kubelets-pull-credential-check).

After the upgrade, a pod whose image you loaded by hand, for example with
`ctr images import`, fails the next time its container starts on an airgapped
node. It fails with `ErrImagePull` if its `imagePullPolicy` is `IfNotPresent`, or
`ErrImageNeverPull` if it is `Never`. Before you upgrade, put those images'
archives in `/etc/stratum/images.d` on each node, as described in
[Images you stage on a node](../runtime/index.md#images-you-stage-on-a-node), or
push them to a registry the nodes can reach, through a
[registry mirror](../runtime/index.md#registry-mirrors) if they are airgapped.

The upgrade imports the archives in `/etc/stratum/images.d` that a node has not
imported yet, on every node, before it upgrades the first one. A node the
upgrade goes on to upgrade needs no restart of Stratum for them: their images
are exempt from the pull-credential check once that node's upgrade finishes.
On a node the upgrade leaves as it is, because it already runs this build, the
images are imported but become exempt only when the kubelet next starts, so
restart Stratum there as you would after staging an archive at any other time.
The import step is given 45 minutes on each node.

### Registries that containerd can block

This applies when you upgrade from a build whose containerd is older than 2.3.9,
or is a 2.4 release older than 2.4.4. `stratum version --components` prints a
build's containerd version. The new containerd limits where a registry can send
it during a pull, so some pulls that work today can fail after the upgrade, with
`destination policy:` in the containerd log. Ordinary public and private
registries and mirrors are not affected.

Before you upgrade, check whether any registry or mirror your nodes pull from:

- uses `https://` but returns `http://` redirect or token URLs
- is on a public address but keeps its token server or blob storage on a private
  one, including a dual-stack registry that mixes public IPv6 and private IPv4
- is on one kind of non-public address and sends containerd to another, such as
  from `10.0.0.0/8` to `100.64.0.0/10`
- is reached through `HTTPS_PROXY` while its token server or storage is private
  and listed in `NO_PROXY`
- serves images whose manifests list layer URLs on another server that are not
  `https://` on a public address

Fix those registries first.
[Pulls that containerd blocks](../runtime/index.md#pulls-that-containerd-blocks)
gives the fix for each, and a temporary setting for a registry you cannot fix in
time.

### SELinux confinement

This applies when you upgrade a cluster on Rocky Linux, RHEL or RLC from a
build that predates SELinux labelling. On a node whose host runs SELinux and has
the policy packages (see
[Required packages](../installation/index.md#required-packages)), the first
start of the new build does two things:

1. It registers Stratum's SELinux file contexts and relabels
   `/var/lib/stratum`, `/run/stratum` and `/opt/local-path-provisioner` once.
   On a node with many images this takes a while. It runs before containerd and
   the kubelet start again, within the 3 minutes the
   [supervisor restart](#the-supervisor-restart) allows.
2. It turns on containerd's SELinux labelling and restarts containerd. Running
   containers keep running, with the labels they started with.

From then on, every new pod runs as `container_t` with its own categories,
unless it is privileged (see [Containers](../installation/configuration.md#containers)).
A container process started before then shows a label without categories, such
as `system_u:system_r:spc_t:s0`, in `ps -eZ`.

#### Pods that mount a hostPath

A non-privileged pod that mounts a `hostPath` it did not get from Stratum is
denied it the next time it is recreated, unless the directory is labelled
`container_file_t`. Find such pods before you upgrade:

```console
$ kubectl get pods -A -o json | jq -r '.items[] | select([.spec.containers[].securityContext.privileged] | any | not) | select([.spec.volumes[]?.hostPath] | any) | .metadata.namespace + "/" + .metadata.name'
```

Label their directories, or set `spec.selinux: false` on the nodes that run
them, before you upgrade.

#### SELinux prerequisites

Before it drains any node, `upgrade --cluster` checks every Ready node that
still needs this build. It refuses to start, naming the nodes, when a node is
SELinux enforcing, or its profile requires SELinux, and one of these packages is
missing: container-selinux, policycoreutils, policycoreutils-python-utils or
libselinux-utils. Without them, Stratum's runtime and every container on the
node run unconfined. A profile that requires SELinux combined with
`spec.selinux: false` is refused too.

- Install the missing packages on the named nodes, or set `spec.selinux: false`
  in the node's config file, and re-run. A node whose profile requires SELinux
  has no opt-out. The refusal changes nothing.
- A permissive node without the packages is not refused. It is warned when it
  next starts.
- A NotReady node is not checked up front. If it needs this build and lacks the
  packages, it is cordoned and drained before its own upgrade refuses, and it
  stays cordoned. Bring it back, or check it by hand, before the run.
- The installed `stratum` that starts the rollout runs the check up front, and
  the staged `--from` binary runs it on each node. An older installed `stratum`
  runs no check up front, so a node is refused only at its own turn. An older
  staged binary cannot refuse at all.
- To find out before you start, run `sudo <from> upgrade --from <from> --check`
  on each node, with a `--from` from a release that has the check. Exit code
  `11` means the node is refused.
- `--dry-run` with `--cluster` does not run the check. On one node,
  `sudo /usr/local/bin/stratum upgrade --from <binary> --dry-run` does run it, and a node that
  needs the upgrade and fails it exits 11 instead of printing the plan.

#### AppArmor prerequisite

Where `kernel.apparmor_restrict_unprivileged_unconfined` is `1`, as on Ubuntu
26.04, `stratum up` gives Stratum's runc the AppArmor profile `runc` (see
[AppArmor](../installation/configuration.md#apparmor)). Before it drains any
node, `upgrade --cluster` checks on each node that still needs this build that
the upgrade binary can build that profile and compile it, loading nothing. A
node where it cannot, because `apparmor_parser` is missing or the profile does
not compile, is refused with exit code `11`, and its reason is relayed as a
`WARN` line.

- Install the `apparmor` package on that node, or fix what the reason names,
  and re-run. Setting the restriction to `0` in a file under `/etc/sysctl.d`
  also lets the node through, and turns that hardening off.
- Before you upgrade, add `signal (receive) peer=runc,` to each `Localhost`
  profile of your own that has `signal` rules, on every node that loads it.
  Once a node runs this build, runc stops containers as `runc`, and a pod
  under such a profile without the rule can no longer be deleted. The upgrade
  does not show it: the next rollout, or the next drain of that node, does.
  See "Localhost profiles" under
  [AppArmor](../installation/configuration.md#apparmor).
- Containers that started before the upgrade keep a stacked label. The drain
  recreates the node's ordinary pods; recreate DaemonSet and static pods as in
  [Recreating pods that still run unconfined](#recreating-pods-that-still-run-unconfined).

#### Recreating pods that still run unconfined

Pods that were already running stay unconfined until they are recreated. The
drain skips DaemonSet and static pods, so those are the ones left behind. After
any run that upgraded a node, even one that then stops with an error,
`upgrade --cluster` prints the full steps to
recreate them, with exact commands, and runs none of them.

Run them only once every node runs the new build. A pod recreated on a node
still on the old build starts unconfined, and when that node is upgraded later
the drain skips it again, so it stays unconfined. After a run that stopped with
an error, finish the upgrade first. In outline:

1. Restart Stratum's DaemonSets and your own with `kubectl rollout restart`,
   and wait on each with `kubectl rollout status`.
2. A DaemonSet with the `OnDelete` update strategy is not recreated by a
   restart, and `rollout status` refuses it. Delete its pods one at a time
   instead, and wait for each replacement to be Ready.
3. Reboot each control-plane node, one at a time, to recreate its static pods.
   Start only when every control-plane node is upgraded and Ready, and
   `sudo /usr/local/bin/stratum etcdctl endpoint health --cluster` reports every
   member healthy. Recover a control plane the upgrade halted on first.
4. Before you drain a control plane that runs a CoreDNS replica, check that
   another replica, not Terminating, is Running and Ready on another Ready node:
   `sudo /usr/local/bin/stratum kubectl -n kube-system get pods -l k8s-app=kube-dns -o wide`.
   If none is, get one serving there first.
   On a single-node cluster, cluster DNS is down from the drain until you
   uncordon the node.
5. Drain the node with `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`,
   reboot it, and wait for it to be Ready.
6. On that node, wait until `sudo /usr/local/bin/stratum etcdctl endpoint health --cluster`
   reports every member healthy and
   `sudo /usr/local/bin/stratum kubectl --server https://127.0.0.1:6443 get --raw /readyz`
   prints `ok`. Ready alone is not enough, because the kubelet can report
   through another API server while the node's own etcd is down.
7. Uncordon the node, unless you cordoned it before the drain, and go on to the
   next control plane.

#### Rolling back across SELinux labelling

`stratum rollback` to a build whose control-plane manifests predate running as
`spc_t` turns off containerd's SELinux labelling before it restores them, so the
restored control plane can still read its own data. Containers it starts are
then unconfined. Upgrading to such a build with `stratum upgrade --from` fails at
the etcd gate and rolls back. To go back that far, set `spec.selinux: false` and
restart Stratum first.

### Nodes that finalized a CA rotation on an earlier build

This applies to a cluster that ran `stratum certs rotate-ca` on a build that
verified kubelet serving certificates only under a hardened profile. That
rotation did not renew bootstrap-issued kubelet serving certificates. A worker,
or a control plane whose profile bootstraps its serving certificate, can still
serve one signed by the certificate authority (CA) the rotation dropped. The new
build's API servers verify kubelet serving certificates in every profile, so
`kubectl logs`, `exec` and `port-forward` to such a node fail from the first
control-plane upgrade until that node is upgraded.

`upgrade --cluster` probes every kubelet before it starts, `--dry-run`
included. It names the nodes whose serving certificate the cluster CA does not
sign, and any node it could not check. It warns rather than refuses, because the
upgrade repairs them: when an upgraded node's kubelet starts, it moves the
untrusted certificate aside and requests a new one, which the operator approves.
A node whose supervisor the upgrade does not restart keeps the old certificate
until Stratum next restarts there (`sudo systemctl restart stratum`).

### Clusters whose certificates carry system:masters

Releases before the `admin.conf` and `super-admin.conf` split issued `admin`,
`kube-vip` and `apiserver-kubelet-client` in `system:masters`. After the
upgrade, each control plane's first start of the new release creates the
bindings the new certificates need. It then reissues every leaf and restarts its
control-plane components, one control plane at a time, once the cluster upgrade
has released the maintenance lease. Expect one more restart of each control
plane's components shortly after the upgrade finishes.

Copies of `admin.conf` taken off a control plane before the upgrade keep
`system:masters` until they expire. Replace them with copies of the new
`admin.conf`, and rotate the cluster CA if the old ones must stop working
sooner. See
[Upgraded clusters and system:masters](../cluster-admin/hardening.md#upgraded-clusters-and-systemmasters).

### HA join tokens and the shared certs

This applies when you upgrade an HA cluster from a build that gave every join
token read access to `stratum-certs`, the encrypted shared CA material. The new
build lets only control-plane tokens read it.

- During the upgrade, mint control-plane tokens only on an upgraded controller.
  A token minted by the earlier release is not in the control-plane bootstrap
  group. Its join fails with `Forbidden` once an upgraded controller has
  narrowed the grant, and a controller joining with this release refuses it at
  its etcd member-add before then.
- While `stratum upgrade --cluster` runs, do not mint control-plane tokens or
  join controllers. The rollout holds the cluster maintenance lease for its
  whole run, so `token create --control-plane` and `certs rotate --rekey-shared`
  refuse and name it as the holder.

After the last controller is upgraded:

1. Narrow the grant by minting any token on an upgraded controller. Until then,
   worker tokens can still read an existing `stratum-certs`. The next real join
   token does this, and so does a short-lived worker token you never hand out:
   `sudo /usr/local/bin/stratum token create --ttl 1h`.
2. Check that a worker token is refused (`no`) and a control-plane token is not
   (`yes`). The second check prints `no` on a cluster that has never uploaded
   the shared certs, because no grant exists yet.

    ```console
    # /usr/local/bin/stratum kubectl auth can-i get secret/stratum-certs -n kube-system --as=system:bootstrap:probe --as-group=system:bootstrappers --as-group=system:bootstrappers:stratum:nodes

    # /usr/local/bin/stratum kubectl auth can-i get secret/stratum-certs -n kube-system --as=system:bootstrap:probe --as-group=system:bootstrappers --as-group=system:bootstrappers:stratum:nodes --as-group=system:bootstrappers:stratum:control-planes
    ```

3. If `sudo /usr/local/bin/stratum kubectl -n kube-system get secret stratum-certs` finds the
   Secret, re-key it with `sudo /usr/local/bin/stratum certs rotate --rekey-shared --yes`, so a
   copy read after the re-key is useless with the old key. Do this before you hand
   out a new certificate-key file. Re-keying invalidates any key file already
   copied, so a join in progress needs a fresh `--control-plane` token. Skip
   this step when there is no Secret, because re-keying would create one with
   no owner that is never garbage-collected.

These steps do not protect ciphertext a worker token already read together with
the certificate key that decrypts it. If you do not trust the worker tokens and
nodes from before the upgrade, rotate the CA with
`sudo /usr/local/bin/stratum certs rotate-ca --cluster --yes`. That replaces the cluster CA,
the front-proxy CA and the ServiceAccount signing key. It does not replace the
etcd CA key, or the secrets a profile shares between control planes, such as an
at-rest encryption key, which the same Secret carries. Stratum has no rotation
for those, so a cluster whose shared certs and certificate key may both have
leaked should treat those keys as compromised.

#### Rolling back join token access

`stratum rollback` does not restore the old grant, and the
earlier release does not widen it again. Its control-plane tokens are not in the
control-plane bootstrap group, so their joins fail with `Forbidden`. Once every
controller runs the earlier release, delete the binding. The next
`stratum token create --control-plane` recreates it the way that release
expects, which gives worker tokens read access to `stratum-certs` again:

```console
# /usr/local/bin/stratum kubectl -n kube-system delete rolebinding stratum:certs-reader
```

### Node client certificate approval

Earlier releases bound `stratum-csr-autoapprove` to every worker join token, so
the controller-manager approved any node client certificate a token asked for,
including one naming a node that already existed. This release keeps that
binding with no subjects. The operator approves a worker's first client
certificate only for a node name no other node holds. Every upgraded controller
empties the binding when it starts, whether or not it runs an operator.

During the upgrade, mint join tokens on an upgraded controller, and join new
workers once an upgraded control plane runs the operator. Until then a worker's
certificate request stays pending.
[Check the request](../installation/index.md#check-a-request-before-you-approve-it),
then approve it by hand with `stratum kubectl certificate approve <csr>`.

#### Rolling back node certificate approval

`stratum rollback` leaves the binding empty, and the earlier
release does not grant it again, because it treats an existing binding as
already set up. New workers then wait for you to approve their certificate
requests by hand. To return to the earlier behaviour, restore the subject.

!!! warning "Restoring the subject lets any worker token claim any node name"
    With the subject restored, every worker join token can claim any node
    name again, including an existing node's.

```console
# /usr/local/bin/stratum kubectl patch clusterrolebinding stratum-csr-autoapprove --type=json -p '[{"op":"add","path":"/subjects","value":[{"kind":"Group","apiGroup":"rbac.authorization.k8s.io","name":"system:bootstrappers:stratum:nodes"}]}]'
```

### HelmCharts that take values from Secrets

This release adds `spec.valuesSecrets` to `HelmChart` (see
[Values from Secrets](../cluster-admin/hardening.md#values-from-secrets)).
Earlier releases do not know the field. Their operator does not read the
Secrets, so it upgrades such a chart without their values, and their CRD does
not declare the field, so the API server drops it.

- During the upgrade, an operator leader still on the earlier release does
  this to every `HelmChart` that names `spec.valuesSecrets`. Add the field only
  once every control plane runs this release.
- Rolling back below this release does the same, and rolling forward again
  does not bring the field back. Before you roll back, move the values a chart
  must keep into `spec.valuesContent` or `spec.set`, where anyone who can read
  the `HelmChart` can read them, or reapply `spec.valuesSecrets` after rolling
  forward.

### Node labels a node can no longer declare

This applies when a node declares `failure-domain.beta.kubernetes.io/zone`,
`failure-domain.beta.kubernetes.io/region` or `beta.kubernetes.io/instance-type`,
in a control plane's `spec.node.labels` or a worker's saved `--node-label`. Earlier
builds accepted them. The API server's NodeRestriction does not let a node set
them on itself, so this release refuses them.

!!! warning "A node that declares one of these labels does not come back"
    After the upgrade, a control plane whose config file declares one fails its
    config check at start:

    ``node label failure-domain.beta.kubernetes.io/zone is in a namespace a node may not label itself with (the API server's NodeRestriction); label the Node from a control plane with `stratum kubectl label node` instead``

    A worker that saved one refuses to restart, including when
    `stratum.service` starts it after a reboot:

    `worker restart: the labels this worker saved: …; replace them with --node-label or remove them with --clear-node-labels; nothing was saved`

Before you upgrade, check the config file on every control plane (by default
`/etc/stratum/config.yaml`), and move these keys in `spec.node.labels` to
`topology.kubernetes.io/zone` or `topology.kubernetes.io/region`; set an
instance type from a control plane with `stratum kubectl label node`. On a
worker that saved one, restart it after the upgrade with `--node-label` giving
the labels it should keep, or with `--clear-node-labels`.

### Cilium policies that v1.20.6 rejects

This applies when you upgrade from a build whose Cilium is older than v1.20.6.
`stratum version --components` prints a build's Cilium version. Cilium v1.20.6
rejects a `CiliumNetworkPolicy` or `CiliumClusterwideNetworkPolicy` when any
rule in it has one of these forms:

- **`endPort`:** the `endPort` is lower than `port`, or sits beside a named port,
  such as `port: http`.
- **`ICMP type`:** the `type` is a number in quotes, such as `type: "8"`, a number
  above 255, or a negative number.
- **`CIDR`:** a CIDR is not written in standard form.

!!! warning "A rejected policy stops being enforced, and the upgrade can still succeed"
    Cilium drops the whole policy, including its valid rules, its egress rules
    and its deny rules. A workload that no other policy selects can then become
    open to all traffic. `stratum upgrade` does not check for these policies. In
    a single-node test it exited 0, and afterwards every port probed to or from
    the affected workloads was open unless another policy blocked it.

Before you upgrade, list the policies to fix with this pre-upgrade command. It
needs `jq`, and permission to list both kinds across the cluster. Each line ends
with `endPort`, `ICMP type` or `CIDR`, for the forms above. It prints
nothing when it finds none. If it prints an error, the check did not run, even if
it exits 0:

```console
$ kubectl get cnp,ccnp -A -o json | jq -r '.items[] | "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name)" as $p | [.. | objects | (.toPorts[]?.ports[]? | select((.endPort // 0) > 0 and ((.port|tostring|test("^[0-9]+$")|not) or ((.port|tonumber) > .endPort))) | "endPort"), (.icmps[]?.fields[]?.type | select(if type == "string" then test("^[0-9]+$") else . < 0 or . > 255 end) | "ICMP type"), ((.fromCIDR[]?, .toCIDR[]?, ((.fromCIDRSet[]?, .toCIDRSet[]?) | .cidr, .except[]?)) | strings | select(test("(^|[.:])0[0-9]+\\.|\\.0[0-9]|/0[0-9]|[0-9a-fA-F]{5}")) | "CIDR")] | unique[] | "\($p): \(.)"'
```

Cilium reads a port with a leading zero as octal (`0100` is 64), but this command
reads it as decimal, so check any such port by hand before you change it.

The command finds every form we know of, not every possible one. That is why the
check after the upgrade still matters.

Next, follow
[Check for rejected policies](#check-for-rejected-policies). When Cilium has
rejected an edit, it can still be enforcing an older version. Once that check
prints nothing, and before you change any other policy, save a copy of all of
them:

```console
$ kubectl get cnp,ccnp -A -o yaml > policies-before.yaml
```

Do not overwrite this file once you start editing, and keep it after the upgrade.
You need it before any later rollout of pods that use a port name: see
[Later rollouts of pods that use a port name](#later-rollouts-of-pods-that-use-a-port-name).

Fix each listed policy in the manifest or chart it comes from. Change only the
entries that match a row below. Leave everything else in the policy as it is, with
one exception: before you change a named port under `ingress` or `ingressDeny`, read
[A named port shared with a deny](#a-named-port-shared-with-a-deny).

| Entry to change | Fix | Effect, compared with Cilium v1.20.5 |
|---|---|---|
| `endPort` lower than `port` | Omit `endPort`. | Same access |
| Named port under `egress` or `egressDeny` | Keep the name and omit `endPort`. | Same access |
| Named port under `ingress` | Keep the name and omit `endPort`. | Narrower: only the named port stays open. If a deny uses the same name, this can shrink that deny too: see [A named port shared with a deny](#a-named-port-shared-with-a-deny) first. |
| Named port under `ingressDeny` | Only if no other `ingress` or `ingressDeny` entry on the same pods uses the name: keep the name and omit `endPort`. If the lowest number any selected pod gives the name is below `endPort`, also add an entry to the same rule with that number as `port`, the old `endPort` and the same `protocol`, if one is set. Make both changes in one edit. | Same or broader block. This can block traffic that worked before, including UDP if you omitted `protocol`. Test required connections before upgrading. Without the added entry, the rest of the range opens. |
| ICMP `type` as a number in quotes | Remove the quotes. | Same access |
| ICMP `type` above 255 | See [ICMP types above 255](#icmp-types-above-255). Two obvious edits open traffic. | Same access, for the edits given there |
| Negative ICMP `type` | Write `0` and keep `family` as it is. | Same access: both match **all** ICMP types of that `family`, or of IPv4 if it is not set. |
| A CIDR that is not in standard form | In one edit, write every CIDR in the policy in standard form, without extra zeros, such as `10.0.0.0/8`. Do this before, or together with, any other change to the policy. Change nothing else for this fix. | Same access, for a policy Cilium accepts today. For one it already rejected, this can change what is enforced: see [Check for rejected policies](#check-for-rejected-policies). |

Single-node tests covered all four `endPort` fixes. The ingress deny test included the
numeric entry. Skipping it when the lowest port is at or above `endPort` was not
tested. They tested an `endPort` lower than `port` under `ingress` only. These
fixes were not tested on versions before v1.20.5. For a port name shared with a
deny, Cilium v1.20.3 and v1.20.4 were compared on the policy engine only, not on
a cluster.

On two arm64 nodes, the ICMP fixes kept ping and TCP access the same for `ingress`
rules. Under `ingressDeny`, only the `{}` fix was tested there. These were checked
on the v1.20.5 and v1.20.6 policy engines, but not on a cluster:

- deleting one type from a rule that has others
- changing a negative type to `0` under a deny
- ICMPv6
- the CIDR fix

#### ICMP types above 255

Cilium v1.20.5 accepts an ICMP `type` above 255, but it matches no ICMP traffic. To
keep the same access:

- If the rule's `icmps` also has a type of 255 or lower, delete only the types
  above 255. Delete any `icmps` entry that has no types left.
- Otherwise, replace the whole rule with `{}`. This works under `ingress`,
  `ingressDeny`, `egress` and `egressDeny`.

Other edits change access:

- **Deleting only the `icmps` lines:** an `ingress` or `egress` rule then allows
  every port for its peers. An `ingressDeny` or `egressDeny` rule blocks all their
  traffic.
- **Deleting the policy's only rule for a direction:** if no other policy covers
  that direction, it is then open to everyone.

If you write the type you meant instead, the rule starts to allow or deny that
type.

Under `egress` and `egressDeny`, `{}` was checked on the policy engines only, not
with cluster traffic.

#### Check for rejected policies

`False` under `VALID` does not always mean that Cilium rejected a policy. Stratum
turns off Cilium's mutual authentication, so a policy that uses `authentication`
always shows `False`, even while Cilium enforces it. That alone is no reason to
restore the policy or hold the upgrade. Use these steps instead:

1. Check that the Cilium operator is ready. It writes this status, so a rejection
   does not show while it is stopped:

    ```console
    $ kubectl -n kube-system get deploy cilium-operator
    $ kubectl -n kube-system get pod -l io.cilium/app=operator
    ```

    `1/1` under `READY` is a pass, and is normal on Stratum. If the first command
    shows `0/0` or `0/1`, stop: get the operator ready before you go on. From the
    second, note the pod's name and its `RESTARTS` count.

2. With the operator ready, wait at least a minute. Then run both commands in
   step 1 again. If the operator is not still `1/1`, or its pod name or `RESTARTS`
   count has changed, start again from step 1. Otherwise, list the policies that
   Cilium rejected, with the reasons.

    Wait again after every policy edit, operator restart or upgrade. Until the
    operator checks the latest version of a policy, its old result stays, and that
    can look the same as a pass. A minute was enough in testing, but it is not a
    guarantee. It may be too short when Cilium rejects thousands of policies.

    The command needs `jq`, and leaves out the `authentication` message. It prints
    nothing when it finds no rejected policies. If it prints an error, the check
    did not run:

    ```console
    $ kubectl get cnp,ccnp -A -o json | jq -r '.items[] | "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name)" as $p | (first(.status.conditions[]? | select(.type=="Valid")) // {status: "False", message: "not validated yet"}) | select(.status != "True") | .message | split("\n")[] | select(test("^mutual auth feature is disabled but an (ingress|egress) auth rule is defined in policy$") | not) | "\($p): \(.)"'
    ```

    If it prints `not validated yet` for a policy, wait and rerun the command.

3. For each policy it prints a reason for, count the matches on every Cilium
   agent. Replace `NAME` and `NAMESPACE`. For a `CiliumClusterwideNetworkPolicy`,
   use `ccnp` and leave out `-n NAMESPACE`. You need permission to list pods and
   `exec` in `kube-system`:

    ```console
    $ uid=$(kubectl get cnp NAME -n NAMESPACE -o jsonpath='{.metadata.uid}')
    $ for p in $(kubectl -n kube-system get pod -l k8s-app=cilium -o name); do echo "$p $(kubectl -n kube-system exec $p -c cilium-agent -- cilium-dbg policy get -o json | grep -c "$uid")"; done
    ```

    If either command prints an error, do not use the counts: an agent that could
    not be read also shows 0. Fix the error, such as missing access to that agent,
    and rerun both commands. Do not restart Cilium or upgrade until every agent
    can be read.

    Restoring or correcting a policy can start blocking traffic on any node whose
    agent shows 0, even if other agents are above 0. Check required connections
    first.

    - **Any agent above 0:** that agent still enforces an older, accepted version
      that `kubectl get` does not show. Restore that revision with its original
      selectors, rules and `endPort` values intact. If you cannot identify it,
      stop: these steps do not cover that case. Do not repair the policy by
      editing only the broken rule, which can open traffic that the older version
      denies. A Cilium agent restart drops the older version and opens what it
      denied, so restore the accepted revision promptly.
    - **Every agent 0:** nothing from the policy is enforced. Restore an accepted
      revision if you have one. Otherwise correct the policy or delete it.
      If the pre-upgrade command listed it with `CIDR`, fix that in the same edit.

4. Repeat steps 1 and 2, including the wait, until step 2 prints nothing.

Before the upgrade, these steps do not show what Cilium v1.20.6 will reject. Run
the pre-upgrade command for that, and treat the policies it lists the same whether
or not they use `authentication`.

An `authentication` rule with `mode: required` does not let its traffic through: in
testing, Cilium dropped the ingress traffic that such a rule should allow. A rule
with `mode: disabled` lets its traffic pass.

These steps were tested on arm64 with Cilium v1.20.5 and v1.20.6. They were not
tested on amd64, with HA control planes, with egress traffic, or with a rejected
edit to a `CiliumClusterwideNetworkPolicy`. Rollback was not tested with an
`authentication` policy.

#### A named port shared with a deny

Cilium v1.20.3 to v1.20.5 can apply the `endPort` from one named entry to every
`ingress` and `ingressDeny` entry with the same name on the same pods, even in
another policy. If you remove it from one entry, a deny elsewhere can shrink.
When any of those entries has an `endPort` and any of them is under
`ingressDeny`, follow the steps below for that name. Do not use the `ingressDeny`
row in the table: its single edit is only for a name that no other entry shares.

The pre-upgrade command does not list valid entries. Search all your
`CiliumNetworkPolicy` and `CiliumClusterwideNetworkPolicy` objects for
`ingressDeny` entries with that name.

Do not edit any existing `ingress` or `ingressDeny` entry for that name yet. In
these steps, "the highest `endPort`" means the highest across all `ingress` and
`ingressDeny` entries with that name on those pods, even if it comes from an
allow.

1. Find every `ingressDeny` rule with a named entry for that name, where the
   lowest number any selected pod gives the name is below the highest `endPort`.
   For each one, write one new policy in a file, `new-denies.yaml`:
    - Use the same `kind` and namespace as the policy that holds the rule, and a
      name that is not in use.
    - Copy the rule's `endpointSelector` or `nodeSelector`, its
      `enableDefaultDeny` if set, and every `from…` field exactly.
    - Under `toPorts`, add one entry for each named entry of that name. Set `port`
      to that lowest number, `endPort` to the highest `endPort`, and `protocol` to
      that entry's, if set.
2. Run `kubectl create -f new-denies.yaml`. Use `create`, not `apply`: it fails if
   a name is taken.
3. Save the script below as `check.sh` and run `bash check.sh new-denies.yaml`.
   Continue only if the last line is `SAFE to remove endPort` and every node shows
   a `has` line for every new policy.
4. Remove `endPort` from the named entries for that name in your existing
   policies. Add nothing else to them.

If no rule needs a new policy, skip to step 4.

Keep the new policies: they now deny the range. Do not edit them. To correct one,
create a replacement under a new name and put it in the file in place of the old
one. Delete the old one only after step 4.

The new policies can block traffic that worked before, including UDP if an entry
sets no `protocol`. Test required connections before upgrading.

The check matters because a Cilium agent can process the removal before the new
deny. The range is then open on that node until the agent catches up. The check
only reads from the cluster.

- Only `SAFE to remove endPort` is a pass.
- The check reads only the file, so every new policy must be in it.
- `MISSING` means that node's agent does not have the policy. Wait and rerun the
  check. If it stays, first follow
  [Check for rejected policies](#check-for-rejected-policies), because a
  restart drops any older version still enforced. Then restart the Cilium pod on
  that node and rerun the check.
- If a node joins or an agent restarts during or after the check, rerun it before
  step 4.
- A node that is not `Ready` fails the check. A node that has just become
  unreachable can make it hang: press Ctrl-C and treat it as not safe.
- You need permission to get both policy kinds, to get and list nodes, and to list
  pods and `exec` in `kube-system`.

```bash
#!/usr/bin/env bash
# Usage: bash check.sh new-denies.yaml   (the file you created the new numeric deny policies from)
# Run before removing any endPort. Read-only: nothing is created or changed.
fail() { echo "NOT SAFE: $*"; exit 1; }

inpod=$(cat <<'POD'
set -euo pipefail
input=$(cat)
have=$(timeout 30 cilium-dbg policy get -o json)
out=$(printf '%s\n%s\n' "$input" "$have" | jq -rs '
  def id: "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name)";
  def ranges: [(.spec // empty, .specs[]?) | .ingressDeny[]?.toPorts[]?.ports[]?
    | select((.endPort // 0) > 0 and (.port | test("^[0-9]+$"))) | "\(.protocol // "ANY") \(.port)-\(.endPort)"] | join(", ");
  (.[0] | if .kind == "List" then .items else [.] end) as $live
  | .[1:-1] as $file
  | [.[-1].policy | fromjson | .[].Labels[]? | select(.key == "io.cilium.k8s.policy.uid") | .value] as $agent
  | if ($live | length) != ($file | length) then "REFUSE the cluster and the file do not list the same policies" else
    $live[] | . as $p | id as $id
    | [$file[] | select(.kind == $p.kind and .metadata.name == $p.metadata.name
        and (.metadata.namespace // $p.metadata.namespace) == $p.metadata.namespace)] as $f
    | if .metadata.generation != 1 then "REFUSE \($id): edited after it was created; create it again under a new name"
      elif ($f | length) != 1 or $f[0].spec != .spec or $f[0].specs != .specs then "REFUSE \($id): differs from the file"
      elif ranges == "" then "REFUSE \($id): has no numeric ingressDeny range"
      elif (.metadata.uid | IN($agent[])) | not then "MISSING \($id)"
      else "has \($id) (\(ranges))" end
    end')
[ -n "$out" ] || { echo "nothing to check"; exit 1; }
if grep -E '^(REFUSE|MISSING)' <<<"$out"; then exit 1; fi
rev=$(jq .revision <<<"$have")
timeout 90 cilium-dbg policy wait "$rev" --max-wait-time 60 >/dev/null
echo "$out"; echo "all endpoints at revision $rev"
POD
)

[ -f "${1:-}" ] || fail "give the file you created the new deny policies from"
file=$(kubectl create --dry-run=client -f "$1" -o json) || fail "cannot read $1"
live=$(kubectl get -f "$1" -o json) || fail "a policy in $1 is not in the cluster, or cannot be read"
nodes=$(kubectl get nodes -o name) && [ -n "$nodes" ] || fail "cannot list nodes"
bad=0
for node in $nodes; do
  node=${node#node/} out=
  ready=$(kubectl get node "$node" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}')
  if [ "$ready" != True ]; then printf 'FAIL %s: node is not Ready\n' "$node"; bad=1; continue; fi
  pod=$(kubectl -n kube-system get pod -l k8s-app=cilium --field-selector "spec.nodeName=$node" -o name)
  if [ -n "$pod" ] && out=$(printf '%s\n%s\n' "$live" "$file" | kubectl -n kube-system exec -i "$pod" -c cilium-agent -- bash -c "$inpod" 2>&1); then
    printf 'ok   %s: %s\n' "$node" "$out"
  else
    printf 'FAIL %s: %s\n' "$node" "${out:-no Cilium agent pod}"; bad=1
  fi
done
[ $bad = 0 ] || fail "do not remove endPort"
echo "SAFE to remove endPort"
```

These steps were tested on the Cilium v1.20.5 and v1.20.6 policy engines, and on
two arm64 nodes upgraded from v1.20.5 to v1.20.6 with the new policies in place.
Cilium v1.20.3 and v1.20.4 were compared on the policy engine only, not on a
cluster. The check was tested with a lag forced on one node. A gap between
healthy agents was not reproduced.

The deny steps, here and in the next section, were not tested on amd64, with HA
control planes or with UDP traffic. Later rollouts and rollback were not tested
with a `CiliumClusterwideNetworkPolicy` as the new deny.

#### Later rollouts of pods that use a port name

The upper bound for a port name is the highest `endPort` beside that name in any
`ingress` or `ingressDeny` entry in `policies-before.yaml`, whichever pods the
entry selects.

Before you roll out pods that an `ingressDeny` rule with that name selects, and
that give the name a number lower than the upper bound, deny the range first. Do
this whether or not other entries share the name, and even if running pods
already use the same number:

1. For each of those rules, write a new policy in a new file, `later-denies.yaml`.
   Build it as in step 1 of
   [A named port shared with a deny](#a-named-port-shared-with-a-deny), but set
   `port` to the lowest number that the new pods the rule selects give the name,
   and `endPort` to the upper bound. The new policy also applies to pods already
   running that the rule selects, so it can block traffic that works today. Test
   required connections.
2. Run `kubectl create -f later-denies.yaml`, then
   `bash check.sh later-denies.yaml` with the script from that section. If it
   prints `MISSING`, follow
   [Check for rejected policies](#check-for-rejected-policies) before you
   restart a Cilium pod.
3. Roll out the pods only after the last line is `SAFE to remove endPort` and
   every node shows a `has` line for every new policy. If a node joins or an agent
   restarts before the rollout, rerun the check first.

Optional: the upper bound can block more than Cilium v1.20.5 did. To narrow it for
one `ingressDeny` rule, leave out the entries that select none of the new pods
that rule selects. Use the result for that rule in the comparison and in step 1.

#### Before and after the upgrade

Upgrade only when both of these are true:

- The [pre-upgrade command](#cilium-policies-that-v1206-rejects) lists nothing
  except policies you checked by hand and found valid.
- In [Check for rejected policies](#check-for-rejected-policies), the
  operator is ready and the command in step 2, run after the wait, prints
  nothing.

You need both. The pre-upgrade command reads the latest edit, so it can miss a
policy whose older version is still enforced. The upgrade restarts Cilium, which
drops that older version. If you change a policy, rerun both, and wait again
before step 2.

After the upgrade, wait until both the Cilium agents and the operator have rolled
out:

```console
$ kubectl -n kube-system rollout status ds/cilium
$ kubectl -n kube-system rollout status deploy/cilium-operator
```

Then follow [Check for rejected policies](#check-for-rejected-policies) again.
Start the wait in step 2 only now: results from the older Cilium stay until the
new operator checks each policy, and a finished rollout does not show that it has.

A policy that Cilium v1.20.6 rejected shows a reason such as
`endPort must be greater than or equal to port`,
`endPort cannot be used with a named port` or
`ICMP type name 8 not valid for family IPv4`. Fix the policy, and Cilium enforces
it again without a restart.

If you cannot fix it at once, you can roll back. In a single-node test, that
restored enforcement only of policies whose latest edit Cilium had accepted before
the upgrade. A policy with an edit already rejected by then stayed open. A
rollback can be refused, so read
[Roll back a node](../cluster-admin/upgrades.md#roll-back-a-node) first.
