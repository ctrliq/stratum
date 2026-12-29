#!/usr/bin/env bash
# check-selinux.sh against a stub node that is SELinux-enforcing but does not
# confine containers, as release-1.35 ships. BRANCH=release-1.35 must pass;
# any other branch (or none) must still fail on the two confinement checks.
# The shim check takes process snapshots: a runc helper fails only if its PID is
# unconfined in both, any other unconfined process in either. Offline: a stub
# backend answers backend_ssh with canned output.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() { echo "test-check-selinux: FAIL  $*" >&2; exit 1; }

TEST_TMP=$(mktemp -d)
trap 'rm -rf -- "$TEST_TMP"' EXIT
mkdir -p "$TEST_TMP/out"
printf 'controller node1\n' >"$TEST_TMP/out/nodes"

cat >"$TEST_TMP/backend.sh" <<'STUB'
[[ -z ${STUB_PS:-} ]] || sleep() { :; } # no wait between snapshots
backend_ssh() {
  local cmd=$2
  cat >/dev/null
  case $cmd in
    *"/sys/fs/selinux/enforce"*) echo Enforcing ;;
    *"awk -v c=containerd "*|*"awk -v c=kubelet "*) echo "${STUB_RUNTIME_DOMAIN:-container_runtime_t}" ;;
    *"awk -v c=etcd "*|*"awk -v c=kube-apiserver "*) echo spc_t ;;
    *'"coredns"'*) echo system_u:system_r:spc_t:s0 ;;
    *"ls -dZ /var/lib/stratum/dns"*) echo system_u:object_r:container_ro_file_t:s0 ;;
    *"ls -Z /var/lib/stratum/bin/containerd"*) echo system_u:object_r:container_runtime_exec_t:s0 ;;
    *"enable_selinux"*) return 1 ;; # the node does not set it
    *"ps -eo pid="*) # call n reads snapshot $STUB_PS.n through the real filter
      [[ -n ${STUB_PS:-} ]] || return 0
      echo >>"$STUB_PS.calls"
      ps() { cat "$STUB_PS.$(($(wc -l <"$STUB_PS.calls")))"; }
      export -f ps
      bash -c "$cmd" ;; # fresh, as the backends run it: no inherited pipefail
    *"get deploy coredns"*) echo busybox ;;
    *"jsonpath='{.spec.nodeName}'"*|*"hostname -s"*) echo node1 ;;
    *"get pvc probe"*) echo pv1 ;;
    *"ls -dZ /opt/local-path-provisioner"*) echo system_u:object_r:container_file_t:s0 ;;
    *"ausearch"*) ;;
    *) ;;
  esac
}
STUB

run() { # run <branch|""> -> check-selinux output on stderr, exit status
  if [[ -n $1 ]]; then export BRANCH=$1; else unset BRANCH; fi
  CLUSTER_NAME=t OUT=$TEST_TMP/out BACKEND_FILE=$TEST_TMP/backend.sh tools/ostests/check-selinux.sh 2>&1
}

out=$(run release-1.35) || fail "release-1.35 should skip the confinement checks: $out"
grep -q 'ok on 1 SELinux node(s)' <<<"$out" || fail "release-1.35: no success line: $out"
# the checks release-1.35 keeps must still run
if out=$(STUB_RUNTIME_DOMAIN=unconfined_t run release-1.35); then fail "release-1.35 passed an unconfined containerd"; fi
grep -q 'want container_runtime_t' <<<"$out" || fail "release-1.35: no containerd domain failure: $out"
for b in release-1.36 main ""; do
  if out=$(run "$b"); then fail "branch '$b' passed an unconfined node"; fi
  grep -q 'does not set enable_selinux = true' <<<"$out" || fail "branch '$b': no enable_selinux failure: $out"
  grep -q 'CoreDNS process runs outside container_t' <<<"$out" || fail "branch '$b': no CoreDNS failure: $out"
done
rt=system_u:system_r:container_runtime_t:s0
ct=system_u:system_r:container_t:s0:c1,c2
shim="100 1 $rt containerd-shim"

shim_run() { # shim_run <case> <snapshot 1> <snapshot 2>; call in $(), so STUB_PS does not leak
  export STUB_PS=$TEST_TMP/$1
  printf '%s\n' "$shim" "$2" >"$STUB_PS.1"
  printf '%s\n' "$shim" "$3" >"$STUB_PS.2"
  run release-1.35
}
flagged() { # flagged <case> <snapshot 1> <snapshot 2> <processes the failure lists>
  if out=$(shim_run "$1" "$2" "$3"); then fail "$1: passed: $out"; fi
  grep -qxF "check-selinux: FAIL node1: container processes run unconfined: $4" <<<"$out" || fail "$1: want '$4': $out"
}

# every runtime name gone by the second snapshot, and a runc init that has since
# exec'd the entrypoint under the same PID, pass, as does an unreaped runc
out=$(shim_run short "200 100 $rt runc"$'\n'"300 100 $rt runc:[2:INIT]"$'\n'\
"500 100 $rt runc:[0:PARENT]"$'\n'"600 100 $rt runc:[1:CHILD]"$'\n'"700 100 $rt runc <defunct>"$'\n'\
"800 100 $rt 9"$'\n'"900 100 $rt exe" \
  "201 100 $rt runc"$'\n'"300 100 $ct pause") || fail "short-lived runtime processes failed the check: $out"

for name in runc 9 exe 'runc:[0:PARENT]' 'runc:[1:CHILD]' 'runc:[2:INIT]'; do
  flagged "stuck $name" "200 100 $rt $name" "200 100 $rt $name" "200 $name $rt"
done
flagged renamed "300 100 $rt runc:[2:INIT]" "300 100 $rt nginx" "300 nginx $rt"
flagged restarted "410 100 $rt nginx" "411 100 $rt nginx" "410 nginx $rt; 411 nginx $rt"
flagged second-only "200 100 $rt runc" "400 100 $rt nginx" "400 nginx $rt"
flagged other-domain "200 100 system_u:system_r:unconfined_t:s0 runc" "" "200 runc system_u:system_r:unconfined_t:s0"
flagged lookalike "200 100 $rt runc:[3:OTHER]" "" "200 runc:[3:OTHER] $rt"
flagged spaced "200 100 $rt runc worker" "" "200 runc worker $rt"
flagged near-miss "200 100 $rt 9a"$'\n'"300 100 $rt exec" "" "200 9a $rt; 300 exec $rt"
flagged stays "400 100 $rt nginx" "400 100 $rt nginx" "400 nginx $rt"

# a ps that fails on the second snapshot only fails the check
printf '%s\n' "$shim" "200 100 $rt runc" >"$TEST_TMP/ps-fails.1"
if out=$(export STUB_PS=$TEST_TMP/ps-fails; run release-1.35); then fail "passed a failed second ps: $out"; fi
grep -q 'ps-fails.2' <<<"$out" || fail "want the second ps to be what failed: $out"
echo "test-check-selinux: ok"
