#!/usr/bin/env bash
# Temporary: runs one etcd upgrade and rollback check in a stratum checkout. Everything the run
# prints or leaves behind goes to <outdir>/raw, which stays on the runner; publish.py turns that
# into what may be published. This script's own output is times and counts.
#
# usage: PREVIOUS=<released stratum> run-etcd-upgrade.sh <checkout> <single|ha> <release tag> <outdir>
set -euo pipefail
[[ $# -eq 4 && -f ${PREVIOUS:-} ]] || { sed -n '5,6p' "$0" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$1" && pwd) kind=$2 tag=$3
mkdir -p "$4"; out=$(cd "$4" && pwd)
case $kind in
  single) name=check-zz-etcd-upgrade ;;
  ha) name=check-zz-etcd-upgrade-ha ;;
  *) echo "second argument: single or ha" >&2; exit 2 ;;
esac
[[ -f $repo/dist/stratum ]] || { echo "no $repo/dist/stratum" >&2; exit 1; }
[[ ! -e $out/raw ]] || { echo "$out/raw exists; give a new outdir" >&2; exit 1; }
raw=$out/raw
mkdir -p "$raw"
limit=${TEST_TIMEOUT:-2700}

tests=$repo/tools/inttest
installed=("$tests/etcd-data.sh" "$tests/node-evidence.sh" "$tests/$name.sh")
test_pid=
cleanup() { [[ -z $test_pid ]] || kill -KILL -- "-$test_pid" 2>/dev/null || true; rm -f "${installed[@]}"; }
trap cleanup EXIT
cp "$here/etcd-data.sh" "$here/node-evidence.sh" "$tests/"
sed "s/previous=unset/previous=$tag/" "$here/$name.sh" >"$tests/$name.sh"
chmod +x "$tests/$name.sh"

if [[ $kind == ha ]]; then nodes=(--filter "name=^ske-inttest-$name-cp"); else nodes=(--filter "volume=ske-inttest-$name"); fi
containers() { timeout 20 docker ps -q "${nodes[@]}"; }
node_of() { if [[ $kind == single ]]; then echo single; else timeout 10 docker inspect -f '{{.Config.Hostname}}' "$1"; fi; }

# What is known of a run about to be killed.
snapshot() {
  local c n
  echo "elapsed $1" >"$raw/hang"
  for c in $(containers); do
    n=$(node_of "$c") || continue
    { echo "container $n $(timeout 10 docker inspect -f '{{.State.Status}}' "$c")"
      echo "stats $n $(timeout 20 docker stats --no-stream --format '{{.CPUPerc}} {{.MemUsage}}' "$c")"
      timeout 20 docker exec "$c" ps -o stat,comm | sed "1d; s/^ */ps $n /"
    } >>"$raw/hang" 2>&1 || true
    timeout 60 docker exec "$c" bash /inttest/node-evidence.sh dump "$n" >>"$raw/evidence-hang" 2>/dev/null || true
  done
  sudo -n dmesg 2>/dev/null | grep -iE 'out of memory|oom-kill|killed process|hung task|blocked for more' |
    tail -50 | sed 's/^/dmesg /' >>"$raw/hang" || true
}

echo "starting: $name, previous $tag"
# Its own process group, so the whole test can be killed, after the snapshot and not before.
set -m
PREVIOUS=$PREVIOUS "$repo/tools/inttest-run.sh" "tools/inttest/$name.sh" >"$raw/check.log" 2>&1 </dev/null &
test_pid=$!
set +m
start=$SECONDS beat=0 rc=
while kill -0 "$test_pid" 2>/dev/null; do
  if (( SECONDS - start >= limit )); then
    echo "no result after $((SECONDS - start))s: taking a snapshot and stopping the test"
    snapshot $((SECONDS - start))
    kill -TERM -- "-$test_pid" 2>/dev/null || true
    sleep 10
    kill -KILL -- "-$test_pid" 2>/dev/null || true
    rc=124
    # A container outlives its killed docker client.
    { timeout 20 docker ps -aq --filter "name=ske-inttest-"; containers; } |
      xargs -r timeout 120 docker rm -f >/dev/null 2>&1 || true
    break
  fi
  # memory available, disk used and free (KiB) on the docker host
  for c in $(containers); do
    sample=$(timeout 20 docker exec "$c" sh -c 'echo "$(awk "/^MemAvailable/{print \$2}" /proc/meminfo) $(df -Pk /var/lib/stratum | awk "NR==2{print \$3, \$4}")"' 2>/dev/null) &&
      [[ $sample =~ ^[0-9]+\ [0-9]+\ [0-9]+$ ]] && echo "$sample" >>"$raw/host.txt" || true
  done
  # Into the job log as it happens, in case the runner dies and nothing is uploaded.
  if (( SECONDS - start >= beat )); then
    beat=$((beat + 60))
    echo "heartbeat $(date -u +%T) elapsed=$((SECONDS - start))s mem-avail/disk-used/disk-free-KiB=$(tail -1 "$raw/host.txt" 2>/dev/null | tr ' ' /) checks-ok=$(grep -c '^@@check [a-z0-9-]* ok$' "$raw/check.log" || true) checks-failed=$(grep -c '^@@check [a-z0-9-]* FAIL$' "$raw/check.log" || true)"
  fi
  sleep 3
done
if [[ -z $rc ]]; then
  rc=0; wait "$test_pid" || rc=$?
fi
test_pid=
echo "$rc" >"$raw/rc"
echo "test exit status $rc"
exit "$rc"
