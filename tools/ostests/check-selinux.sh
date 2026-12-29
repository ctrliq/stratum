#!/usr/bin/env bash
# Checks the SELinux confinement of a cluster provision.sh brought up, on every
# node where SELinux is enabled, and fails on any SELinux denial that involves
# Stratum since boot.
#
# Usage: tools/ostests/check-selinux.sh
#   $CLUSTER_NAME   the run provision.sh brought up
#   $OUT            provision.sh's per-cluster dir (default _output/ostests/$CLUSTER_NAME)
#   $PROVISION_BACKEND, or $BACKEND_FILE to source a backend directly
#   $BRANCH         the branch under test; release-1.35 does not confine
#                   containers, so the two confinement assertions are skipped
#
# Per node: containerd and the kubelet run as container_runtime_t (stratum up
# itself is started over SSH here, not by systemd, so it keeps the session's
# domain); on a controller etcd and kube-apiserver run as spc_t; CoreDNS's
# upstream directory is container_ro_file_t; Stratum's containerd binary is
# labelled container_runtime_exec_t; containerd's config sets
# enable_selinux = true; every process a containerd shim started runs as
# container_t or spc_t, except the runtime's own in container_runtime_t that
# are gone, or confined, 5s later. Cluster-wide: every CoreDNS process runs as
# container_t with its own categories, a local-path PVC binds on a
# container_file_t volume, and a container that re-opens /dev/stderr runs to
# completion on every SELinux node. Last, once everything above has run, no node
# has an AVC, USER_AVC or SELINUX_ERR record since boot that names a container,
# kubelet or Stratum type or path.
# A node with SELinux disabled is skipped, and a cluster with none passes.
set -euo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
: "${CLUSTER_NAME:?CLUSTER_NAME is required — it names the run provision.sh brought up}"
OUT=${OUT:-$REPO/_output/ostests/$CLUSTER_NAME}
BACKEND_FILE=${BACKEND_FILE:-$REPO/tools/ostests/backends/${PROVISION_BACKEND:-gcp}.sh}
K="/var/lib/stratum/bin/kubectl --kubeconfig /var/lib/stratum/kubeconfig/admin.conf"

log() { echo "check-selinux: $*" >&2; }
die() { echo "check-selinux: $*" >&2; exit 1; }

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

# domain <handle> <comm>: the SELinux types the node's processes named comm run
# as, one per line.
domain() {
  backend_ssh "$1" "ps -eo label=,comm= | awk -v c=$(printf '%q' "$2") '\$2 == c { split(\$1, f, \":\"); print f[3] }' | sort -u" </dev/null
}

# unconfined <handle>: "pid comm label" of each process below a containerd shim
# that is neither container_t nor spc_t.
unconfined() {
  # shellcheck disable=SC2016  # expanded by the node's shell, which is the point
  backend_ssh "$1" 'set -o pipefail; ps -eo pid=,ppid=,label=,comm= | awk '"'"'
    { ppid[$1] = $2; label[$1] = $3; p = $1; sub(/^ *[^ ]+ +[^ ]+ +[^ ]+ +/, ""); comm[p] = $0 } # comm may hold spaces
    END {
      for (p in ppid) {
        if (comm[p] ~ /^containerd-shim/) continue
        for (a = ppid[p]; a > 1 && !(comm[a] ~ /^containerd-shim/); a = ppid[a]) {}
        if (a <= 1) continue
        split(label[p], f, ":")
        if (f[3] != "container_t" && f[3] != "spc_t") print p " " comm[p] " " label[p]
      }
    }'"'"'' </dev/null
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
  first=$(unconfined "$handle")
  if [[ -n $first ]]; then
    # Between the shim's fork and the entrypoint the runtime's own are named:
    # runc; a number, runc init exec'd from /proc/self/fd/<n>; the three
    # runc:[...] stages; and exe, a /proc/self/exe re-exec (user namespaces).
    # They fail only if the PID is still unconfined 5s later, anything else when
    # seen. shortcut: a container process with one of those names in the
    # runtime's domain passes unless its PID is in both snapshots; match on the
    # executable if that needs catching.
    sleep 5
    second=$(unconfined "$handle")
    bad=$(awk '
      function helper() { # exact name; ps appends " <defunct>" to an unreaped one
        return $0 ~ /^[0-9]+ (runc(:\[(0:PARENT|1:CHILD|2:INIT)\])?|[0-9]+|exe)( <defunct>)? [^ ]*:container_runtime_t:[^ ]*$/
      }
      NR == FNR { seen[$1]; if (!helper()) print; next }
      NF && ($1 in seen || !helper())' <(echo "$first") <(echo "$second") | sort -u)
    [[ -z $bad ]] || fail "$handle: container processes run unconfined: ${bad//$'\n'/; }"
  fi
done

if (( checked == 0 )); then
  log "no node has SELinux enabled — nothing to check"
  exit 0
fi
[[ -n $cp1 ]] || die "no controller in $OUT/nodes"

backend_ssh "$cp1" "$K -n kube-system wait --for=condition=Ready pod -l k8s-app=kube-dns --timeout=180s >/dev/null" </dev/null \
  || fail "CoreDNS never became Ready"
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
