# shellcheck shell=bash disable=SC2034  # OK and DIGEST are read by the scripts that source this
# Sourced by the two temporary etcd upgrade checks, and by test-checks.sh. Needs run() (a command
# on the node with the admin kubeconfig), ctl() (etcdctl), K and fail().
#
# Every assertion is a command that returns non-zero when anything it needs fails or answers with
# nothing, called through verdict. publish.py passes a run only if each id it expects was printed
# ok and never FAIL, so a check that is skipped is not a pass either.
NS=etcd-data

verdict() {  # ID command... — sets OK, for the steps the rest of a check depends on
  local id=$1; shift
  if "$@"; then OK=1; echo "@@check $id ok"; else OK=0; echo "@@check $id FAIL"; fail "$id"; fi
}
out_is() {  # WANT command... — the command succeeds and prints exactly WANT, which is not empty
  local want=$1 got=; shift
  if got=$("$@") && [[ -n $want && $got == "$want" ]]; then return 0; fi
  echo "want '$want', got '$got'"; return 1
}
sha() { local out; out=$(sha256sum "$1") && [[ -n $out ]] && echo "${out%% *}"; }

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
  local out
  out=$(run "$K ${2:+--server $2} -n $NS get configmaps,secrets -l set=$1 -o jsonpath='{range .items[*]}{.kind}/{.metadata.name} {.metadata.uid} {.metadata.resourceVersion} {.data}{\"\\n\"}{end}'") &&
    [[ -n $out ]] &&
    sort <<<"$out" | python3 -c 'import sys,hashlib; l=sys.stdin.read().splitlines(); print(len(l), hashlib.sha256("\n".join(l).encode()).hexdigest()[:16])'
}
written() {  # NAME COUNT — writes the set; leaves the digest of its COUNT ConfigMaps and Secret in DIGEST
  local got re="^$(($2 + 1)) [0-9a-f]{16}\$"
  DIGEST=
  write_set "$1" "$2" && got=$(digest "$1") && [[ $got =~ $re ]] && DIGEST=$got
}

# "version storageVersion" of the local member
etcd_status() {
  ctl endpoint status -w json | python3 -c 'import json,sys; s=json.load(sys.stdin)[0]["Status"]; print(s["version"], s["storageVersion"])'
}
version_is() { local got; got=$(etcd_status) && [[ -n $1 && ${got%% *} == "$1" ]]; }
# "version/storageVersion" of all three members
cluster_versions() {
  ctl endpoint status --cluster -w json | python3 -c 'import json,sys; s=json.load(sys.stdin); print(",".join(sorted(x["Status"]["version"]+"/"+x["Status"]["storageVersion"] for x in s))) if len(s)==3 else sys.exit(1)'
}
# every member hashes its own copy of the keyspace at one revision
same_hash() {
  local out rev
  out=$(ctl endpoint status -w json) &&
    rev=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])[0]["Status"]["header"]["revision"])' "$out") &&
    [[ $rev =~ ^[1-9][0-9]*$ ]] &&
    ctl endpoint hashkv --cluster --rev="$rev" -w json |
    python3 -c 'import json,sys; h=[m["HashKV"]["hash"] for m in json.load(sys.stdin)]; sys.exit(0 if len(h)==3 and len(set(h))==1 else 1)'
}
no_alarms() {  # an answer with a header and no alarm; no answer is a failure
  local out
  out=$(ctl alarm list -w json) &&
    python3 -c 'import json,sys; r=json.loads(sys.argv[1]); sys.exit(0 if r.get("header") and not r.get("alarms") else 1)' "$out"
}
etcd_running() {  # NODE — its mirror pod shows etcd running, never restarted, with no earlier exit
  local out re='^0\|(\{\})?\|[0-9]{4}-'
  out=$(run "$K get pod -n kube-system etcd-$1 -o jsonpath='{.status.containerStatuses[0].restartCount}|{.status.containerStatuses[0].lastState}|{.status.containerStatuses[0].state.running.startedAt}'") &&
    [[ $out =~ $re ]]
}
