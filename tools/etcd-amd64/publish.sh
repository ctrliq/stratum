#!/usr/bin/env bash
# Temporary: turns what run-etcd-upgrade.sh saved into the files to publish, and fails on any etcd
# restart, crash line or missing log. Runs even after a failed or killed check.
#
# usage: publish.sh <outdir> <single|ha> <etcd version under test>
set -euo pipefail
[[ $# -eq 3 ]] || { sed -n '5p' "$0" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
raw=$1/raw pub=$1/public kind=$2 new=$3
mkdir -p "$raw/logs" "$pub"
if [[ $kind == ha ]]; then nodes=(cp1 cp2 cp3); else nodes=(single); fi

# A pod's log files are N.log, N being the restart count.
rc=0
report() {
  local node f pod restarts bad version found
  for node in "${nodes[@]}"; do
    if ! grep -rqE "\"(etcd-version|local-server-version)\":\"$new\"" "$raw/logs/$node" 2>/dev/null; then
      echo "FAIL $node: no saved log from etcd $new"; rc=1
    fi
    found=
    for f in "$raw/logs/$node"/*/*; do
      [[ -f $f ]] || continue
      found=1; pod=${f%/*}; pod=${pod##*_}; restarts=${f##*/}; restarts=${restarts%%.*}
      bad=$(grep -cE '"level":"(panic|fatal)"|found data inconsistency| F (panic|fatal error):|SIGSEGV' "$f" || true)
      version=$(grep -m1 -oE '"(etcd-version|local-server-version)":"[0-9.]+"' "$f" | cut -d'"' -f4 || true)
      echo "$node pod ${pod:0:8} started $(head -1 "$f" | cut -c1-19): etcd ${version:-?}, restarts=$restarts, crash-or-inconsistency lines=$bad"
      [[ $restarts == 0 && $bad == 0 ]] || { echo "FAIL $node: etcd restarted or logged a crash"; rc=1; }
    done
    [[ -n $found ]] || { echo "FAIL $node: no etcd logs saved"; rc=1; }
  done
}
report >"$pub/etcd-report.txt"

# One file per node under a fixed name, every pod instance in it.
for node in "${nodes[@]}"; do
  for f in "$raw/logs/$node"/*/*; do
    [[ -f $f ]] || continue
    pod=${f%/*}
    echo "===== pod ${pod##*_} ${f##*/} ====="
    cat "$f"
  done | python3 "$here/redact.py" >"$pub/etcd-$node.log"
done

if [[ -f $raw/host.txt ]]; then
  cp "$raw/host.txt" "$pub/host.txt"
  awk 'NF==3{if(!n++){m=$1; u=$2; p=$2} if($1<m)m=$1; if($2>p)p=$2} END{if(n)printf "lowest MemAvailable %.1f GiB; docker disk used grew %.1f GiB\n", m/1048576, (p-u)/1048576}' "$raw/host.txt" >>"$pub/etcd-report.txt"
fi
cat "$pub/etcd-report.txt"
exit $rc
