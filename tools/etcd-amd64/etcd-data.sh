# Sourced by the two temporary etcd upgrade checks. Needs run(): run a command on a node.
NS=etcd-data
write_set() {  # NAME COUNT — ConfigMaps and one Secret, labelled set=NAME
  local name=$1 count=$2 i
  { printf 'apiVersion: v1\nkind: Namespace\nmetadata: {name: %s}\n' "$NS"
    for i in $(seq 1 "$count"); do
      printf -- '---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s-%s, namespace: %s, labels: {set: %s}}\ndata: {value: "%s-%s-%s"}\n' \
        "$name" "$i" "$NS" "$name" "$name" "$i" "$RANDOM$RANDOM$RANDOM"
    done
    printf -- '---\napiVersion: v1\nkind: Secret\nmetadata: {name: %s-secret, namespace: %s, labels: {set: %s}}\nstringData: {value: "%s"}\n' \
      "$name" "$NS" "$name" "$RANDOM$RANDOM$RANDOM"
  } | run "$K apply -f - >/dev/null"
}
digest() {  # NAME [apiserver URL] — count and hash of name, uid, resourceVersion and data
  run "$K ${2:+--server $2} -n $NS get configmaps,secrets -l set=$1 -o jsonpath='{range .items[*]}{.kind}/{.metadata.name} {.metadata.uid} {.metadata.resourceVersion} {.data}{\"\\n\"}{end}'" \
    | sort | python3 -c 'import sys,hashlib; l=sys.stdin.read().splitlines(); print(len(l), hashlib.sha256("\n".join(l).encode()).hexdigest()[:16])'
}
