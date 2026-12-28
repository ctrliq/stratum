#!/usr/bin/env bash
# Temporary, runs on a node. kubelet deletes a replaced static pod's logs, so:
#   watch      hard-links every etcd container's log as it appears (the link keeps all later writes),
#              and containerd's log, so that dump can tell it is still the same file
#   dump NODE  prints for publish.py: each etcd log, containerd's record of the etcd containers it
#              created and of every exit, and what is running now
# containerd's log is the record, not its event stream: an upgrade restarts containerd several times,
# which drops the stream each time, while the supervisor appends to the one log throughout.
set -u
KEPT=${ETCD_KEPT:-/var/log/etcd-kept}
ROOT=${SKE_ROOT:-/var/lib/stratum}
RECORD=$ROOT/log/containerd.log
# Beside the log: /var/lib/stratum is its own filesystem, so the link cannot live in $KEPT.
FOLLOWED=$RECORD.followed
CTR=$ROOT/bin/ctr
case ${1:-} in
  watch)
    mkdir -p "$KEPT"
    ln -f "$RECORD" "$FOLLOWED" && head -n 1 "$RECORD" >"$KEPT/record.first"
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
    copy=$(mktemp)
    for file in "$KEPT"/*.log; do
      [[ -f $file ]] || continue
      name=${file##*/}
      name=${name%.log}
      cp "$file" "$copy" || continue
      echo "@@log $node $name"
      awk '{print "@@| " $0}' "$copy"
      echo "@@endlog $node $name $(awk 'END{print NR}' "$copy")"
      # a last record with no newline was still being written, or never finished
      [[ -z $(tail -c 1 "$copy") ]] || echo "@@unterminated $node $name"
    done
    # Replaced or truncated since watch began: print no record, which publish.py reports as missing.
    if [[ $RECORD -ef $FOLLOWED && $(head -n 1 "$RECORD") == "$(cat "$KEPT/record.first")" ]]; then
      grep -E 'msg="CreateContainer within sandbox .*name:\\"etcd\\"|msg="received container exit event' "$RECORD" >"$copy"
      sed "s/^/@@ctrd $node /" "$copy"
      echo "@@record $node $(($(wc -l <"$copy")))"
    fi
    "$CTR" --address /run/stratum/containerd/containerd.sock -n k8s.io tasks ls 2>/dev/null |
      awk -v node="$node" '$3 == "RUNNING" {print "@@running " node " " $1}'
    echo "@@dumped $node"
    rm -f "$copy"
    ;;
  *)
    echo "usage: $0 watch | dump NODE" >&2
    exit 2
    ;;
esac
