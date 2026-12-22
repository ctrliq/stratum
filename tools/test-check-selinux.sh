#!/usr/bin/env bash
# check-selinux.sh against a stub node that is SELinux-enforcing but does not
# confine containers, as release-1.35 ships. BRANCH=release-1.35 must pass;
# any other branch (or none) must still fail on the two confinement checks.
# Offline: a stub backend answers backend_ssh with canned output.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() { echo "test-check-selinux: FAIL  $*" >&2; exit 1; }

TEST_TMP=$(mktemp -d)
trap 'rm -rf -- "$TEST_TMP"' EXIT
mkdir -p "$TEST_TMP/out"
printf 'controller node1\n' >"$TEST_TMP/out/nodes"

# An inherited DIAG_DIR would send the diagnostics away from $TEST_TMP/diag.
unset DIAG_DIR

cat >"$TEST_TMP/backend.sh" <<'STUB'
backend_ssh() {
  local cmd=$2
  cat >/dev/null
  [[ -z ${STUB_CMD_LOG:-} ]] || echo "$cmd" >>"$STUB_CMD_LOG"
  case $cmd in
    *"wait --for=condition=Ready pod -l k8s-app=kube-dns"*) [[ -z ${STUB_DNS_NOT_READY:-} ]] ;;
    *"describe pods -l k8s-app=kube-dns"*) echo "stub describe: coredns-x not Ready" ;;
    *"journalctl -u stratum -b "*) echo "stub journal"; echo "ExecStart=stratum up --token abcdef.0123456789abcdef --certificate-key $(printf 'a%.0s' {1..64})" ;;
    *"tail -n 200 /var/log/stratum-up.log"*) echo "stub up log"; echo "joining with --token ghijkl.0123456789abcdef" ;;
    *"/sys/fs/selinux/enforce"*) echo Enforcing ;;
    *"awk -v c=containerd "*|*"awk -v c=kubelet "*) echo "${STUB_RUNTIME_DOMAIN:-container_runtime_t}" ;;
    *"awk -v c=etcd "*|*"awk -v c=kube-apiserver "*) echo spc_t ;;
    *'"coredns"'*) echo system_u:system_r:spc_t:s0 ;;
    *"ls -dZ /var/lib/stratum/dns"*) echo system_u:object_r:container_ro_file_t:s0 ;;
    *"ls -Z /var/lib/stratum/bin/containerd"*) echo system_u:object_r:container_runtime_exec_t:s0 ;;
    *"enable_selinux"*) return 1 ;; # the node does not set it
    *"ps -eo pid="*) ;;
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
  CLUSTER_NAME=t OUT=$TEST_TMP/out DIAG_DIR=${DIAG_DIR:-$TEST_TMP/diag} BACKEND_FILE=$TEST_TMP/backend.sh tools/ostests/check-selinux.sh 2>&1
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
# A CoreDNS wait that times out fails the check and leaves its diagnostics.
[[ ! -e $TEST_TMP/diag ]] || fail "diagnostics written although CoreDNS was Ready"
if out=$(STUB_DNS_NOT_READY=1 run release-1.35); then fail "passed with CoreDNS never Ready"; fi
grep -q 'FAIL CoreDNS never became Ready' <<<"$out" || fail "no CoreDNS failure: $out"
grep -q 'stub describe: coredns-x not Ready' "$TEST_TMP/diag/coredns.txt" || fail "no pod description in coredns.txt"
grep -q 'stub journal' "$TEST_TMP/diag/node-node1.txt" || fail "no stratum journal in the node file"
# An unusable diagnostics path must not change the verdict or cut the run short.
touch "$TEST_TMP/notadir"
if out=$(STUB_DNS_NOT_READY=1 DIAG_DIR=$TEST_TMP/notadir/d run release-1.35); then fail "passed with CoreDNS never Ready and no diagnostics path"; fi
grep -q 'cannot create' <<<"$out" || fail "no diagnostics-path warning: $out"
grep -q '1 check(s) failed on 1 SELinux node(s)' <<<"$out" || fail "failure summary lost to the diagnostics path: $out"
# The dumps are bounded, read the right sources, and never carry a secret.
d=$TEST_TMP/diag/node-node1.txt
grep -q 'stub up log' "$d" || fail "no stratum-up.log tail in the node file"
if grep -Eq 'abcdef\.0123|ghijkl\.0123|aaaaaaaaaaaaaaaa' "$d"; then fail "a join credential reached the node file: $(cat "$d")"; fi
grep -q 'REDACTED' "$d" || fail "the node file was not redacted"
rm -rf "$TEST_TMP/diag"
cmds=$TEST_TMP/cmds
STUB_CMD_LOG=$cmds STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
grep -q 'ausearch --input-logs ' "$cmds" || fail "ausearch does not read the audit logs directly"
grep -q "grep -E '^type=(AVC|USER_AVC|SELINUX_ERR)'" "$cmds" || fail "the AVC dump is not filtered to AVC-type records"
grep -q 'journalctl -u stratum -b ' "$cmds" || fail "the journal is not limited to the current boot"
# the Ready wait itself keeps its own deadline; every dump has the short one
bare=$(grep -E 'get nodes -o wide|describe pods|get events|get deploy,rs,pods' "$cmds" | grep -vc 'timeout 60 .*--request-timeout=20s' || true)
[[ $bare == 0 ]] || fail "$bare diagnostic kubectl call(s) have no deadline"
grep -q 'timeout 60 .*describe pods' "$cmds" || fail "the pod description was not asked for"
echo "test-check-selinux: ok"
