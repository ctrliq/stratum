#!/usr/bin/env bash
# Temporary: every check in etcd-data.sh must fail when its command fails or answers nothing.
set -euo pipefail
. "$(dirname "$0")/etcd-data.sh"
fail() { :; }
K=kubectl
bad=0
expect() {  # ok|FAIL description command...
  local want=$1 what=$2 got; shift 2
  got=$(verdict t "$@" 2>/dev/null | tail -1)
  [[ $got == "@@check t $want" ]] || { echo "not ok: $what: wanted $want, got '$got'"; bad=1; }
}

# Stubs: ANSWER is what etcdctl or kubectl prints, STATUS what it exits with.
ctl() { printf '%s' "$ANSWER"; return "$STATUS"; }
run() { printf '%s' "$ANSWER"; return "$STATUS"; }

# The reviewer's example: the alarm command fails and prints nothing.
ANSWER='' STATUS=1; expect FAIL "alarm command fails silently" no_alarms
ANSWER='' STATUS=0; expect FAIL "alarm command says nothing" no_alarms
ANSWER='{"header":{"revision":1}}' STATUS=1; expect FAIL "alarm command answers but fails" no_alarms
ANSWER='{"header":{"revision":1},"alarms":[{"memberID":1,"alarm":1}]}' STATUS=0; expect FAIL "an alarm is raised" no_alarms
ANSWER='{"header":{"revision":1}}' STATUS=0; expect ok "no alarm" no_alarms

ANSWER='' STATUS=1; expect FAIL "digest: kubectl fails" out_is "" digest a
ANSWER='' STATUS=0; expect FAIL "digest: kubectl prints nothing" digest a
ANSWER='x' STATUS=1; expect FAIL "digest: kubectl fails after output" digest a
expect FAIL "both sides empty" out_is "" true
expect FAIL "command prints the value and fails" out_is x sh -c 'echo x; exit 1'
expect ok "same value" out_is x echo x
expect FAIL "sha of a missing file" sha /no/such/file
ANSWER='' STATUS=1; expect FAIL "set not written" written a 300

ANSWER='' STATUS=1; expect FAIL "etcd status fails" version_is 3.7.3
ANSWER='' STATUS=0; expect FAIL "etcd status is empty" version_is ""
expect FAIL "member versions are empty" cluster_versions
ANSWER='[]' STATUS=0; expect FAIL "no members" cluster_versions
ANSWER='' STATUS=1; expect FAIL "member hashes fail" same_hash
ANSWER='' STATUS=0; expect FAIL "member hashes are empty" same_hash

ANSWER='0|{}|2026-01-01T00:00:00Z' STATUS=0; expect ok "etcd running" etcd_running n
ANSWER='0||2026-01-01T00:00:00Z' STATUS=0; expect ok "etcd running, no lastState" etcd_running n
ANSWER='1|{}|2026-01-01T00:00:00Z' STATUS=0; expect FAIL "etcd restarted" etcd_running n
ANSWER='0|{"terminated":{"exitCode":2}}|2026-01-01T00:00:00Z' STATUS=0; expect FAIL "an earlier exit" etcd_running n
ANSWER='0|{}|' STATUS=0; expect FAIL "not running" etcd_running n
ANSWER='0|{}|2026-01-01T00:00:00Z' STATUS=1; expect FAIL "pod read fails" etcd_running n
ANSWER='' STATUS=0; expect FAIL "pod read is empty" etcd_running n

(( bad == 0 )) && echo "check self-test ok"
exit "$bad"
