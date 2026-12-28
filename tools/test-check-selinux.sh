#!/usr/bin/env bash
# check-selinux.sh against a stub node that is SELinux-enforcing but does not
# confine containers, as release-1.35 ships. BRANCH=release-1.35 must pass;
# any other branch (or none) must still fail on the two confinement checks.
# The shim check takes process snapshots: only a process unconfined in two of
# them fails. Offline: a stub backend answers backend_ssh with canned output.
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
      eval "$cmd" ;;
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

# a runc gone by the second snapshot, and a runc init that has since exec'd the
# entrypoint under the same PID, pass
export STUB_PS=$TEST_TMP/short
printf '%s\n' "$shim" "200 100 $rt runc" "300 100 $rt runc:[2:INIT]" >"$STUB_PS.1"
printf '%s\n' "$shim" "201 100 $rt runc" "300 100 $ct pause" >"$STUB_PS.2"
out=$(run release-1.35) || fail "short-lived runtime processes failed the check: $out"

export STUB_PS=$TEST_TMP/stays
printf '%s\n' "$shim" "200 100 $rt runc" "400 100 $rt nginx" >"$STUB_PS.1"
printf '%s\n' "$shim" "400 100 $rt nginx" >"$STUB_PS.2"
if out=$(run release-1.35); then fail "passed a process that stays unconfined"; fi
grep -q "run unconfined: 400 nginx $rt\$" <<<"$out" || fail "want only the process that stays: $out"
unset STUB_PS
echo "test-check-selinux: ok"
