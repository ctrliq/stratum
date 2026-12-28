#!/usr/bin/env bash
# Temporary: runs one etcd upgrade and rollback check in a stratum checkout, and keeps every etcd
# pod's log. kubelet deletes a replaced static pod's logs, so they are copied out while the check runs.
#
# usage: PREVIOUS=<released stratum> run-etcd-upgrade.sh <checkout> <single|ha> <release tag> <outdir>
#
# <outdir>/public is for publishing and is redacted; <outdir>/raw is not. publish.sh finishes it.
set -euo pipefail
[[ $# -eq 4 && -f ${PREVIOUS:-} ]] || { sed -n '5p' "$0" >&2; exit 2; }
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
raw=$out/raw pub=$out/public
mkdir -p "$raw/logs" "$pub"
# Short of the workflow step's own limit, so a hang is recorded here and not cut off there.
limit=${TEST_TIMEOUT:-2700}

installed=("$repo/tools/inttest/etcd-data.sh" "$repo/tools/inttest/$name.sh")
poller=
cleanup() { [[ -z $poller ]] || kill "$poller" 2>/dev/null || true; rm -f "${installed[@]}"; }
trap cleanup EXIT
cp "$here/etcd-data.sh" "$repo/tools/inttest/"
sed "s/previous=[^ ]*/previous=$tag/" "$here/$name.sh" >"$repo/tools/inttest/$name.sh"
chmod +x "$repo/tools/inttest/$name.sh"

if [[ $kind == ha ]]; then nodes=(--filter "name=^ske-inttest-$name-cp"); else nodes=(--filter "volume=ske-inttest-$name"); fi

# State of a run about to be killed. ps shows process names only: arguments carry join tokens.
hang_report() {
  local c
  echo "=== no result after $1s ==="
  date -u
  uptime
  timeout 20 docker ps -a --format '{{.Names}} {{.Status}}' || true
  timeout 20 docker stats --no-stream --format '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}' || true
  for c in $(timeout 20 docker ps -q "${nodes[@]}"); do
    echo "--- processes in $(timeout 10 docker inspect -f '{{.Config.Hostname}}' "$c") (pid ppid state name)"
    timeout 20 docker exec "$c" ps -o pid,ppid,stat,comm || echo "docker exec did not answer"
    echo "--- supervisor log (tail)"
    timeout 20 docker exec "$c" sh -c 'tail -n 40 /tmp/stratum.log | cut -c1-400' || true
  done
  sudo -n dmesg 2>/dev/null | grep -iE 'out of memory|oom-kill|killed process|hung task|blocked for more' | tail -20 || true
}

collect() {
  local c n t f pod start=$SECONDS beat=0 dumped=
  t=$(mktemp -d)
  while :; do
    for c in $(timeout 20 docker ps -q "${nodes[@]}"); do
      n=single; [[ $kind == single ]] || n=$(timeout 20 docker inspect -f '{{.Config.Hostname}}' "$c")
      timeout 30 docker exec "$c" sh -c 'cd /var/log/pods && tar cf - kube-system_etcd-*' 2>/dev/null | tar xf - -C "$t" 2>/dev/null || true
      # A rolled-back pod reuses the original's directory name: save each log under its first timestamp.
      for f in "$t"/*/etcd/*; do
        [[ -s $f ]] || continue
        pod=${f#"$t"/}; pod=${pod%%/*}
        mkdir -p "$raw/logs/$n/$pod"
        cp "$f" "$raw/logs/$n/$pod/${f##*/}.$(head -1 "$f" | cut -d' ' -f1 | tr -d :)"
      done
      rm -rf "${t:?}"/*
      # memory available, disk used and free (KiB) on the docker host
      timeout 20 docker exec "$c" sh -c 'echo "$(awk "/^MemAvailable/{print \$2}" /proc/meminfo) $(df -Pk /var/lib/stratum | awk "NR==2{print \$3, \$4}")"' >>"$raw/host.txt" 2>/dev/null || true
    done
    # Into the job log as it happens, in case the runner dies and nothing is uploaded.
    if (( SECONDS - start >= beat )); then
      beat=$((beat + 60))
      echo "heartbeat $(date -u +%T) elapsed=$((SECONDS - start))s mem-avail/disk-used/disk-free-KiB=$(tail -1 "$raw/host.txt" 2>/dev/null | tr ' ' /) etcd-log-files=$(find "$raw/logs" -type f | wc -l | tr -d ' ') restarted-logs=$(find "$raw/logs" -type f ! -name '0.log*' | wc -l | tr -d ' ')"
    fi
    if [[ -z $dumped ]] && (( SECONDS - start >= limit - 60 )); then
      dumped=1
      hang_report $((SECONDS - start)) 2>&1 | python3 "$here/redact.py" | tee "$pub/hang.txt" || true
    fi
    sleep 3
  done
}
collect & poller=$!

echo "host: $(uname -m), docker server: $(docker version --format '{{.Server.Arch}}'), previous: $tag" | tee "$pub/check.log"
set +e
PREVIOUS=$PREVIOUS timeout -k 120 "$limit" "$repo/tools/inttest-run.sh" "tools/inttest/$name.sh" 2>&1 |
  python3 "$here/redact.py" | tee -a "$pub/check.log"
rc=${PIPESTATUS[0]}
set -e
kill "$poller" 2>/dev/null || true; poller=
if [[ $rc == 124 || $rc == 137 ]]; then
  echo "  FAIL  timed out after ${limit}s" | tee -a "$pub/check.log"
  # A container outlives its killed docker client.
  { timeout 20 docker ps -aq --filter "name=ske-inttest-"; timeout 20 docker ps -q "${nodes[@]}"; } |
    xargs -r timeout 120 docker rm -f >/dev/null 2>&1 || true
fi
echo "exit $rc" | tee -a "$pub/check.log"
exit "$rc"
