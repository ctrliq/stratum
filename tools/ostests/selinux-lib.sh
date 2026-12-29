#!/usr/bin/env bash
# Shared by check-selinux.sh, check-selinux-lifecycle.sh and upload-diag.sh.
# selinux_denials needs a backend sourced first, for backend_ssh.

# DENIALS matches an audit record that names a container, kubelet or Stratum
# type or path.
DENIALS='scontext=[^ ]*:(container_[a-z_]*|spc_t|kubelet_t)|tcontext=[^ ]*:(container_[a-z_]*|kubelet_[a-z_]*)|stratum'

# selinux_denials <handle>: the node's AVC, USER_AVC and SELINUX_ERR records
# since boot that match DENIALS, one per line; nothing when there are none.
selinux_denials() {
  backend_ssh "$1" "ausearch -m AVC,USER_AVC,SELINUX_ERR -ts boot 2>/dev/null | grep -E 'type=(AVC|USER_AVC|SELINUX_ERR)' | grep -E $(printf '%q' "$DENIALS") || true" </dev/null
}

# bounded <seconds> <command…>: run it, and kill everything it started once that
# many seconds have passed. Not timeout(1): it cannot run a function such as
# backend_ssh, stock macOS lacks it, and the uutils one on Ubuntu 26.04 sends
# its -k KILL to the command alone, so a child keeps the output open for as long
# as it likes. set -m gives the command its own process group (setsid(1) is not
# on macOS), and the watchdog signals the whole group: TERM, then KILL after a
# short grace, so a process anywhere under ssh or gcloud cannot hold a pipe
# open. The group is swept once more when the command returns, for a descendant
# it left behind. The watchdog's stdio is closed so its sleep cannot hold the
# pipe either.
bounded() {
  local secs=$1 pid wd rc i
  shift
  set -m
  "$@" &
  pid=$!
  { sleep "$secs"; kill -TERM -- "-$pid"; sleep 2; kill -KILL -- "-$pid"; } >/dev/null 2>&1 &
  wd=$!
  set +m
  # A bounded inside this one has groups of its own, which an outer deadline's
  # signal does not reach, so each passes it on.
  trap 'kill -KILL -- "-$pid" "-$wd" 2>/dev/null; exit 143' INT TERM
  wait "$pid"
  rc=$?
  trap - INT TERM
  kill -TERM -- "-$wd" >/dev/null 2>&1 || true
  { wait "$wd"; } 2>/dev/null || true # reaps it quietly: bash reports a killed job
  # a bounded inside a killed command needs a moment to pass the signal on
  for ((i = 0; rc > 128 && i < 20; i++)); do kill -0 -- "-$pid" 2>/dev/null || break; sleep 0.1; done
  kill -KILL -- "-$pid" >/dev/null 2>&1 || true
  return "$rc"
}
