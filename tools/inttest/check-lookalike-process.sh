#!/usr/bin/env bash
#
# A pod whose processes look like Stratum's own does not keep `stratum up` from
# starting on its node, nor `stratum uninstall` from finishing.
#
# The look-alikes run the real stratum binary with `up`, under the paths of
# etcd, containerd and kubelet, so each matches by argv, command name and build
# information at once. --config names a pipe nothing writes to, and `up` reads
# it before it touches anything, so each stays there for as long as its pod.
. "$(dirname "$0")/harness.sh"

start_cluster
trap finish EXIT

wait_for "default ServiceAccount" 60 $K get sa default
BB=$("$(dirname "$0")/../mirror-images.sh" --list | grep '/busybox:' | cut -d@ -f1)
container() {  # name, path to run as
  cat <<EOF
  - name: $1
    image: $BB
    command:
    - sh
    - -c
    - mkfifo /tmp/config && mkdir -p $(dirname "$2") && ln -s /stratum $2 && exec $2 up --worker --server https://192.0.2.1:6443 --config /tmp/config
    volumeMounts: [{name: stratum, mountPath: /stratum, readOnly: true}]
EOF
}
$K apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: lookalike, namespace: default}
spec:
  terminationGracePeriodSeconds: 1
  tolerations: [{operator: Exists}]
  containers:
$(container etcd /usr/local/bin/etcd)
$(container containerd "$ROOT/bin/containerd")
$(container kubelet "$ROOT/bin/kubelet")
  volumes: [{name: stratum, hostPath: {path: $STRATUM, type: File}}]
EOF

# The [6] keeps pgrep from matching a shell that carries the pattern.
lookalikes() { pgrep -f -- "^$1 up --worker --server https://192.0.2.1:[6]443" 2>/dev/null || true; }
all_running() {
  local p
  for p in /usr/local/bin/etcd "$ROOT/bin/containerd" "$ROOT/bin/kubelet"; do
    [[ -n $(lookalikes "$p") ]] || return 1
  done
}
wait_for "the look-alikes to run" 300 all_running \
  || { $K describe pod lookalike || true; $K logs lookalike --all-containers || true; fail "the look-alikes did not start"; done_testing; exit 1; }
before=$(lookalikes /usr/local/bin/etcd)
pass "the look-alikes run (etcd's is pid $before)"

# What tells the two kinds of pod apart: a pod made through the API has a dashed
# UID, and the kubelet gives a static pod one with no dashes. A kubelet that
# changed that would make uninstall and restore miss a live etcd.
etcd=$(pgrep -f -- '^etcd .*--data-di[r]' | head -1 || true)
if [[ -n $etcd ]] && grep -Eq 'pod[0-9a-f]{32}(\.slice)?/' "/proc/$etcd/cgroup"; then
  pass "etcd's static pod has an undashed UID in its cgroup"
else
  fail "etcd's static pod (pid ${etcd:-none}) has no undashed UID in its cgroup: $(cat "/proc/$etcd/cgroup" 2>&1 || true)"
fi

# Containers outlive the supervisor, so the look-alikes are there for its start.
stop_cluster
assert_eq "the look-alike outlived the supervisor" "$before" "$(lookalikes /usr/local/bin/etcd)"
if start_cluster; then
  pass "stratum up started beside the look-alikes"
else
  fail "stratum up did not start beside the look-alikes"; done_testing; exit 1
fi
wait_for "the look-alikes to run after the restart" 120 all_running || fail "the look-alikes were gone before the uninstall"

# The node is a container with a PID namespace of its own and is the whole host
# here, hence the override.
if out=$("$STRATUM" uninstall --yes --assume-no-foreign-runtimes 2>&1); then
  pass "uninstall finished beside the look-alikes"
else
  fail "uninstall failed: $out"
fi
if [[ -z $(ls -A "$ROOT" 2>/dev/null) ]]; then pass "the node's state is gone"; else fail "$ROOT still holds $(ls -A "$ROOT")"; fi
left=$( (iptables-save; ip6tables-save) 2>/dev/null | grep -E '^:(OLD_)?CILIUM_' || true)
assert_eq "no Cilium chains are left" "" "$left"

done_testing
