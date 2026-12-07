#!/usr/bin/env bash
# Offline coverage for check-mixed-arch.sh's verdict. It runs the real script
# against a fake kubectl that plays a cluster with two amd64 nodes and one
# arm64 node, and a fake sleep. A live run on a healthy cluster shows only the
# pass path, so each failure the check must catch is played here too: an
# answer from the wrong architecture, no answer, and an NXDOMAIN reply from
# the cluster DNS Service or from the CoreDNS copy on arm64.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d)
trap 'rm -rf -- "$WORK"' EXIT
mkdir -p "$WORK/bin"

printf '#!/bin/sh\nexit 0\n' >"$WORK/bin/sleep"

# The amd64 server is 10.244.0.5 behind NodePort 30001, the arm64 server
# 10.244.1.5 behind 30002. FAKE_WRONG and FAKE_SILENT name a URL part that gets
# the other machine's answer, or no answer and a wget error on stderr. The only
# Ready CoreDNS is on amd64 cp1, so the check starts a copy on arm64 w1, at
# 10.244.1.53. FAKE_NXDOMAIN names the DNS server that answers NXDOMAIN, with
# busybox's Server header: an IP, or "service" for the cluster DNS Service,
# whose 10.96.0.10 contains the API's 10.96.0.1.
cat >"$WORK/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FAKE_CALLS"
ready='"status":{"conditions":[{"type":"Ready","status":"True"}]}'
case "$*" in
  "get nodes") ;;
  "get nodes -l kubernetes.io/arch=amd64 -o json")
    echo "{\"items\":[{\"metadata\":{\"name\":\"cp1\",\"labels\":{\"node-role.kubernetes.io/control-plane\":\"\"}},$ready},{\"metadata\":{\"name\":\"w0\",\"labels\":{}},$ready}]}" ;;
  "get nodes -l kubernetes.io/arch=arm64 -o json")
    echo "{\"items\":[{\"metadata\":{\"name\":\"w1\",\"labels\":{}},$ready}]}" ;;
  "get node w0 -o jsonpath="*InternalIP*) echo 10.0.0.3 ;;
  "get node w1 -o jsonpath="*InternalIP*) echo 10.0.0.4 ;;
  "get node cp1 -o jsonpath="*arch*) echo amd64 ;;
  "get node "*" -o json")
    echo '{"status":{"images":[{"names":["docker.io/library/busybox@sha256:aa","docker.io/library/busybox:1.38"]}]}}' ;;
  "-n kube-system get pods -l k8s-app=cilium "*) echo pod/cilium-x ;;
  "-n kube-system exec pod/cilium-x -c cilium-agent -- cilium-dbg status")
    echo 'KubeProxyReplacement:   True   [ens4   10.0.0.3 (Direct Routing)]' ;;
  "-n kube-system get pods -l k8s-app=kube-dns "*) printf '10.244.0.9 cp1 True\n10.244.1.9 w1 False\n' ;;
  "-n kube-system get deployment coredns -o json")
    echo '{"spec":{"template":{"spec":{"serviceAccountName":"coredns","affinity":{"podAntiAffinity":{}},"containers":[{"name":"coredns"}]}}}}' ;;
  "-n kube-system delete pod -l stratum-mixed-arch=dns "* | "-n kube-system wait "* | "-n kube-system describe pods "*) ;;
  "-n kube-system get pod stratum-mixed-arch-dns-arm64 "*) echo 10.244.1.53 ;;
  "-n default get service kubernetes "*) echo 10.96.0.1 ;;
  "delete namespace "* | "create namespace "* | "-n stratum-mixed-arch wait "*) ;;
  "apply -f -") cat >>"$FAKE_APPLIED" ;;
  "-n stratum-mixed-arch get pod server-amd64 "*) echo 10.244.0.5 ;;
  "-n stratum-mixed-arch get pod server-arm64 "*) echo 10.244.1.5 ;;
  "-n stratum-mixed-arch get service server-amd64-np "*) echo 30001 ;;
  "-n stratum-mixed-arch get service server-arm64-np "*) echo 30002 ;;
  "-n stratum-mixed-arch exec client-amd64 -- awk "*) echo stratum-mixed-arch.svc.cluster.local ;;
  "-n stratum-mixed-arch exec client-"*" -- wget "*)
    url=${!#}
    case $url in
      *10.244.0.5:* | *server-amd64.* | *:30001/) answer=x86_64 other=aarch64 ;;
      *10.244.1.5:* | *server-arm64.* | *:30002/) answer=aarch64 other=x86_64 ;;
      *) exit 1 ;;
    esac
    if [[ -n ${FAKE_SILENT:-} && $url == *"$FAKE_SILENT"* ]]; then
      echo 'wget: download timed out' >&2
      exit 1
    fi
    [[ -n ${FAKE_WRONG:-} && $url == *"$FAKE_WRONG"* ]] && answer=$other
    echo "$answer" ;;
  "-n stratum-mixed-arch exec client-"*" -- nslookup "*)
    name=$7 server=${8:-10.96.0.10}
    printf 'Server:\t\t%s\nAddress:\t%s:53\n\n' "$server" "$server"
    if [[ ${FAKE_NXDOMAIN:-} == "${8:-service}" ]]; then
      printf "** server can't find %s: NXDOMAIN\n\n" "$name"
      exit 1
    fi
    printf 'Name:\t%s\nAddress: 10.96.0.1\n\n' "$name" ;;
  "-n stratum-mixed-arch get pods -o wide" | "-n stratum-mixed-arch describe pods") ;;
  *) echo "fake kubectl: unhandled '$*'" >&2; exit 1 ;;
esac
EOF
chmod +x "$WORK/bin/sleep" "$WORK/bin/kubectl"

fail=0
bad() { echo "test-ostests-mixed-arch: FAIL  $*" >&2; fail=$((fail + 1)); }

run() {  # VAR=value... -> OUTPUT, RC, CALLS, APPLIED
  : >"$WORK/calls"; : >"$WORK/applied"
  set +e
  OUTPUT=$(env PATH="$WORK/bin:$PATH" FAKE_CALLS="$WORK/calls" FAKE_APPLIED="$WORK/applied" "$@" \
    tools/ostests/check-mixed-arch.sh 2>&1)
  RC=$?
  set -e
  CALLS=$(cat "$WORK/calls")
  APPLIED=$(cat "$WORK/applied")
}

copy_deleted() {  # NAME: every exit deletes the CoreDNS copy
  [[ $CALLS == *"-n kube-system delete pod -l stratum-mixed-arch=dns --ignore-not-found --wait=false"* ]] \
    || bad "$1 left the CoreDNS copy in kube-system"
}

# want_fail NAME WANT VAR=value...: the check fails, names WANT and leaves its namespace.
want_fail() {
  local name=$1 want=$2 before=$fail; shift 2
  run "$@"
  if [[ $RC -eq 0 ]]; then bad "$name passed:"; echo "$OUTPUT" >&2; return; fi
  [[ $OUTPUT == *"$want"* ]] || { bad "$name did not report '$want':"; echo "$OUTPUT" >&2; }
  [[ $CALLS != *"delete namespace stratum-mixed-arch --wait=false"* ]] || bad "$name deleted the namespace it must leave"
  copy_deleted "$name"
  if (( fail == before )); then echo "  ok    $name fails"; fi
}

run
if [[ $RC -ne 0 ]]; then bad "a healthy cluster failed:"; echo "$OUTPUT" >&2; fi
[[ $OUTPUT == *"amd64: node w0 "* ]] || bad "the amd64 node is not the worker w0 before the control plane cp1"
[[ $OUTPUT == *"ok: pod, ClusterIP, NodePort and DNS between amd64 (w0) and arm64 (w1)"* ]] || bad "a healthy cluster printed no verdict line"
[[ $CALLS == *"delete namespace stratum-mixed-arch --wait=false"* ]] || bad "a pass left the namespace"
copy_deleted "a pass"
[[ $OUTPUT == *"ok arm64 -> CoreDNS on amd64 (cp1)"* ]] || bad "the arm64 client did not resolve through the amd64 CoreDNS"
[[ $OUTPUT == *"ok amd64 -> CoreDNS on arm64 (w1, copy)"* ]] || bad "the amd64 client did not resolve through a CoreDNS copy on arm64"
[[ $CALLS != *" 10.244.1.9"* ]] || bad "the check queried the CoreDNS pod that is not Ready"
[[ $APPLIED == *'"name": "stratum-mixed-arch-dns-arm64"'* && $APPLIED == *'"kubernetes.io/hostname": "w1"'* ]] \
  || bad "the CoreDNS copy is not pinned to the arm64 node w1"
[[ $APPLIED != *podAntiAffinity* ]] || bad "the CoreDNS copy kept the Deployment's anti-affinity"
(( fail == 0 )) && echo "  ok    a healthy cluster passes"

want_fail "an answer from the wrong architecture" \
  "amd64 -> arm64 ClusterIP by name (http://server-arm64.stratum-mixed-arch.svc.cluster.local/): answered 'x86_64', want aarch64" \
  FAKE_WRONG=server-arm64.
want_fail "no answer" "amd64 -> arm64 pod IP (http://10.244.1.5:8080/): no answer" FAKE_SILENT=10.244.1.5
# The cluster is gone after a CI run, so the log must hold the reason.
[[ $OUTPUT == *"    wget: download timed out"* ]] || { bad "no answer did not log wget's error:"; echo "$OUTPUT" >&2; }
want_fail "an NXDOMAIN reply from the DNS Service" \
  "amd64: kubernetes.default.svc.cluster.local does not resolve through the cluster DNS Service" FAKE_NXDOMAIN=service
[[ $OUTPUT == *"    ** server can't find kubernetes.default.svc.cluster.local: NXDOMAIN"* ]] \
  || { bad "an NXDOMAIN reply from the DNS Service did not log the reply:"; echo "$OUTPUT" >&2; }
want_fail "an NXDOMAIN reply from the arm64 CoreDNS copy" \
  "amd64: kubernetes.default.svc.cluster.local does not resolve through CoreDNS 10.244.1.53 on arm64 (w1, copy)" \
  FAKE_NXDOMAIN=10.244.1.53

(( fail == 0 )) || exit 1
echo 'test-ostests-mixed-arch: ok'
