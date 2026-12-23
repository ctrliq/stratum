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

# Inherited, these would aim run() at a real cluster's node list, send the
# diagnostics away from $TEST_TMP/diag, or change the dump deadline.
unset DIAG_DIR OUT DIAG_TIMEOUT DIAG_BUDGET

cat >"$TEST_TMP/backend.sh" <<'STUB'
# cut_key <source> <n>: a key block that the last <n> lines start inside, its
# BEGIN line cut off.
cut_key() {
  local i
  echo '-----BEGIN RSA PRIVATE KEY-----'
  for i in 1 2 3 4 5 6 7 8 9 10; do echo "s3cr3tcut-$1-$i"; done
  echo '-----END RSA PRIVATE KEY-----'
  for ((i = 6; i <= $2; i++)); do echo "filler $i"; done
  echo "last $1 line"
}

# yaml_blocks: every redacted key as a block value, literal and folded, bare and
# behind journalctl's prefix, each followed by a line that must survive.
yaml_blocks() {
  local key mark pre n=0
  for key in token client-key-data client-certificate-data; do
    for mark in '|' '>-'; do
      for pre in '' 'Dec 22 10:00:00 n1 stratum[1]: '; do
        n=$((n + 1))
        printf '%s\n' "$pre  $key: $mark" "$pre    s3cr3tblk-$n-first" "$pre" "$pre    s3cr3tblk-$n-second" "$pre  next-$n: survives"
      done
    done
  done
  # one multi-line message: journalctl pads the lines after the first
  printf '%s\n' 'Dec 22 10:00:00 n1 stratum[1]: - token: |' '                                  s3cr3tblk-padded' 'Dec 22 10:00:01 n1 stratum[1]: next-padded: survives'
}

# Credential blocks as the components write them. The record shapes were captured
# from the libraries at the pinned versions (klog v2.140.0 for Kubernetes 1.37.4;
# containerd/log v0.1.0 on logrus v1.9.4, text format, for containerd 2.3.8).
# Each is followed by an independent record that must survive.
kubelet_blocks() {
  local h='I1222 19:01:04.073204   95578 main.go:30]'
  # InfoS with a multi-line value: tab-indented between =< and ' >'
  printf '%s "Loaded kubeconfig" config=<\n' "$h"
  printf '\t%s\n' 'users:' '- user:' '    client-key-data: |' '      s3cr3tk-kv1' '      s3cr3tk-kv2' '    token: >-' '      s3cr3tk-kv3' 'next: x'
  printf ' >\n%s "after-kv survives"\n' "$h"
  # Infof with newlines: continuation lines carry no prefix
  printf '%s\n' "$h config:" '    token: |' '      s3cr3tk-raw' "$h \"after-raw survives\""
  # logged line by line, the klog prefix on each, by Infof and by InfoS
  printf '%s\n' "$h     token: |" "$h       s3cr3tk-perline" "$h " "$h       s3cr3tk-perline2" "$h \"after-perline survives\""
  printf '%s\n' "$h \"    client-key-data: >-\" file=\"admin.conf\"" "$h \"      s3cr3tk-quoted\"" "$h \"\"" "$h \"      s3cr3tk-quoted2\"" "$h \"after-quoted survives\" pod=\"kube-system/x\""
  # a newline in the message itself is escaped into one line
  printf '%s\n' "$h \"bad token: |\\n  s3cr3tk-escaped\"" "$h \"after-escaped survives\""
  # an ordinary message that mentions a marker, then an indented stack frame
  printf '%s\n' "$h could not parse token: >" '    at stack frame' "$h \"after-mention survives\""
}

containerd_blocks() {
  local t='time="2026-12-22T19:01:04.073254000-05:00" level=error'
  printf '%s\n' "$t msg=\"users:\\n- user:\\n    client-key-data: |\\n      s3cr3tc-msg\\nnext: x\"" "$t msg=\"after-msg survives\""
  printf '%s\n' "$t msg=\"failed to load\" error=\"    token: >-\\n      s3cr3tc-field\" id=abc" "$t msg=\"after-field survives\""
  printf '%s\n' "$t msg=\"{\\\"token\\\": |\\n  s3cr3tc-json\\n}\"" "$t msg=\"after-json survives\""
  # logged line by line, the logrus prefix on each
  printf '%s\n' "$t msg=\"    token: |\"" "$t msg=\"      s3cr3tc-perline\"" "$t msg=after-cperline-survives"
}

fake_log() { # <handle> <source>
  case $2 in
    /var/log/stratum-up.log)
      [[ ${STUB_HANG_NODE:-} != "$1" ]] || bash -c 'trap "" TERM; sleep 120 & echo $! >"$0"; wait' "$STUB_GC_PID"
      echo "stub up log"
      echo "joining with --token ghijkl.0123456789abcdef"
      [[ -z ${STUB_CUT:-} ]] || cut_key up 200 ;;
    journal)
      echo "stub journal"
      printf '%s\n' \
        'sa=eyJhbGciOiJSUzI1NiIsImtpZCI6Inh4eCJ9.eyJpc3MiOiJrdWJlcm5ldGVzL3NlcnZpY2VhY2NvdW50In0.c2lnbmF0dXJl' \
        'Authorization: Bearer s3cr3tbearervalue' \
        '    client-key-data: LS0tLS1CRUdJTmNsaWVudGtleWJvZHk=' \
        '    token: s3cr3ttokenvalue' \
        '-----BEGIN RSA PRIVATE KEY-----' 'MIIEowIBAAKCAQEAs3cr3tpemline1' 's3cr3tpemline2' '-----END RSA PRIVATE KEY-----' \
        'after-pem line survives' \
        '{"k":"-----BEGIN PRIVATE KEY-----\\ns3cr3tonelinepem\\n-----END PRIVATE KEY-----"}' \
        'after-oneline-pem line survives'
      yaml_blocks
      echo "ExecStart=stratum up --token abcdef.0123456789abcdef --certificate-key $(printf 'a%.0s' {1..64})"
      [[ -z ${STUB_PEM_OPEN:-} ]] || printf '%s\n' '-----BEGIN PRIVATE KEY-----' 's3cr3tunterminatedbody'
      [[ -z ${STUB_CUT:-} ]] || cut_key journal 500 ;;
    /var/lib/stratum/log/*.log)
      local c=${2##*/}; c=${c%.log}
      echo "stub $c log"
      "${c}_blocks"
      printf 'bad byte \377 before --token mnopqr.0123456789abcdef\n'
      [[ -z ${STUB_CUT:-} ]] || cut_key "$c" 500 ;;
  esac
}

backend_ssh() {
  local cmd=$2
  cat >/dev/null
  [[ -z ${STUB_CMD_LOG:-} ]] || echo "$cmd" >>"$STUB_CMD_LOG"
  case $cmd in
    # the size-limited log reads: the real node pipeline, run against fake sources
    *"| redact | tail -n "*)
      local node=$1
      cat() { fake_log "$node" "$1"; }
      journalctl() { fake_log "$node" journal; }
      eval "$cmd" ;;
    # the real remote pipeline, run against a fake ausearch: records on stdout, a read error on stderr
    *"ausearch --input-logs"*)
      ausearch() {
        printf '%s\n' 'type=AVC msg=audit(1.1:1): avc: denied { read } for pid=1' \
          'node=n1 type=USER_AVC msg=audit(1.2:2): pid=2' \
          'type=SELINUX_ERR msg=audit(1.3:3): op=x' \
          'type=AVC_PATH msg=audit(1.1:1): item=0 path="/not-an-avc"' \
          'node=n1 type=AVC_PATH msg=audit(1.2:2): item=0 path="/not-an-avc"' \
          'type=PROCTITLE msg=audit(1.1:1): proctitle=stratum up --token pqrstu.0123456789abcdef'
        echo "ausearch: error reading the audit log --token ghijkl.0123456789abcdef" >&2
      }
      eval "$cmd" ;;
    *"wait --for=condition=Ready pod -l k8s-app=kube-dns"*) [[ -z ${STUB_DNS_NOT_READY:-} ]] ;;
    *"describe pods -l k8s-app=kube-dns"*) echo "stub describe: coredns-x not Ready" ;;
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
    *"ausearch"*) [[ -z ${STUB_DENIAL:-} ]] || echo 'type=AVC msg=audit(9.9:9): avc: denied path="/var/lib/stratum/x"' ;;
    *) ;;
  esac
}
STUB

run() { # run <branch|""> -> check-selinux output on stderr, exit status
  if [[ -n $1 ]]; then export BRANCH=$1; else unset BRANCH; fi
  CLUSTER_NAME=t OUT=${OUT:-$TEST_TMP/out} DIAG_DIR=${DIAG_DIR:-$TEST_TMP/diag} BACKEND_FILE=$TEST_TMP/backend.sh tools/ostests/check-selinux.sh 2>&1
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
for secret in eyJhbGciOiJSUzI1NiIs c2lnbmF0dXJl s3cr3tbearervalue LS0tLS1CRUdJTmNsaWVudGtleWJvZHk= s3cr3ttokenvalue MIIEowIBAAKCAQEA s3cr3tpemline s3cr3tonelinepem; do
  if grep -qF -- "$secret" "$d"; then fail "'$secret' survived redaction: $(cat "$d")"; fi
done
markers=$(grep -c 'REDACTED PRIVATE KEY' "$d" || true)
[[ $markers == 2 ]] || fail "want one marker per PEM block (2), got $markers: $(cat "$d")"
grep -q 'after-pem line survives' "$d" || fail "a line after a PEM block was dropped"
grep -q 'after-oneline-pem line survives' "$d" || fail "a line after a one-line PEM was dropped"
# A key with no END line (a truncated journal) loses its own body and nothing
# after it: the AVC section that follows it in the report is its own redact input.
rm -rf "$TEST_TMP/diag"
STUB_PEM_OPEN=1 STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
d=$TEST_TMP/diag/node-node1.txt
if grep -q 's3cr3tunterminatedbody' "$d"; then fail "an unterminated key's body survived: $(cat "$d")"; fi
grep -q '^### AVC since boot' "$d" || fail "an unterminated journal key took the AVC heading with it: $(cat "$d")"
grep -q '^type=AVC msg' "$d" || fail "an unterminated journal key took the AVC records with it"
grep -q '^stub up log' "$d" || fail "the up-log section before the key was lost"
rm -rf "$TEST_TMP/diag"
cmds=$TEST_TMP/cmds
STUB_CMD_LOG=$cmds STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
grep -q 'ausearch --input-logs ' "$cmds" || fail "ausearch does not read the audit logs directly"
grep -qF -- "^(node=[^ ]+ )?type=(AVC|USER_AVC|SELINUX_ERR)( |\$)" "$cmds" || fail "the AVC dump is not filtered to AVC-type records"
grep -q 'journalctl -u stratum -b ' "$cmds" || fail "the journal is not limited to the current boot"
# AVC-type records survive with and without a node= prefix, an ausearch read
# error survives (redacted), and PROCTITLE, which carries argv, does not.
rm -rf "$TEST_TMP/diag"
STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
d=$TEST_TMP/diag/node-node1.txt
grep -q '^type=AVC msg' "$d" || fail "a plain AVC record was dropped"
grep -q '^node=n1 type=USER_AVC' "$d" || fail "a node= prefixed record was dropped"
grep -q '^type=SELINUX_ERR' "$d" || fail "a SELINUX_ERR record was dropped"
grep -q 'ausearch: error reading the audit log --token REDACTED' "$d" || fail "the ausearch read error was lost or not redacted: $(cat "$d")"
if grep -q 'PROCTITLE\|pqrstu' "$d"; then fail "a PROCTITLE record reached the node file"; fi
if grep -q 'AVC_PATH' "$d"; then fail "an AVC_PATH record reached the node file"; fi

# A hung dump costs its own report only: node1's up-log read hangs, and the
# deadline moves on to its journal, its AVC dump and node2's reports. The
# process that holds the pipe is a grandchild of the dump (a nested sleep, as
# a transport under ssh would be), which a kill of the dump's direct children
# leaves running: it must be dead afterwards, and the run must not have waited
# out its 120s. The dump and its grandchild ignore TERM, so only the KILL
# after the grace period ends them.
rm -rf "$TEST_TMP/diag" "$TEST_TMP/out2"; mkdir "$TEST_TMP/out2"
printf 'controller node1\nworker node2\n' >"$TEST_TMP/out2/nodes"
start=$SECONDS
if out=$(OUT=$TEST_TMP/out2 DIAG_TIMEOUT=1 STUB_GC_PID=$TEST_TMP/gc.pid STUB_HANG_NODE=node1 STUB_DNS_NOT_READY=1 run release-1.35); then fail "passed with CoreDNS never Ready and a hung dump"; fi
(( SECONDS - start < 100 )) || fail "a hung dump held the run for $((SECONDS - start))s"
grep -q '1 check(s) failed on 2 SELinux node(s)' <<<"$out" || fail "failure summary lost to the hung dump: $out"
gc=$(cat "$TEST_TMP/gc.pid") || fail "the hung dump never started"
# kill -0 also succeeds for an exited, unreaped process: only a live one counts
st=$(ps -o stat= -p "$gc" 2>/dev/null || true)
if [[ -n $st && $st != Z* ]]; then kill "$gc"; fail "the hung dump's grandchild $gc outlived its deadline"; fi
grep -q '^type=AVC msg' "$TEST_TMP/diag/node-node1.txt" || fail "the hung dump took node1's later reports with it"
grep -q 'stub journal' "$TEST_TMP/diag/node-node2.txt" || fail "the hung dump took node2's report with it"
# Every report is isolated from the others: whichever one cannot be opened
# (a directory stands in its place) is skipped with a warning, the other two are
# still written, and the check keeps its own verdict.
for blocked in coredns.txt node-node1.txt node-node2.txt; do
  rm -rf "$TEST_TMP/diag"; mkdir -p "$TEST_TMP/diag/$blocked"
  if out=$(OUT=$TEST_TMP/out2 STUB_DNS_NOT_READY=1 run release-1.35); then fail "passed with CoreDNS never Ready and $blocked unwritable"; fi
  grep -q "cannot write $TEST_TMP/diag/$blocked" <<<"$out" || fail "no warning for the unwritable $blocked: $out"
  grep -q '1 check(s) failed on 2 SELinux node(s)' <<<"$out" || fail "failure summary lost to the unwritable $blocked: $out"
  for report in coredns.txt node-node1.txt node-node2.txt; do
    [[ $report != "$blocked" ]] || continue
    [[ -f $TEST_TMP/diag/$report ]] || fail "$report was not written when $blocked was unwritable"
    grep -q '^### ' "$TEST_TMP/diag/$report" || fail "$report is empty when $blocked was unwritable"
  done
done

# A write that fails after the file is open (a full disk) warns too, for every
# report, and the check keeps its verdict. A zero file-size limit makes each
# write fail with EFBIG, on Linux and macOS alike; XFSZ is ignored so the
# writer gets the error rather than the signal.
rm -rf "$TEST_TMP/diag"
if out=$( (trap '' XFSZ; ulimit -f 0; OUT=$TEST_TMP/out2 STUB_DNS_NOT_READY=1 run release-1.35) ); then fail "passed with CoreDNS never Ready and failing writes"; fi
for report in coredns.txt node-node1.txt node-node2.txt; do
  grep -q "cannot write $TEST_TMP/diag/$report" <<<"$out" || fail "no warning for a failed write to $report: $out"
done
# the limit also fails the script's own temp files, so only the verdict is asserted
grep -q 'check(s) failed on 2 SELinux node(s)' <<<"$out" || fail "failure summary lost to failing writes: $out"
if grep -q 'write error' <<<"$out"; then fail "a failed write is noisy: $out"; fi
# The logs are redacted before they are cut to length: a cut that lands inside a
# key block, BEGIN line gone, leaves nothing of the key. All four size-limited
# reads, the component logs among them.
rm -rf "$TEST_TMP/diag"
STUB_CUT=1 STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
d=$TEST_TMP/diag/node-node1.txt
if grep -q 's3cr3tcut-' "$d"; then fail "a key body survived a cut inside its block: $(grep 's3cr3tcut-' "$d" | head -3)"; fi
for source in up journal kubelet containerd; do
  grep -q "^last $source line" "$d" || fail "the end of the $source log is missing"
done
for c in kubelet containerd; do
  grep -q "^### tail /var/lib/stratum/log/$c.log" "$d" || fail "no $c log section"
done
[[ $(grep -ac 'bad byte' "$d") == 2 ]] || fail "a line with an invalid byte was lost"
if grep -q 'mnopqr' "$d"; then fail "a token on a line with an invalid byte survived"; fi

# Once the deadline for the whole collection has passed, the dumps left are
# marked as skipped, and the check still ends with its own summary and status.
rm -rf "$TEST_TMP/diag"; rc=0
out=$(OUT=$TEST_TMP/out2 DIAG_BUDGET=0 STUB_DNS_NOT_READY=1 run release-1.35) || rc=$?
[[ $rc == 1 ]] || fail "an expired deadline changed the exit status to $rc: $out"
grep -q '1 check(s) failed on 2 SELinux node(s)' <<<"$out" || fail "failure summary lost to an expired deadline: $out"
for report in coredns.txt:4 node-node1.txt:5 node-node2.txt:5; do
  skipped=$(grep -c '^skipped: the 0s deadline' "$TEST_TMP/diag/${report%:*}" || true)
  [[ $skipped == "${report#*:}" ]] || fail "${report%:*}: $skipped dumps marked skipped, want ${report#*:}"
done

# A dump gets no longer than what is left: node1's hung up-log read is cut at the
# 15s budget, not its own 90s, and everything after it is skipped.
rm -rf "$TEST_TMP/diag" "$TEST_TMP/gc.pid"; start=$SECONDS; rc=0
out=$(OUT=$TEST_TMP/out2 DIAG_BUDGET=15 STUB_GC_PID=$TEST_TMP/gc.pid STUB_HANG_NODE=node1 STUB_DNS_NOT_READY=1 run release-1.35) || rc=$?
[[ $rc == 1 ]] || fail "a deadline passed mid-dump changed the exit status to $rc: $out"
(( SECONDS - start < 70 )) || fail "a dump outlived the collection's deadline: $((SECONDS - start))s"
[[ -s $TEST_TMP/gc.pid ]] || fail "the dump under the deadline never started"
grep -q '^skipped: the 15s deadline' "$TEST_TMP/diag/node-node2.txt" || fail "node2's dumps were not marked skipped"

# A keyed value spread over a YAML block leaves none of its lines behind, and
# the line after each block survives.
rm -rf "$TEST_TMP/diag"
STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
d=$TEST_TMP/diag/node-node1.txt
if grep -q 's3cr3tblk-' "$d"; then fail "a block value survived redaction: $(grep 's3cr3tblk-' "$d" | head -5)"; fi
for n in 1 2 3 4 5 6 7 8 9 10 11 12 padded; do
  grep -q "next-$n: survives" "$d" || fail "the line after block $n was dropped"
done

# The same in the shapes kubelet and containerd write: no value survives, the
# drop is marked, and the next independent record is still there.
if grep -q 's3cr3t[kc]-' "$d"; then fail "a component block value survived: $(grep 's3cr3t[kc]-' "$d" | head -5)"; fi
for n in kv raw perline quoted escaped mention msg field json; do
  grep -q "after-$n survives" "$d" || fail "the record after the $n block was dropped"
done
grep -q 'after-cperline-survives' "$d" || fail "the record after containerd's per-line block was dropped"
grep -qF '[REDACTED: lines indented under a credential key]' "$d" || fail "dropped lines left no marker"
grep -qF '[REDACTED RECORD: a credential block in escaped text]' "$d" || fail "a dropped record left no marker"

# A time limit that is not a whole number is warned about and replaced: the
# diagnostics are still written, the checks after the CoreDNS wait still run (the
# denial scan is the last one) and the summary and exit status are the normal ones.
for var in DIAG_BUDGET DIAG_TIMEOUT; do
  for value in 0.5 090 soon; do
    rm -rf "$TEST_TMP/diag"; rc=0
    out=$(export "$var=$value"; STUB_DENIAL=1 STUB_DNS_NOT_READY=1 run release-1.35) || rc=$?
    [[ $rc == 1 ]] || fail "$var=$value: exit status $rc: $out"
    grep -q "$var='$value' is not a whole number" <<<"$out" || fail "$var=$value: no warning: $out"
    grep -q '2 check(s) failed on 1 SELinux node(s)' <<<"$out" || fail "$var=$value: the checks or summary after the diagnostics were lost: $out"
    grep -q '^stub journal' "$TEST_TMP/diag/node-node1.txt" || fail "$var=$value: no diagnostics written"
  done
done

# the Ready wait itself keeps its own deadline; every dump has the short one
bare=$(grep -E 'get nodes -o wide|describe pods|get events|get deploy,rs,pods' "$cmds" | grep -vc 'timeout 60 .*--request-timeout=20s' || true)
[[ $bare == 0 ]] || fail "$bare diagnostic kubectl call(s) have no deadline"
grep -q 'timeout 60 .*describe pods' "$cmds" || fail "the pod description was not asked for"
echo "test-check-selinux: ok"
