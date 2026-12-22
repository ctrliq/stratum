#!/usr/bin/env bash
# Checks pod, Service and DNS traffic between the architectures of a cluster
# that has amd64 and arm64 nodes: the weekly's mixed leg (matrix.sh mixed), or
# any cluster a kubeconfig reaches.
#
# Usage: tools/ostests/check-mixed-arch.sh
#   $KUBECONFIG   the cluster; kubectl must be on PATH
#
# It takes one Ready node of each architecture, a worker before a control
# plane, and runs a server pod and a client pod on each. The server answers
# HTTP with its own `uname -m`, behind a ClusterIP Service and a NodePort
# Service. From each client to the other architecture's server:
#   - pod to pod, on the server pod's IP
#   - the ClusterIP Service, by its DNS name
#   - the NodePort Service, on the InternalIP of each of the two nodes
# Every answer must name the other architecture's machine, so an answer from
# the wrong pod fails. Each client must also resolve kubernetes.default through
# the cluster DNS Service and through every Ready CoreDNS pod by its IP. An
# architecture with no Ready CoreDNS pod gets a copy of the CoreDNS
# Deployment's pod on its node for the run, so each client also resolves
# through a CoreDNS on the other architecture.
#
# The images are the ones both nodes already hold (the payload's), so nothing
# is pulled. On a pass it deletes its namespace. On a failure it leaves the
# namespace for inspection, and the next run deletes it first. The CoreDNS
# copy is in kube-system, and every exit deletes it.
set -euo pipefail

NS=stratum-mixed-arch
ARCHES=(amd64 arm64)
DNS_COPY=stratum-mixed-arch=dns

log() { echo "check-mixed-arch: $*" >&2; }
die() { echo "check-mixed-arch: $*" >&2; exit 1; }

fails=0
fail() { log "FAIL $*"; fails=$((fails + 1)); }

command -v kubectl >/dev/null || die "kubectl not found on PATH"
kubectl get nodes >/dev/null || die "cannot reach the cluster (KUBECONFIG=${KUBECONFIG:-unset})"

machine_of() { case $1 in amd64) echo x86_64 ;; arm64) echo aarch64 ;; esac; }

# pick_node ARCH: a Ready node of that architecture, a worker before a control plane.
pick_node() {
  kubectl get nodes -l "kubernetes.io/arch=$1" -o json | python3 -c '
import json, sys
ready = [n for n in json.load(sys.stdin)["items"]
         if any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"])]
ready.sort(key=lambda n: ("node-role.kubernetes.io/control-plane" in n["metadata"].get("labels", {}),
                          n["metadata"]["name"]))
if ready:
    print(ready[0]["metadata"]["name"])'
}

internal_ip() {
  kubectl get node "$1" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' | awk '{print $1}'
}

# busybox_on NODE: the busybox image names the node holds, by tag.
busybox_on() {
  kubectl get node "$1" -o json | python3 -c '
import json, sys
for img in json.load(sys.stdin)["status"].get("images", []):
    for name in img.get("names", []):
        if "/busybox:" in name and "@" not in name:
            print(name)' | sort -u
}

NODE=() NODE_IP=()
for a in "${ARCHES[@]}"; do
  n=$(pick_node "$a")
  [[ -n $n ]] || die "the cluster has no Ready $a node"
  ip=$(internal_ip "$n")
  [[ -n $ip ]] || die "node $n has no InternalIP"
  NODE+=("$n") NODE_IP+=("$ip")
  log "$a: node $n ($ip)"
done

IMAGE=$(comm -12 <(busybox_on "${NODE[0]}") <(busybox_on "${NODE[1]}") | head -1)
[[ -n $IMAGE ]] || die "no busybox image is on both ${NODE[0]} and ${NODE[1]}"
log "image $IMAGE"

# The Cilium agent's view of its devices on each node, for the log: a pinned
# spec.network.cilium.devices list shows here.
for i in "${!ARCHES[@]}"; do
  pod=$(kubectl -n kube-system get pods -l k8s-app=cilium --field-selector "spec.nodeName=${NODE[$i]}" -o name | head -1)
  [[ -n $pod ]] || { fail "no Cilium agent on ${NODE[$i]}"; continue; }
  status=$(kubectl -n kube-system exec "$pod" -c cilium-agent -- cilium-dbg status 2>/dev/null || true)
  line=$(grep -m1 '^KubeProxyReplacement:' <<<"$status" || true)
  log "${ARCHES[$i]}: cilium on ${NODE[$i]}: ${line:-status unavailable}"
done

kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout=180s >/dev/null
kubectl -n kube-system delete pod -l "$DNS_COPY" --ignore-not-found --wait=true --timeout=180s >/dev/null
kubectl create namespace "$NS" >/dev/null

# The cluster's Ready CoreDNS pods, one "ip node arch" line each.
dns=$(kubectl -n kube-system get pods -l k8s-app=kube-dns \
  -o jsonpath='{range .items[*]}{.status.podIP} {.spec.nodeName} {.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' |
  while read -r ip node ready; do
    [[ -n $ip && $ready == True ]] || continue
    echo "$ip $node $(kubectl get node "$node" -o jsonpath='{.metadata.labels.kubernetes\.io/arch}')"
  done)
[[ -n $dns ]] || fail "no Ready CoreDNS pod"

# fetch writes each attempt's stderr here, apart from the body on stdout.
# Every exit deletes it with the CoreDNS copy.
FETCH_ERR=$(mktemp)
trap 'kubectl -n kube-system delete pod -l "$DNS_COPY" --ignore-not-found --wait=false >/dev/null 2>&1 || true; rm -f -- "$FETCH_ERR"' EXIT
copies=
for i in "${!ARCHES[@]}"; do
  awk -v a="${ARCHES[$i]}" '$3 == a {f = 1} END {exit !f}' <<<"$dns" && continue
  copies="$copies $i"
  kubectl -n kube-system get deployment coredns -o json | python3 -c '
import json, sys
spec = json.load(sys.stdin)["spec"]["template"]["spec"]
spec.pop("affinity", None)
spec["nodeSelector"] = {"kubernetes.io/hostname": sys.argv[1]}
print(json.dumps({"apiVersion": "v1", "kind": "Pod", "spec": spec,
                  "metadata": {"name": sys.argv[2], "namespace": "kube-system", "labels": {"stratum-mixed-arch": "dns"}}}))' \
    "${NODE[$i]}" "stratum-mixed-arch-dns-${ARCHES[$i]}" | kubectl apply -f - >/dev/null
done

# Restricted-profile pods, so a cluster that enforces Pod Security admits them.
pods() {  # arch node
  local a=$1 node=$2
  cat <<EOF
---
apiVersion: v1
kind: Pod
metadata: {name: server-$a, namespace: $NS, labels: {app: server, arch: $a}}
spec:
  nodeSelector: {kubernetes.io/hostname: $node}
  tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists, effect: NoSchedule}]
  securityContext: {runAsNonRoot: true, runAsUser: 65534, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: c
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", "mkdir -p /tmp/www && uname -m >/tmp/www/index.html && exec httpd -f -p 8080 -h /tmp/www"]
    securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
    readinessProbe: {tcpSocket: {port: 8080}, periodSeconds: 2}
---
apiVersion: v1
kind: Pod
metadata: {name: client-$a, namespace: $NS}
spec:
  nodeSelector: {kubernetes.io/hostname: $node}
  tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists, effect: NoSchedule}]
  securityContext: {runAsNonRoot: true, runAsUser: 65534, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: c
    image: $IMAGE
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", "exec sleep 3600"]
    securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
---
apiVersion: v1
kind: Service
metadata: {name: server-$a, namespace: $NS}
spec:
  selector: {app: server, arch: $a}
  ports: [{port: 80, targetPort: 8080}]
---
apiVersion: v1
kind: Service
metadata: {name: server-$a-np, namespace: $NS}
spec:
  type: NodePort
  selector: {app: server, arch: $a}
  ports: [{port: 80, targetPort: 8080}]
EOF
}
for i in "${!ARCHES[@]}"; do pods "${ARCHES[$i]}" "${NODE[$i]}"; done | kubectl apply -f - >/dev/null

if ! kubectl -n "$NS" wait --for=condition=Ready pod --all --timeout=300s >/dev/null; then
  kubectl -n "$NS" get pods -o wide >&2 || true
  kubectl -n "$NS" describe pods >&2 || true
  die "the check pods did not become Ready; namespace $NS is left for inspection"
fi
if [[ -n $copies ]]; then
  if ! kubectl -n kube-system wait --for=condition=Ready pod -l "$DNS_COPY" --timeout=300s >/dev/null; then
    kubectl -n kube-system describe pods -l "$DNS_COPY" >&2 || true
    die "the CoreDNS copy did not become Ready"
  fi
  for i in $copies; do
    ip=$(kubectl -n kube-system get pod "stratum-mixed-arch-dns-${ARCHES[$i]}" -o jsonpath='{.status.podIP}')
    dns="$dns"$'\n'"$ip ${NODE[$i]} ${ARCHES[$i]} copy"
  done
fi

# indent: stdin to stderr, each line indented, so a command's own output
# stands apart from the check's log lines.
indent() { sed 's/^/    /' >&2; }

# fetch CLIENT_ARCH URL: the body the client gets, retried while a new
# endpoint reaches every Cilium agent. If no attempt answers, it prints the
# last attempt's stderr: CI deletes the cluster after the run, so the log is
# the only evidence of why.
fetch() {
  local out
  for _ in 1 2 3 4 5 6; do
    out=$(kubectl -n "$NS" exec "client-$1" -- wget -qO- -T 5 "$2" 2>"$FETCH_ERR") && { echo "$out"; return 0; }
    sleep 5
  done
  indent <"$FETCH_ERR"
  return 1
}

expect() {  # client-arch server-arch what url
  local got want
  want=$(machine_of "$2")
  got=$(fetch "$1" "$4") || { fail "$1 -> $2 $3 ($4): no answer"; return 0; }
  [[ $got == "$want" ]] || { fail "$1 -> $2 $3 ($4): answered '$got', want $want"; return 0; }
  log "ok $1 -> $2 $3"
}

# The pod's first search domain is <namespace>.svc.<cluster domain>.
# shellcheck disable=SC2016  # the program is awk's, run in the pod
search=$(kubectl -n "$NS" exec client-amd64 -- awk '/^search/ {print $2; exit}' /etc/resolv.conf)
[[ $search == "$NS.svc."* ]] || die "unexpected first search domain '$search' in the client's resolv.conf"
domain=${search#"$NS.svc."}

for c in 0 1; do
  s=$((1 - c))
  ca=${ARCHES[$c]} sa=${ARCHES[$s]}
  pod_ip=$(kubectl -n "$NS" get pod "server-$sa" -o jsonpath='{.status.podIP}')
  node_port=$(kubectl -n "$NS" get service "server-$sa-np" -o jsonpath='{.spec.ports[0].nodePort}')
  expect "$ca" "$sa" "pod IP" "http://$pod_ip:8080/"
  expect "$ca" "$sa" "ClusterIP by name" "http://server-$sa.$NS.svc.$domain/"
  expect "$ca" "$sa" "NodePort on the $ca node" "http://${NODE_IP[$c]}:$node_port/"
  expect "$ca" "$sa" "NodePort on the $sa node" "http://${NODE_IP[$s]}:$node_port/"
done

# resolves CLIENT_ARCH [SERVER]: the client resolves kubernetes.default to its
# ClusterIP, through SERVER or through the pod's own resolver. Only an answer
# line counts: nslookup prints the server's address on every reply, NXDOMAIN
# too, and the DNS Service's 10.96.0.10 contains the API's 10.96.0.1. If no
# reply has the answer, it prints the last reply, as fetch prints its error.
api_ip=$(kubectl -n default get service kubernetes -o jsonpath='{.spec.clusterIP}')
name=kubernetes.default.svc.$domain
resolves() {
  local out
  for _ in 1 2 3; do
    out=$(kubectl -n "$NS" exec "client-$1" -- nslookup "$name" ${2:+"$2"} 2>&1 || true)
    awk -v ip="$api_ip" '$1 == "Address:" && $2 == ip {f = 1} END {exit !f}' <<<"$out" && return 0
    sleep 5
  done
  indent <<<"$out"
  return 1
}

for ca in "${ARCHES[@]}"; do
  if resolves "$ca"; then log "ok $ca -> cluster DNS Service"; else fail "$ca: $name does not resolve through the cluster DNS Service"; fi
  while read -r ip node da note; do
    [[ -n $ip ]] || continue
    where="$da ($node${note:+, $note})"
    if resolves "$ca" "$ip"; then log "ok $ca -> CoreDNS on $where"; else fail "$ca: $name does not resolve through CoreDNS $ip on $where"; fi
  done <<<"$dns"
done

if (( fails > 0 )); then
  kubectl -n "$NS" get pods -o wide >&2 || true
  die "$fails check(s) failed; namespace $NS is left for inspection"
fi
kubectl delete namespace "$NS" --wait=false >/dev/null
log "ok: pod, ClusterIP, NodePort and DNS between amd64 (${NODE[0]}) and arm64 (${NODE[1]})"
