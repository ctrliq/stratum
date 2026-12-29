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

# interleaved_block: a block value logged line by line, another source's record
# between its first line and its value, and more lines after it than the node
# keeps.
interleaved_block() {
  local p='I1222 19:01:04.073204   95578'
  echo "before-block survives"
  printf '%s\n' "$p server.go:42]     token: |" "$p sync.go:10] \"Syncing pod\"" "$p server.go:42]       s3cr3t-interleaved"
  for ((i = 1; i <= 600; i++)); do echo "after-block $i"; done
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
      echo "ExecStart=stratum up --token abcdef.0123456789abcdef --certificate-key $(printf 'a%.0s' {1..64})"
      [[ -z ${STUB_PEM_OPEN:-} ]] || printf '%s\n' '-----BEGIN PRIVATE KEY-----' 's3cr3tunterminatedbody'
      [[ -z ${STUB_CUT:-} ]] || cut_key journal 500 ;;
    /var/lib/stratum/log/*.log)
      local c=${2##*/}; c=${c%.log}
      echo "stub $c log"
      printf 'bad byte \377 before --token mnopqr.0123456789abcdef\n'
      [[ -z ${STUB_CUT:-} ]] || cut_key "$c" 500
      [[ -z ${STUB_BLOCK:-} || $c != kubelet ]] || interleaved_block ;;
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
    *"logs -l k8s-app=kube-dns"*"--previous"*) echo "stub previous coredns log" ;;
    *"logs -l k8s-app=kube-dns"*) printf '%s\n' "stub coredns log" "plugin/kubernetes: --token stuvwx.0123456789abcdef" ;;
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
grep -qx 'stub coredns log' "$TEST_TMP/diag/coredns.txt" || fail "no CoreDNS log in coredns.txt"
grep -qx 'stub previous coredns log' "$TEST_TMP/diag/coredns.txt" || fail "no previous CoreDNS log in coredns.txt"
if grep -q 'stuvwx' "$TEST_TMP/diag/coredns.txt"; then fail "a token in the CoreDNS log was not redacted"; fi
# An unusable diagnostics path must not change the verdict or cut the run short.
touch "$TEST_TMP/notadir"
if out=$(STUB_DNS_NOT_READY=1 DIAG_DIR=$TEST_TMP/notadir/d run release-1.35); then fail "passed with CoreDNS never Ready and no diagnostics path"; fi
grep -q 'cannot create' <<<"$out" || fail "no diagnostics-path warning: $out"
grep -q '1 check(s) failed on 1 SELinux node(s)' <<<"$out" || fail "failure summary lost to the diagnostics path: $out"
# The directory and reports are owner-only, also when they were there before with
# wider modes, and a symlink in a report's place is replaced, not written through.
rm -rf "$TEST_TMP/diag"; mkdir -m 755 "$TEST_TMP/diag"
echo stale >"$TEST_TMP/diag/coredns.txt"; chmod 644 "$TEST_TMP/diag/coredns.txt"
echo untouched >"$TEST_TMP/target"; ln -s "$TEST_TMP/target" "$TEST_TMP/diag/node-node1.txt"
(umask 022; STUB_DNS_NOT_READY=1 run release-1.35) >/dev/null 2>&1 || true
mode() { local m; m=$(ls -ld "$1"); echo "${m:0:10}"; }
[[ $(mode "$TEST_TMP/diag") == drwx------ ]] || fail "the diagnostics directory is $(mode "$TEST_TMP/diag")"
for report in coredns.txt node-node1.txt; do
  [[ $(mode "$TEST_TMP/diag/$report") == -rw------- ]] || fail "$report is $(mode "$TEST_TMP/diag/$report")"
done
[[ $(cat "$TEST_TMP/target") == untouched ]] || fail "a report was written through a symlink"
# A symlink in the directory's place is rejected however its path is spelled,
# and nothing behind it is written or has its mode changed.
rm -rf "$TEST_TMP/diag"; mkdir -p "$TEST_TMP/elsewhere/sub"; chmod 755 "$TEST_TMP/elsewhere"
ln -s "$TEST_TMP/elsewhere" "$TEST_TMP/diag"
for spelling in '' / // /. /./ /sub/..; do
  out=$(STUB_DNS_NOT_READY=1 DIAG_DIR=$TEST_TMP/diag$spelling run release-1.35) || true
  grep -q 'cannot create or secure' <<<"$out" || fail "a symlinked diagnostics directory was accepted as diag$spelling: $out"
  [[ $(mode "$TEST_TMP/elsewhere") == drwxr-xr-x && $(ls -A "$TEST_TMP/elsewhere") == sub ]] \
    || fail "diag$spelling was followed through the symlink"
done
rm -rf "$TEST_TMP/diag" "$TEST_TMP/elsewhere"
# A directory that cannot be made owner-only costs the diagnostics, not the
# CoreDNS failure, its summary or the exit status.
mkdir "$TEST_TMP/nochmod"; printf '#!/bin/sh\nexit 1\n' >"$TEST_TMP/nochmod/chmod"; chmod +x "$TEST_TMP/nochmod/chmod"
rc=0
out=$(PATH=$TEST_TMP/nochmod:$PATH STUB_DNS_NOT_READY=1 run release-1.35) || rc=$?
[[ $rc == 1 ]] || fail "a failed chmod changed the exit status to $rc: $out"
grep -q 'cannot create or secure' <<<"$out" || fail "no warning for a failed chmod: $out"
grep -q 'FAIL CoreDNS never became Ready' <<<"$out" || fail "the CoreDNS failure was lost to a failed chmod: $out"
grep -q '1 check(s) failed on 1 SELinux node(s)' <<<"$out" || fail "failure summary lost to a failed chmod: $out"
rm -rf "$TEST_TMP/diag"
STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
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
for report in coredns.txt:6 node-node1.txt:5 node-node2.txt:5; do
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

# A multi-line credential value drops the rest of its own log: no line of it
# survives an interleaved record, the lines before it do, the marker outlives
# the node's tail, and the next dumps in the report are whole.
rm -rf "$TEST_TMP/diag"
STUB_BLOCK=1 STUB_DNS_NOT_READY=1 run release-1.35 >/dev/null 2>&1 || true
d=$TEST_TMP/diag/node-node1.txt
marker='[REDACTED: the rest of this log was dropped at a multi-line credential value]'
if grep -q 's3cr3t-interleaved\|sync\.go\|^after-block' "$d"; then fail "lines after a block start survived: $(grep 's3cr3t-interleaved\|sync\.go\|^after-block' "$d" | head -5)"; fi
grep -q '^before-block survives' "$d" || fail "the lines before the block were lost"
grep -qxF -- "$marker" "$d" || fail "the dropped rest left no marker"
grep -q '^stub containerd log' "$d" || fail "the block took the next dump with it"
grep -q '^type=AVC msg' "$d" || fail "the block took the AVC records with it"

# Every shape that starts such a value, redacted twice as a node's log is: only
# what came before, the line itself and the marker are left.
eval "$(sed -n '/^redact() {/,/^}/p' tools/ostests/check-selinux.sh)"
k='I1222 19:01:04.073204   95578 server.go:42]'
c='time="2026-12-22T19:01:04.073254000-05:00" level=error'
for start in '  token: |' '- client-key-data: >-' '  client-certificate-data: |2- # pem' $'\t    client-key-data: |' \
  'Dec 22 10:00:00 n1 stratum[1]:   token: |' "$k \"    client-key-data: >-\" file=\"admin.conf\"" "$c msg=\"    token: |\"" \
  '  token : |' '  client-certificate-data : >' $'  token: |\r' $'  client-key-data: >- \r' "  'token': |"; do
  out=$(printf '%s\n' before "$start" unrelated '      s3cr3t-value' after | redact | redact)
  [[ $out == before$'\n'*$'\n'"$marker" && $(grep -c '' <<<"$out") == 3 ]] || fail "after '$start': $out"
done
# A double-quoted value that does not close on its line drops the rest too, and
# keeps none of its first line.
for start in '  token: "s3cr3t-first' $'  token : "s3cr3t-first \\' $'  client-key-data: "s3cr3t-first\r' \
  '  client-certificate-data: "' "$k token: \"s3cr3t first half" '  "token": "s3cr3t-a\"s3cr3t-b' "  'token': \"s3cr3t-first"; do
  out=$(printf '%s\n' before "$start" '      s3cr3t-value"' after | redact | redact)
  [[ $out == before$'\n'*REDACTED$'\n'"$marker" && $(grep -c '' <<<"$out") == 3 && $out != *s3cr3t* ]] || fail "after '$start': $out"
done
# One that does close drops nothing.
for closed in '  token: "s3cr3t-v"' $'  token : "s3cr3t-v"\r' '  token: "s3cr3t\"v" # note' '{"token": "s3cr3t-v", "a": "b"}'; do
  out=$(printf '%s\n' "$closed" after | redact | redact)
  [[ $out == *$'\n'after ]] || fail "closed value '$closed' dropped the rest: $out"
done
# After a credential key and its colon nothing of the line is left, however the
# key is quoted and whatever the value holds; the next line is.
for line in 'token: "s3cr3t-a s3cr3t-b"' 'token: "s3cr3t-a,s3cr3t-b"' 'token: "s3cr3t-a\"s3cr3t-b"' \
  "token: 's3cr3t-a s3cr3t-b'" 'token: s3cr3t-a,s3cr3t-b s3cr3t-c' $'token:\t"s3cr3t-a s3cr3t-b"' \
  'token : s3cr3t-a' '"token" : "s3cr3t-a s3cr3t-b"' "'token': 's3cr3t-a s3cr3t-b'" \
  "$c msg=\"{\\\"token\\\": \\\"s3cr3t-a s3cr3t-b\\\"}\"" '{\\\"token\\\" : \\\"s3cr3t-a,s3cr3t-b\\\"}' \
  'client-key-data : s3cr3t-a s3cr3t-b' '"client-certificate-data": "s3cr3t-a s3cr3t-b"'; do
  out=$(printf '%s\n' "$line" after | redact | redact)
  [[ $out == *": REDACTED"$'\n'after && $out != *s3cr3t* ]] || fail "line '$line': $out"
done
# Ordinary lines, with no credential key and colon, come through unchanged.
plain=$(printf '%s\n' "$k \"SyncLoop ADD\" source=\"api\" pods=[\"kube-system/coredns-x\"]" \
  "$c msg=\"failed to pull image \\\"pause:3.10\\\": not found\" error=\"connection refused\"" \
  'msg="failed to fetch anonymous token, status 401"' '    TokenExpirationSeconds:  3607' \
  'tokens: 2' 'type=AVC msg=audit(1.1:1): avc: denied { read } for pid=1' '-----BEGIN CERTIFICATE-----')
out=$(redact <<<"$plain" | redact)
[[ $out == "$plain" ]] || fail "ordinary lines were changed: $out"
# Two ids of 64 hex can still be told apart, a certificate key is never shown
# past its first 12 however it is written, and a second pass changes nothing.
id1=$(printf 'a1%.0s' {1..32}) id2=$(printf 'b2%.0s' {1..32})
once=$(printf '%s\n' "container=$id1" "container=$id2" | redact)
[[ $once == "container=${id1:0:12}-REDACTED"$'\n'"container=${id2:0:12}-REDACTED" ]] || fail "two ids: $once"
[[ $(redact <<<"$once") == "$once" ]] || fail "a second pass changed the ids: $(redact <<<"$once")"
key=$(printf '0123456789abcdef%.0s' {1..4})
for line in "$key" "certificate key $key" "--certificate-key $key" "--certificate-key=$key" $'--certificate-key \\\n'"$key" \
  "\"--certificate-key\", \"$key\""; do
  once=$(redact <<<"$line")
  [[ $once == *REDACTED* && $once != *${key:0:13}* && $once != *${key:12}* ]] || fail "certificate key in '$line': $once"
  [[ $(redact <<<"$once") == "$once" ]] || fail "a second pass changed '$once'"
done
# Two private keys interleaved: the first END does not end the redaction while
# the other block is open, on separate lines or on one.
b='-----BEGIN RSA PRIVATE KEY-----' e='-----END RSA PRIVATE KEY-----'
for keys in "$b|s3cr3t-1|$b|s3cr3t-2|$e|s3cr3t-3|$e" "$b|s3cr3t-1|$b s3cr3t-2 $e|s3cr3t-3|$e" \
  "$b|s3cr3t-1|$e $b|s3cr3t-2|$e" "$b $b s3cr3t-1 $e|s3cr3t-2|$e" "$e $b|s3cr3t-1|$e" \
  "client-key-data: $b|s3cr3t-1|$e"; do
  out=$(tr '|' '\n' <<<"before|$keys|after" | redact | redact)
  [[ $out == before$'\n''[REDACTED PRIVATE KEY]'$'\n'after ]] || fail "keys '$keys': $out"
done
# One that never closes still drops the rest, and a block value that starts
# inside a key block still drops the rest after it.
out=$(tr '|' '\n' <<<"before|$b|s3cr3t-1|$b|s3cr3t-2|$e|s3cr3t-3|after" | redact | redact)
[[ $out == before$'\n''[REDACTED PRIVATE KEY]' ]] || fail "an outer key that never closed: $out"
out=$(tr '|' '\n' <<<"before|$b|  token: >|$e|  s3cr3t-value|after" | redact | redact)
[[ $out == before$'\n''[REDACTED PRIVATE KEY]'$'\n'"$marker" ]] || fail "a block value inside a key block: $out"
# Escaped onto one line, the value is all in its record, which alone goes.
for record in "$k \"bad token: |\\n  s3cr3t-msg\"" "$c msg=\"x\" error=\"    token: >-\\n      s3cr3t-field\" id=abc" \
  "$c msg=\"users:\\n    client-key-data: |\\n      s3cr3t-conf\"" "$c msg=\"    token : |\\n  s3cr3t-spaced\"" "$c msg=\"{\\\"token\\\": |\\n  s3cr3t-json\\n}\""; do
  out=$(printf '%s\n' "$record" after | redact | redact)
  [[ $out == "[REDACTED RECORD: a credential block in escaped text]"$'\n'after ]] || fail "record '$record': $out"
done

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
bare=$(grep -E 'get nodes -o wide|describe pods|logs -l k8s-app|get events|get deploy,rs,pods' "$cmds" | grep -vc 'timeout 60 .*--request-timeout=20s' || true)
[[ $bare == 0 ]] || fail "$bare diagnostic kubectl call(s) have no deadline"
grep -q 'timeout 60 .*describe pods' "$cmds" || fail "the pod description was not asked for"
logs='logs -l k8s-app=kube-dns --all-containers --prefix --ignore-errors --tail=200'
grep -qF -- "$logs 2>&1" "$cmds" || fail "the CoreDNS logs were not asked for"
grep -qF -- "$logs --previous 2>&1" "$cmds" || fail "the previous CoreDNS logs were not asked for"
# check-selinux-lifecycle.sh's recheck: the controllers share one 600s rollout
# wait, with CoreDNS down the check still runs, under a deadline, and the step
# fails the same way whatever it returns.
waits=$TEST_TMP/waits
# rechecked <check status> <attempt…>: recheck with three controllers, the nth
# rollout wait taking <seconds> of a simulated clock and ending with <status>,
# given as <seconds>:<status>, "all" being the whole --timeout. Leaves the
# controller and --timeout of each wait in $waits.
rechecked() {
  : >"$waits"
  # shellcheck disable=SC2329,SC2034  # the eval'd recheck uses these
  (
    eval "$(sed -n '/^recheck() {/,/^}/p' tools/ostests/check-selinux-lifecycle.sh)"
    verdict=$1 CONTROLLERS=(c1 c2 c3) K=kubectl
    shift
    attempts=("$@") n=0
    on() {
      local limit=${2##*--timeout=} took=${attempts[n]%:*}
      limit=${limit%s}
      echo "$1 $limit" >>"$waits"
      [[ $took != all ]] || took=$limit
      end=$((end - took)) # time passing, as recheck's deadline sees it
      n=$((n + 1))
      return "${attempts[n - 1]#*:}"
    }
    bounded() { [[ $2 == on ]] || echo "deadline $1"; shift; "$@"; }
    log() { echo "log: $*"; }
    die() { echo "die: $*"; exit 1; }
    checker() { echo "check ran"; return "$verdict"; }
    CHECK=checker
    recheck "the step"
  )
}
# waited <controller:seconds…>: exactly these waits, in order; the real clock
# may take a few seconds off each.
waited() {
  local h limit want got=()
  while read -r h limit; do got+=("$h $limit"); done <"$waits"
  [[ ${#got[@]} == "$#" ]] || return 1
  for want; do
    read -r h limit <<<"${got[0]}"
    [[ $h == "${want%:*}" ]] && ((limit <= ${want#*:} && limit > ${want#*:} - 30)) || return 1
    got=("${got[@]:1}")
  done
}
died="die: CoreDNS did not become available again after the step"
down="deadline 1500"$'\n'"check ran"$'\n'"$died"
passed="log: check-selinux.sh after the step"$'\n'"check ran"
for verdict in 0 1; do
  rc=0; out=$(rechecked $verdict all:1) || rc=$?
  [[ $rc == 1 && $out == "$down" ]] || fail "CoreDNS down, check exits $verdict: status $rc: $out"
  waited c1:600 || fail "a rollout that never finishes was not waited for once, 600s in all: $(<"$waits")"
done
rc=0; out=$(rechecked 0 all:0) || rc=$?
[[ $rc == 0 && $out == "$passed" ]] || fail "a passing recheck: status $rc: $out"
waited c1:600 || fail "a passing recheck: status $rc: $out waits: $(<"$waits")"
rc=0; out=$(rechecked 0 10:255 100:0) || rc=$?
[[ $rc == 0 && $out == "$passed" ]] || fail "first controller unreachable: status $rc: $out"
waited c1:600 c2:590 || fail "first controller unreachable: status $rc: $out waits: $(<"$waits")"
rc=0; out=$(rechecked 0 200:255 100:0) || rc=$?
[[ $rc == 0 && $out == "$passed" ]] || fail "a controller dropped mid-wait: status $rc: $out"
waited c1:600 c2:400 || fail "a controller dropped mid-wait: status $rc: $out waits: $(<"$waits")"
rc=0; out=$(rechecked 0 200:255 all:1) || rc=$?
[[ $rc == 1 && $out == "$down" ]] || fail "never finishes after a drop: status $rc: $out"
waited c1:600 c2:400 || fail "never finishes after a drop: status $rc: $out waits: $(<"$waits")"
rc=0; out=$(rechecked 0 1:1 1:1 1:1) || rc=$?
[[ $rc == 1 && $out == "$down" ]] || fail "every controller failing at once: status $rc: $out"
waited c1:600 c2:599 c3:598 || fail "every controller failing at once: status $rc: $out waits: $(<"$waits")"
rc=0; out=$(rechecked 1 all:0) || rc=$?
[[ $rc == 1 && $out == *$'\n'"die: the SELinux check failed after the step" ]] || fail "a failing check: status $rc: $out"

# A check that hangs is killed with everything it started, both a plain command
# and one in a process group of its own, as a diagnostic dump is. So is a
# rollout wait that never returns.
cat >"$TEST_TMP/hang" <<'HANG'
#!/usr/bin/env bash
source tools/ostests/selinux-lib.sh
hang() { sh -c 'echo $$ >>"$0"; exec sleep 60' "$PIDS"; }
case $HANG in dump) { bounded 90 hang; } | cat ;; plain) hang ;; esac
HANG
chmod +x "$TEST_TMP/hang"
for mode in plain dump rollout; do
  : >"$TEST_TMP/pids"
  rc=0 start=$SECONDS
  out=$(
    eval "$(sed -n '/^recheck() {/,/^}/p' tools/ostests/check-selinux-lifecycle.sh)"
    source tools/ostests/selinux-lib.sh
    eval "real_$(declare -f bounded)"
    # shellcheck disable=SC2329,SC2034  # the eval'd recheck uses these
    {
      CONTROLLERS=(c1) K=kubectl CHECK=$TEST_TMP/hang
      on() {
        [[ $2 == *"rollout status"* ]] || return 0
        [[ $HANG != rollout ]] || sh -c 'echo $$ >>"$0"; exec sleep 60' "$PIDS"
        return 1
      }
      bounded() { shift; real_bounded 2 "$@"; }
      die() { echo "die: $*"; exit 1; }
    }
    HANG=$mode PIDS=$TEST_TMP/pids
    export HANG PIDS
    recheck "the step"
  ) || rc=$?
  [[ $rc == 1 && $out == "$died" ]] || fail "a hung check ($mode): status $rc: $out"
  ((SECONDS - start < 30)) || fail "a hung check ($mode) was not killed at its deadline"
  [[ -s $TEST_TMP/pids ]] || fail "the hung check ($mode) never started"
  # a dump's group is killed a moment after recheck returns
  for ((i = 0; i < 20; i++)); do kill -0 "$(<"$TEST_TMP/pids")" 2>/dev/null || break; sleep 0.1; done
  ! kill -0 "$(<"$TEST_TMP/pids")" 2>/dev/null || fail "a hung check ($mode) left a process running"
done
# upload-diag.sh, run from a copy of the tree against a fake gcloud. It must
# exit 0 whatever gcloud does, because teardown is the next step.
u=$TEST_TMP/upload
mkdir -p "$u/tools/ostests" "$u/bin"
cp tools/ostests/upload-diag.sh tools/ostests/selinux-lib.sh "$u/tools/ostests/"
cat >"$u/bin/gcloud" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$GCLOUD_LOG"
case ${GCLOUD_MODE:-} in
  fail) echo "ERROR: 403" >&2; exit 1 ;;
  # both hold the output through a child: one ignores TERM with it, the other
  # dies on TERM and leaves it behind
  hang) trap '' TERM; sleep 60; : ;;
  orphan) (trap '' TERM; exec sleep 60) & wait ;;
esac
FAKE
chmod +x "$u/bin/gcloud"
upload() { # upload <fake gcloud mode> [cluster] -> output; fails the test on a non-zero exit
  PATH=$u/bin:$PATH GCLOUD_LOG=$u/gcloud.log GCLOUD_MODE=$1 UPLOAD_TIMEOUT=1 GITHUB_RUN_ATTEMPT=2 \
    CLUSTER_NAME=${2-ske-1-0} PULUMI_BACKEND_URL=gs://stub-bucket/state "$u/tools/ostests/upload-diag.sh" 2>&1 \
    || fail "upload-diag.sh ($1) exited $?, which would mark the step failed"
}
out=$(upload ok)
[[ -z $out && ! -e $u/gcloud.log ]] || fail "a run with no report was not skipped quietly: $out"
mkdir -p "$u/_output/selinux-diag/ske-1-0"
echo report-body >"$u/_output/selinux-diag/ske-1-0/coredns.txt"
out=$(upload ok "")
[[ $out == "::warning::SELinux diagnostics not uploaded: CLUSTER_NAME is empty" && ! -e $u/gcloud.log ]] \
  || fail "with no cluster name the reports were not left alone: $out"
dest=gs://stub-bucket/selinux-diag/ske-1-0/attempt-2
out=$(upload ok)
[[ $out == "SELinux diagnostics uploaded to $dest/" ]] || fail "upload: $out"
[[ $(cat "$u/gcloud.log") == "storage rsync --recursive _output/selinux-diag/ske-1-0 $dest" ]] \
  || fail "gcloud was called as: $(cat "$u/gcloud.log")"
out=$(upload fail)
grep -q "^::warning::.*$dest/ failed or timed out (exit 1)" <<<"$out" || fail "no warning for a failed upload: $out"
for mode in hang orphan; do
  start=$SECONDS
  out=$(upload $mode)
  grep -q "^::warning::.*failed or timed out" <<<"$out" || fail "no warning for a hung upload ($mode): $out"
  (( SECONDS - start < 40 )) || fail "a hung upload was not stopped ($mode): $((SECONDS - start))s"
done
# In the workflow: after the second GCP auth, before teardown, and no artifact.
steps=$(sed -n '/^  ostests:/,/^  mixed-arch:/p' .github/workflows/weekly.yml \
  | grep -oE '^ +(- uses: google-github-actions/auth|run: tools/ostests/upload-diag\.sh|- name: teardown)' \
  | sed -E 's/^ +(- uses: |- name: |run: )?//' | tr '\n' ' ')
[[ $steps == "google-github-actions/auth google-github-actions/auth tools/ostests/upload-diag.sh teardown " ]] \
  || fail "weekly.yml's ostests steps are out of order: $steps"
if grep -q 'name: selinux-diag' .github/workflows/weekly.yml; then fail "the diagnostics are still a public artifact"; fi
echo "test-check-selinux: ok"
