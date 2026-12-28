#!/usr/bin/env bash
# Temporary, runs on a node. kubelet deletes a replaced static pod's logs, so:
#   watch      hard-links every etcd container's log as it appears (the link keeps all later writes)
#              and records every container exit containerd reports
#   dump NODE  prints both for publish.py, each log with its line count so a cut-off copy shows
set -u
KEPT=/var/log/etcd-kept
CTR=/var/lib/stratum/bin/ctr
case ${1:-} in
  watch)
    mkdir -p $KEPT
    # containerd starts after this and restarts during an upgrade: subscribe again each time.
    while :; do
      [[ ! -x $CTR ]] || "$CTR" --address /run/stratum/containerd/containerd.sock events 'topic=="/tasks/exit"' >>$KEPT/exits 2>/dev/null
      sleep 0.2
    done &
    while :; do
      for link in /var/log/containers/etcd-*_kube-system_etcd-*.log; do
        file=$(readlink -f "$link") && [[ -f $file ]] || continue
        id=${link%.log}
        id=${id##*-}
        inode=$(stat -c %i "$file") && [[ ! -e $KEPT/$id.$inode.log ]] && ln "$file" "$KEPT/$id.$inode.log"
      done
      sleep 0.2
    done
    ;;
  dump)
    node=$2
    for file in "$KEPT"/*.log; do
      [[ -f $file ]] || continue
      name=${file##*/}
      name=${name%.log}
      lines=$(wc -l <"$file")
      echo "@@log $node $name"
      head -n "$lines" "$file" | sed 's/^/@@| /'
      echo "@@endlog $node $name $((lines))"
      grep -F "\"${name%%.*}\"" "$KEPT/exits" 2>/dev/null | sed "s/^/@@exit $node /"
    done
    echo "@@dumped $node"
    ;;
  *)
    echo "usage: $0 watch | dump NODE" >&2
    exit 2
    ;;
esac
