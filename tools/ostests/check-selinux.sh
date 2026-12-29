#!/usr/bin/env bash
# Checks the SELinux confinement of a cluster provision.sh brought up, on every
# node where SELinux is enabled, and fails on any SELinux denial that involves
# Stratum since boot.
#
# Usage: tools/ostests/check-selinux.sh
#   $CLUSTER_NAME   the run provision.sh brought up
#   $OUT            provision.sh's per-cluster dir (default _output/ostests/$CLUSTER_NAME)
#   $PROVISION_BACKEND, or $BACKEND_FILE to source a backend directly
#   $DIAG_DIR       where a failed CoreDNS wait leaves its diagnostics (default
#                   $REPO/_output/selinux-diag/$CLUSTER_NAME), owner-only
#   $DIAG_TIMEOUT   seconds each diagnostic dump may take (default 90)
#   $DIAG_BUDGET    seconds all the dumps together may take (default 900); the
#                   dumps left when it passes are skipped and marked
#   $BRANCH         the branch under test; release-1.35 does not confine
#                   containers, so the two confinement assertions are skipped
#
# Per node: containerd and the kubelet run as container_runtime_t (stratum up
# itself is started over SSH here, not by systemd, so it keeps the session's
# domain); on a controller etcd and kube-apiserver run as spc_t; CoreDNS's
# upstream directory is container_ro_file_t; Stratum's containerd binary is
# labelled container_runtime_exec_t; containerd's config sets
# enable_selinux = true; every process a containerd shim started runs as
# container_t or spc_t. Cluster-wide: every CoreDNS process runs as
# container_t with its own categories, a local-path PVC binds on a
# container_file_t volume, and a container that re-opens /dev/stderr runs to
# completion on every SELinux node. Last,
# once everything above has run, no node has an AVC, USER_AVC or SELINUX_ERR
# record since boot that names a container, kubelet or Stratum type or path.
# A node with SELinux disabled is skipped, and a cluster with none passes.
set -euo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
: "${CLUSTER_NAME:?CLUSTER_NAME is required — it names the run provision.sh brought up}"
OUT=${OUT:-$REPO/_output/ostests/$CLUSTER_NAME}
BACKEND_FILE=${BACKEND_FILE:-$REPO/tools/ostests/backends/${PROVISION_BACKEND:-gcp}.sh}
DIAG_DIR=${DIAG_DIR:-$REPO/_output/selinux-diag/$CLUSTER_NAME}
DIAG_TIMEOUT=${DIAG_TIMEOUT:-90}
DIAG_BUDGET=${DIAG_BUDGET:-900}
K="/var/lib/stratum/bin/kubectl --kubeconfig /var/lib/stratum/kubeconfig/admin.conf"

log() { echo "check-selinux: $*" >&2; }
die() { echo "check-selinux: $*" >&2; exit 1; }

# The diagnostics' time limits feed shell arithmetic, where 0.5, 090 or a word
# aborts it, and set -u can take the whole run with it: anything but a plain
# decimal integer is replaced by the default before it gets there.
seconds='^(0|[1-9][0-9]{0,5})$'
[[ $DIAG_TIMEOUT =~ $seconds ]] || { log "DIAG_TIMEOUT='$DIAG_TIMEOUT' is not a whole number of seconds — using 90"; DIAG_TIMEOUT=90; }
[[ $DIAG_BUDGET =~ $seconds ]] || { log "DIAG_BUDGET='$DIAG_BUDGET' is not a whole number of seconds — using 900"; DIAG_BUDGET=900; }

[[ -r $OUT/nodes ]] || die "no node list at $OUT/nodes (run provision.sh first)"
[[ -r $BACKEND_FILE ]] || die "no backend at $BACKEND_FILE"
# shellcheck source=/dev/null
source "$BACKEND_FILE" || die "backend $BACKEND_FILE failed to load — see the error above"
# shellcheck source=tools/ostests/selinux-lib.sh
source "$REPO/tools/ostests/selinux-lib.sh"

# release-1.35 ships without confinement, and the weekly harness stays at main,
# so it cannot assume main's contract. shortcut: branch name hard-coded, drop
# it when release-1.35 retires.
CONFINED=1
[[ ${BRANCH:-} == release-1.35 ]] && CONFINED=0

fails=0
fail() { log "FAIL $*"; fails=$((fails + 1)); }

ROLES=() HANDLES=()
while read -r role handle _; do
  [[ -n $handle ]] || continue
  ROLES+=("$role") HANDLES+=("$handle")
done <"$OUT/nodes"
(( ${#HANDLES[@]} > 0 )) || die "no nodes in $OUT/nodes"

# redact: the diagnostics are copied off the runner (upload-diag.sh) with
# nothing else masking them, and stratum's own log and journal can carry a join token or certificate-key from
# `stratum up`'s argv, or a kubeconfig, service-account token, Authorization
# header or private key from a describe or a log line. Same two layers as
# provision.sh's token dump: flag- and key-keyed rules, then the secrets' own
# shapes (bootstrap token, 64-hex key, JWT, PEM block). A container or image id
# has the key's shape, so 64 hex keep their first 12, enough to match log lines
# and too few to use as a key. Plain awk and sed -E only, so GNU and BSD read
# them alike. After a credential key and its colon the
# rest of the line goes, whatever it holds: a value's quoting cannot be relied
# on. A PEM block is several lines, and logs can interleave two: the awk stage
# counts the open ones, leaves a marker where the first began and drops every
# line until the last has ended, so one with no END line drops everything after
# it, which fails closed. A keyed value can also be a YAML block (token: | or >)
# over several lines. Components prefix and interleave their lines, so where
# such a value ends cannot be told: the awk stage drops everything after the line
# that starts it, and says so in the last line, which the node's tail keeps. A
# double-quoted value with no closing quote on its line goes the same way.
# Escaped into one line (\n in a quoted klog msg or any containerd field), the
# value is all in that record, which alone goes. It also runs on the node (see
# last_lines), so it may use nothing but awk and sed. LC_ALL=C: a byte that is
# not valid in the session's locale must not get a line past the rules.
redact() {
  LC_ALL=C awk '
    dropping { next }
    {
      was = depth + 0; begun = 0; rest = $0
      while (match(rest, /-----(BEGIN|END) [A-Z ]*PRIVATE KEY-----/)) {
        if (substr(rest, RSTART + 5, 1) == "B") { depth++; begun = 1 } else if (depth) depth--
        rest = substr(rest, RSTART + RLENGTH)
      }
    }
    /(client-key-data|client-certificate-data|token)[\\"\047]*[ \t]*:[ \t]*[|>][-+0-9]*[ \t]*(#[^\\]*)?\\+[rn]/ {
      if (!was) print "[REDACTED RECORD: a credential block in escaped text]"
      next
    }
    /(client-key-data|client-certificate-data|token)[\\"\047]*[ \t]*:[ \t]*[|>][-+0-9]*[ \t]*(#.*)?("( .*)?)?\r?$/ {
      starts = 1
    }
    /(client-key-data|client-certificate-data|token)[\\"\047]*[ \t]*:[ \t]*"(\\.|[^"\\])*\\?\r?$/ {
      starts = 1
    }
    begun && !was {
      if (depth) $0 = "[REDACTED PRIVATE KEY]"
      else sub(/-----BEGIN [A-Z ]*PRIVATE KEY-----.*-----END [A-Z ]*PRIVATE KEY-----/, "[REDACTED PRIVATE KEY]")
    }
    !was { print }
    starts {
      print "[REDACTED: the rest of this log was dropped at a multi-line credential value]"
      dropping = 1
    }
  ' | LC_ALL=C sed -E -e 's/--token[ =][^ ]*/--token REDACTED/g' \
         -e 's/--certificate-key[ =][^ ]*/--certificate-key REDACTED/g' \
         -e 's/(client-key-data|client-certificate-data|token)[\\"'"'"']*[[:space:]]*:.*/\1: REDACTED/' \
         -e 's/[Bb][Ee][Aa][Rr][Ee][Rr] +[^ "'"'"',]+/Bearer REDACTED/g' \
         -e 's/eyJ[A-Za-z0-9_-]{10,}(\.[A-Za-z0-9_-]*)*/REDACTED/g' \
         -e 's/[a-z0-9]{6}\.[a-z0-9]{16}/REDACTED/g' \
         -e 's/([0-9a-f]{12})[0-9a-f]{52}/\1-REDACTED/g'
}

# last_lines <n> <command>: a node command that redacts the whole output of
# <command> on the node and only then keeps its last <n> lines. Cut first, and a
# cut inside a PEM block drops the BEGIN line that redact looks for, leaving the
# key body.
last_lines() {
  printf '%s\n%s 2>&1 | redact | tail -n %d' "$(declare -f redact)" "$2" "$1"
}

# dump <file> <heading> <handle> <command>: append a heading and the command's
# stdout and stderr, bounded and redacted on their own, to the report. Each
# command is its own redact input, so a dropped rest (a credential block, or a
# PEM block with no END line) ends with that one output and takes no later
# section of the report.
# A dump gets no longer than what is left until DIAG_END, and none once that has
# passed: the report says so instead.
dump() {
  local file=$1 heading=$2 left
  shift 2
  left=$((DIAG_END - SECONDS))
  {
    echo "### $heading" 2>/dev/null # a failed write is reported by the filter below
    if ((left <= 0)); then
      echo "skipped: the ${DIAG_BUDGET}s deadline for the whole collection passed" 2>/dev/null
    else
      ((left < DIAG_TIMEOUT)) || left=$DIAG_TIMEOUT
      # the command's own status is ignored, redact's is kept: a write that fails warns
      { bounded "$left" backend_ssh "$@" </dev/null 2>&1 || true; } | redact
    fi
  } >>"$file" 2>&1 || log "cannot write $file"
}

# fresh <report>: an empty owner-only file under umask 077, in place of whatever
# file or symlink had the name, so no old mode or link target is written through.
fresh() { rm -f -- "$1" 2>/dev/null && : >"$1"; }

# coredns_diag: what a CoreDNS wait that timed out needs to be explained after
# the cluster is gone: where each pod ran, why one is not Ready, what CoreDNS
# itself logged, and what each node's stratum log and audit log say. Best effort: a dump that fails, an
# unwritable $DIAG_DIR included, must not stop the checks after it, so the
# caller runs this under `||` (which suspends set -e inside it) and every
# write below is guarded as well. Every dump has a deadline of its own, so a
# hung API server or node costs one report, not the dumps after it; the whole
# collection has one too, so several cannot hold up the upload or the teardown.
# Everything goes through redact, stderr included.
coredns_diag() {
  local handle c f kc="timeout 60 $K --request-timeout=20s" DIAG_END=$((SECONDS + DIAG_BUDGET))
  # redaction has known gaps: other local users get neither the directory nor a report
  umask 077
  # -L does not see a symlink spelled link/ or link/., so strip those first; a
  # path ending in .. names a directory it does not spell, and is refused.
  local d=$DIAG_DIR
  while [[ $d == */ || $d == */. ]]; do d=${d%.}; d=${d%/}; done
  { [[ -n $d && $d != .. && $d != */.. && ! -L $d ]] && mkdir -p "$d" && [[ -O $d ]] && chmod 700 "$d"; } \
    || { log "cannot create or secure $DIAG_DIR — no diagnostics"; return 0; }
  DIAG_DIR=$d
  log "CoreDNS diagnostics in $DIAG_DIR"
  f=$DIAG_DIR/coredns.txt
  # Each report is isolated from the others: one that cannot be opened is
  # skipped, and the rest are still written.
  if fresh "$f"; then
    # --tail: with a selector kubectl shows 10 lines a container. --ignore-errors:
    # one with no previous run must not end the output for the ones after it.
    local logs="-n kube-system logs -l k8s-app=kube-dns --all-containers --prefix --ignore-errors --tail=200"
    for c in "-n kube-system get deploy,rs,pods -o wide" "-n kube-system describe pods -l k8s-app=kube-dns" "$logs" "$logs --previous" "-n kube-system get events --sort-by=.lastTimestamp" "get nodes -o wide"; do
      dump "$f" "kubectl $c" "$cp1" "$kc $c 2>&1"
    done
  else
    log "cannot write $f"
  fi
  for handle in "${HANDLES[@]}"; do
    f=$DIAG_DIR/node-${handle//[^A-Za-z0-9._-]/_}.txt
    fresh "$f" || { log "cannot write $f"; continue; }
    # stratum up's output before the unit took over is in its log file
    # (provision.sh's NODE_LOG), not the journal.
    dump "$f" "tail /var/log/stratum-up.log" "$handle" "$(last_lines 200 "cat /var/log/stratum-up.log")"
    dump "$f" "journalctl -u stratum -b, last 500" "$handle" "$(last_lines 500 "journalctl -u stratum -b --no-pager")"
    # the supervisor writes each component to its own file, not to the journal
    for c in kubelet containerd; do
      dump "$f" "tail /var/lib/stratum/log/$c.log" "$handle" "$(last_lines 500 "cat /var/lib/stratum/log/$c.log")"
    done
    # Only the AVC-type records, which auditd may prefix with node=, and not
    # their AVC_PATH siblings (the type must end at a space or the line): a
    # PROCTITLE record carries the process's argv, join token included.
    # ausearch's stderr stays out of the grep, so a read error shows up in
    # the report instead of passing for a clean boot. --input-logs: there is
    # no stdin to read over ssh.
    dump "$f" "AVC since boot" "$handle" "ausearch --input-logs -m AVC,USER_AVC,SELINUX_ERR -ts boot | grep -E '^(node=[^ ]+ )?type=(AVC|USER_AVC|SELINUX_ERR)( |$)'"
  done
}

# domain <handle> <comm>: the SELinux types the node's processes named comm run
# as, one per line.
domain() {
  backend_ssh "$1" "ps -eo label=,comm= | awk -v c=$(printf '%q' "$2") '\$2 == c { split(\$1, f, \":\"); print f[3] }' | sort -u" </dev/null
}

checked=0 cp1="" SELINUX_H=()
for i in "${!HANDLES[@]}"; do
  role=${ROLES[$i]} handle=${HANDLES[$i]}
  [[ $role == controller && -z $cp1 ]] && cp1=$handle
  # shellcheck disable=SC2016  # expanded by the node's shell, which is the point
  mode=$(backend_ssh "$handle" '[ -e /sys/fs/selinux/enforce ] || { echo Disabled; exit 0; }; [ "$(cat /sys/fs/selinux/enforce)" = 1 ] && echo Enforcing || echo Permissive' </dev/null)
  if [[ $mode == Disabled ]]; then
    log "$handle: SELinux disabled — skipped"
    continue
  fi
  checked=$((checked + 1))
  SELINUX_H+=("$handle")
  log "$handle ($role): SELinux $mode"

  for comm in containerd kubelet; do
    got=$(domain "$handle" "$comm")
    [[ $got == container_runtime_t ]] || fail "$handle: $comm runs as '${got//$'\n'/ }', want container_runtime_t"
  done
  if [[ $role == controller ]]; then
    for comm in etcd kube-apiserver; do
      got=$(domain "$handle" "$comm")
      [[ $got == spc_t ]] || fail "$handle: $comm runs as '${got//$'\n'/ }', want spc_t"
    done
  fi

  dns=$(backend_ssh "$handle" "ls -dZ /var/lib/stratum/dns | awk '{print \$1}'" </dev/null)
  [[ $dns == *:container_ro_file_t:* ]] || fail "$handle: /var/lib/stratum/dns is labelled '$dns', want container_ro_file_t"

  bin=$(backend_ssh "$handle" "ls -Z /var/lib/stratum/bin/containerd | awk '{print \$1}'" </dev/null)
  [[ $bin == *:container_runtime_exec_t:* ]] || fail "$handle: /var/lib/stratum/bin/containerd is labelled '$bin', want container_runtime_exec_t"
  if (( CONFINED )); then
    backend_ssh "$handle" "grep -Eq '^[[:space:]]*enable_selinux[[:space:]]*=[[:space:]]*true' /var/lib/stratum/config/containerd.toml" </dev/null \
      || fail "$handle: containerd.toml does not set enable_selinux = true"
  fi
  # shellcheck disable=SC2016  # expanded by the node's shell, which is the point
  unconfined=$(backend_ssh "$handle" 'ps -eo pid=,ppid=,label=,comm= | awk '"'"'
    { ppid[$1] = $2; label[$1] = $3; comm[$1] = $4 }
    END {
      for (p in ppid) {
        if (comm[p] ~ /^containerd-shim/) continue
        for (a = ppid[p]; a > 1 && !(comm[a] ~ /^containerd-shim/); a = ppid[a]) {}
        if (a <= 1) continue
        split(label[p], f, ":")
        if (f[3] != "container_t" && f[3] != "spc_t") print comm[p] " " label[p]
      }
    }'"'"'' </dev/null)
  [[ -z $unconfined ]] || fail "$handle: container processes run unconfined: ${unconfined//$'\n'/; }"
done

if (( checked == 0 )); then
  log "no node has SELinux enabled — nothing to check"
  exit 0
fi
[[ -n $cp1 ]] || die "no controller in $OUT/nodes"

backend_ssh "$cp1" "$K -n kube-system wait --for=condition=Ready pod -l k8s-app=kube-dns --timeout=180s >/dev/null" </dev/null \
  || { fail "CoreDNS never became Ready"; coredns_diag || true; }
coredns=""
for handle in "${HANDLES[@]}"; do
  coredns+=$(backend_ssh "$handle" "ps -eo label=,comm= | awk '\$2 == \"coredns\" { print \$1 }'" </dev/null)$'\n'
done
coredns=$(grep -v '^$' <<<"$coredns" || true)
if [[ -z $coredns ]]; then
  fail "no CoreDNS process found on any node"
elif (( CONFINED )) && grep -Evq ':container_t:s0:c[0-9]+,c[0-9]+$' <<<"$coredns"; then
  fail "a CoreDNS process runs outside container_t with its own categories (got: ${coredns//$'\n'/ })"
fi

image=$(backend_ssh "$cp1" "$K -n kube-system get deploy coredns -o jsonpath='{.spec.template.spec.initContainers[0].image}'" </dev/null)
[[ -n $image ]] || fail "could not read the payload's busybox image from CoreDNS"
backend_ssh "$cp1" "$K delete ns selinux-check --ignore-not-found --wait=true --timeout=180s >/dev/null" </dev/null \
  || fail "a previous run's selinux-check namespace is still being deleted"
backend_ssh "$cp1" "$K apply -f - >/dev/null" <<YAML || fail "could not create the local-path probe"
apiVersion: v1
kind: Namespace
metadata: {name: selinux-check}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: probe, namespace: selinux-check}
spec: {accessModes: [ReadWriteOnce], storageClassName: local-path, resources: {requests: {storage: 1Mi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: probe, namespace: selinux-check}
spec:
  containers: [{name: c, image: "$image", imagePullPolicy: IfNotPresent, command: [sh, -c, "echo ok > /data/f && sleep 3600"], volumeMounts: [{name: d, mountPath: /data}]}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: probe}}]
YAML
if backend_ssh "$cp1" "$K -n selinux-check wait --for=condition=Ready pod/probe --timeout=180s >/dev/null" </dev/null; then
  node=$(backend_ssh "$cp1" "$K -n selinux-check get pod probe -o jsonpath='{.spec.nodeName}'" </dev/null)
  pv=$(backend_ssh "$cp1" "$K -n selinux-check get pvc probe -o jsonpath='{.spec.volumeName}'" </dev/null)
  for handle in "${HANDLES[@]}"; do
    [[ $(backend_ssh "$handle" 'hostname -s' </dev/null) == "$node" ]] || continue
    labels=$(backend_ssh "$handle" "ls -dZ /opt/local-path-provisioner/${pv}_* 2>/dev/null | awk '{print \$1}'" </dev/null || true)
    if [[ -z $labels ]]; then
      fail "no local-path volume for $pv on $node"
    elif grep -vq ':container_file_t:' <<<"$labels"; then
      fail "a local-path volume for $pv on $node is labelled '${labels//$'\n'/ }', want container_file_t"
    fi
  done
else
  fail "the local-path probe pod never became Ready"
fi
# A container that re-opens its own stderr, as nginx does through
# /var/log/nginx/error.log, runs to completion on every SELinux node: on
# containerd 2.2 a confined one was denied it and crash-looped.
for handle in "${SELINUX_H[@]}"; do
  node=$(backend_ssh "$handle" 'hostname -s' </dev/null)
  backend_ssh "$cp1" "$K apply -f - >/dev/null" <<YAML || { fail "could not create the stderr probe on $node"; continue; }
apiVersion: v1
kind: Pod
metadata: {name: stderr-$node, namespace: selinux-check}
spec:
  nodeName: $node
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  containers: [{name: c, image: "$image", imagePullPolicy: IfNotPresent, command: [sh, -c, "echo x >/dev/stderr && echo x >/dev/stdout"]}]
YAML
  if ! backend_ssh "$cp1" "$K -n selinux-check wait --for=jsonpath='{.status.phase}'=Succeeded pod/stderr-$node --timeout=180s >/dev/null" </dev/null; then
    fail "$node: a container that re-opens /dev/stderr did not run to completion"
    backend_ssh "$cp1" "$K -n selinux-check logs stderr-$node" </dev/null >&2 || true
  fi
done
backend_ssh "$cp1" "$K delete ns selinux-check --wait=true --timeout=180s >/dev/null" </dev/null || true

for handle in "${SELINUX_H[@]}"; do
  denials=$(selinux_denials "$handle")
  if [[ -n $denials ]]; then
    fail "$handle: $(wc -l <<<"$denials" | tr -d ' ') SELinux denial(s) involving Stratum since boot"
    head -5 <<<"$denials" >&2
  fi
done

(( fails == 0 )) || die "$fails check(s) failed on $checked SELinux node(s)"
log "ok on $checked SELinux node(s)"
