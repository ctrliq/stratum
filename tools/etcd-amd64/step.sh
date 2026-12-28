#!/usr/bin/env bash
# Temporary: the workflow step that runs the test. All of the test's output, stderr and trace
# included, goes to a private file. What reaches the job log is this script's fixed text and
# numbers it reads from the runner itself.
#
# usage: step.sh <checkout> <single|ha> <release tag> <outdir>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=${4:?usage: step.sh <checkout> <single|ha> <release tag> <outdir>}
mkdir -p "$out"
# In case the runner dies and nothing is uploaded. sleep writes nowhere, so it cannot hold the step open.
while sleep "${HEARTBEAT_SECONDS:-60}" >/dev/null 2>&1; do
  memory=$(awk '/^MemAvailable/{print $2+0}' /proc/meminfo 2>/dev/null) || memory=
  disk=$(df -Pk "$out" 2>/dev/null | awk 'NR==2{print $4+0}') || disk=
  echo "heartbeat: ${SECONDS}s, MemAvailable KiB=$memory, disk free KiB=$disk"
done &
beat=$!
trap 'kill "$beat" 2>/dev/null || true' EXIT
rc=0
# The runner's own channels are public too (a step summary shows on the run page): the test gets none.
env -u GITHUB_STEP_SUMMARY -u GITHUB_OUTPUT -u GITHUB_ENV -u GITHUB_PATH -u GITHUB_STATE \
  "$here/run-etcd-upgrade.sh" "$@" >"$out/wrapper.log" 2>&1 || rc=$?
echo "test step exit status $rc"
exit "$rc"
