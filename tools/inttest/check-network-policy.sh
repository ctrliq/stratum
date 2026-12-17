#!/usr/bin/env bash
# ske-inttest: network=bridge
#
# spec.networkPolicy end to end on a single node: the default deny between
# the listed namespaces, and the minimal policies the cluster's own services
# carry, on the bundled Cilium.
#
# Two namespaces, tenant-a and tenant-b, are listed in
# spec.networkPolicy.defaultDeny.namespaces; `default` is not. Busybox pods
# stand in for workloads: a server answering "stratum" on 8080 and a client in
# each. Under the default deny, traffic within a listed namespace flows,
# traffic into and out of it is refused, and its pods still resolve names,
# reach the API server and answer the kubelet's probes. A site's own pair of
# policies, ingress on one side and egress on the other, opens one flow
# between the two namespaces and nothing else. The unlisted namespace is left
# alone. Of a control-plane node, a covered pod reaches the API server's port
# and no other.
#
# The base services run in namespaces nobody lists, and their policies only
# add, so nothing above puts one of their pods under a deny: their allows
# could be wrong and every flow would still pass. So the check puts each of
# them under a default deny of its own, both ways, restarts its pods so that
# every connection is made under it, and only then asks for what the service
# needs: cluster DNS and a name only the node's resolver knows, local-path
# provisioning, and the dashboard on its port.
#
# Removing the key and restarting `stratum up` prunes the default deny and
# the same-namespace allows, restores traffic between the namespaces, and
# leaves the base services' policies in place.
#
# One node means every flow here is node-local, and the API server is the
# pod's own host. check-ha-network-policy.sh covers the flows between nodes.
. "$(dirname "$0")/harness.sh"

# A name only the node's resolver knows, served on the node's own address:
# CoreDNS forwards to it as its upstream, which is the egress its policy
# allows beyond the API server.
SITE_NAME=api.site.stratum.test
SITE_ADDR=10.211.0.7
NODE_ADDR=$(ip -4 addr show dev eth0 | awk '/inet /{print $2}' | cut -d/ -f1 | head -1)
[[ -n $NODE_ADDR ]] || { echo "no IPv4 address on eth0" >&2; exit 1; }
cat >/tmp/site-dns.py <<'PY'
import socket, struct, sys

addr, name, answer = sys.argv[1], sys.argv[2].lower().rstrip("."), socket.inet_aton(sys.argv[3])
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind((addr, 53))
while True:
    q, peer = s.recvfrom(4096)
    if len(q) < 12:
        continue
    i, labels = 12, []
    while i < len(q) and q[i]:
        labels.append(q[i + 1:i + 1 + q[i]].decode("ascii", "replace"))
        i += 1 + q[i]
    question = q[12:i + 5]
    qtype = struct.unpack("!H", q[i + 1:i + 3])[0] if i + 3 <= len(q) else 0
    known = ".".join(labels).lower() == name
    hit = known and qtype == 1
    flags = 0x8180 if known else 0x8183  # response, RD+RA; NXDOMAIN on a miss
    head = q[:2] + struct.pack("!HHHHH", flags, 1, 1 if hit else 0, 0, 0)
    body = struct.pack("!HHHLH", 0xC00C, 1, 1, 30, 4) + answer if hit else b""
    s.sendto(head + question + body, peer)
PY
python3 /tmp/site-dns.py "$NODE_ADDR" "$SITE_NAME" "$SITE_ADDR" >/tmp/site-dns.log 2>&1 &
DNS_PID=$!
trap 'kill "$DNS_PID" 2>/dev/null || true' EXIT
printf 'nameserver %s\n' "$NODE_ADDR" >/etc/resolv.conf
wait_for "the node resolves $SITE_NAME" 30 sh -c "nslookup $SITE_NAME $NODE_ADDR | grep -q $SITE_ADDR"

CFG=$ROOT/network-policy-config.yaml
mkdir -p "$ROOT"
# Both files state the dashboard's default NodePort, so the second differs
# from the first only in having no spec.networkPolicy.
write_config() {  # extra lines under spec
  printf 'spec:\n  dashboard:\n    nodePort: 30443\n%s' "${1:-}" >"$CFG"
}

CNP=ciliumnetworkpolicies.cilium.io
CCNP=ciliumclusterwidenetworkpolicies.cilium.io
DENY=stratum-default-deny
ALLOW=stratum-allow-same-namespace  # -<namespace>, one for each listed
ENFORCE=inttest-default-deny
BASE="kube-system/stratum-coredns local-path-storage/stratum-local-path-provisioner stratum-dashboard/stratum-dashboard"

cnp_exists() { $K -n "${1%%/*}" get "$CNP" "${1#*/}"; }  # namespace/name
ccnp_exists() { $K get "$CCNP" "$1"; }  # name
# Absence is the API server's own NotFound for that one object. An API server
# still coming back after the restart fails the `get` another way, and that
# must not count as "pruned". Nor is a list read for the name: `-o name`
# prints the singular kind, so a match on the plural would never find it.
gone() {  # `kubectl get` arguments that name one object
  local out
  if out=$($K get "$@" 2>&1); then return 1; fi
  grep -qF 'Error from server (NotFound)' <<<"$out"
}
ccnp_gone() { gone "$CCNP" "$1"; }  # name
cnp_gone() { gone -n "${1%%/*}" "$CNP" "${1#*/}"; }  # namespace/name
settings() {
  $K -n kube-system get configmap stratum-network-policy -o jsonpath='{.data.defaultDenyNamespaces}' 2>/dev/null
}
# The read must succeed before its output counts: a failed one prints
# nothing, which would pass for an emptied list.
settings_are() {
  local got
  got=$(settings) || return 1
  [[ $got == "$1" ]]
}
ready() {  # namespace/pod
  [[ $($K -n "${1%%/*}" get pod "${1#*/}" \
    -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) == True ]]
}

write_config "  networkPolicy:
    defaultDeny:
      namespaces: [tenant-a, tenant-b]
"
start_cluster --config "$CFG"
trap 'kill "$DNS_PID" 2>/dev/null || true; finish' EXIT

wait_for "node registration" 90 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
pass "node Ready"
wait_for "CoreDNS available" 180 sh -c \
  "$K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}' | grep -qE '^[1-9]'"

# The setting reaches the cluster as the staged ConfigMap the leader reads.
if wait_for "the settings ConfigMap lists both namespaces" 300 settings_are $'tenant-a\ntenant-b'; then
  pass "kube-system/stratum-network-policy carries the default-deny namespaces"
else
  fail "kube-system/stratum-network-policy defaultDenyNamespaces is '$(settings)', not tenant-a and tenant-b"
fi

# The policy CRDs exist only once cilium-operator has registered them, and the
# leader renders the stack on a pass of its own after that, so these waits are
# long. The default deny names the namespaces before they exist.
wait_for "the default deny $DENY" 600 ccnp_exists "$DENY"
pass "the leader applies the CiliumClusterwideNetworkPolicy $DENY"
for pol in $BASE; do
  if wait_for "base policy $pol" 300 cnp_exists "$pol"; then
    pass "the leader applies $pol"
  else
    fail "no CiliumNetworkPolicy $pol"
  fi
done

# The same-namespace allows are cluster-wide like the deny, and are applied
# ahead of it: each listed namespace has its allow before it exists, so its
# first pods are never under the deny without it.
for ns in tenant-a tenant-b; do
  if $K get namespace "$ns" >/dev/null 2>&1; then
    fail "namespace $ns exists before the check created it"
  fi
  if ccnp_exists "$ALLOW-$ns" >/dev/null 2>&1; then
    pass "a listed namespace has $ALLOW-$ns before it exists"
  else
    fail "no CiliumClusterwideNetworkPolicy $ALLOW-$ns beside $DENY"
  fi
done
if ccnp_gone "$ALLOW-default"; then
  pass "the unlisted namespace gets no $ALLOW policy"
else
  fail "there is a $ALLOW-default policy, and default is not listed"
fi
# The API server reaches a webhook or an aggregated API in a listed namespace
# from whichever control plane it runs on, and from another node it arrives
# as that node. On this one node it is the pod's own host, so here only the
# rule is read; check-ha-network-policy.sh proves the flow from another node.
assert_contains "the default deny admits the other nodes on ingress, for the API server" "remote-node" \
  "$($K get "$CCNP" "$DENY" -o jsonpath='{.spec.ingress[*].fromEntities}')"
$K create namespace tenant-a >/dev/null
$K create namespace tenant-b >/dev/null
for ns in tenant-a tenant-b; do
  wait_for "$ns default ServiceAccount" 60 sh -c "$K -n $ns get sa default"
done

# The payload's busybox is the only image we may use: no registry exists here.
BB=$(/tools/mirror-images.sh --list | grep '/busybox:' | cut -d@ -f1)
serve() {
  local port
  for port; do
    printf 'while true; do printf "HTTP/1.1 200 OK\\r\\nContent-Length: 7\\r\\n\\r\\nstratum" | nc -l -p %s; done & ' "$port"
  done
  printf 'wait'
}

# The servers carry a readiness probe: the kubelet probes from the host, so a
# covered server that is Ready proves the default deny admits the host. The nc
# loop is without a listener for a moment after each connection, hence three
# failures before the pod reads NotReady.
for ns in tenant-a tenant-b default; do
  $K -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: server
  labels: {app: server}
spec:
  containers:
  - name: c
    image: $BB
    command: [sh, -c, '$(serve 8080)']
    readinessProbe:
      tcpSocket: {port: 8080}
      periodSeconds: 2
      failureThreshold: 3
EOF
done
$K -n tenant-a run client --image="$BB" --restart=Never --labels=app=client --command -- sleep 86400 >/dev/null
$K -n tenant-b run client --image="$BB" --restart=Never --labels=app=client --command -- sleep 86400 >/dev/null
$K -n default run outsider --image="$BB" --restart=Never --labels=app=outsider --command -- sleep 86400 >/dev/null

PODS="tenant-a/server tenant-b/server default/server tenant-a/client tenant-b/client default/outsider"
for pod in $PODS; do
  wait_for "$pod Ready" 180 ready "$pod"
done
pass "the servers and clients are Ready, the covered servers on a probe from the host"

server_a=$($K -n tenant-a get pod server -o jsonpath='{.status.podIP}')
server_b=$($K -n tenant-b get pod server -o jsonpath='{.status.podIP}')
server_default=$($K -n default get pod server -o jsonpath='{.status.podIP}')

reaches() {  # namespace/pod, url
  $K -n "${1%%/*}" exec "${1#*/}" -- wget -q -T 3 -O- "$2" 2>/dev/null | grep -qx stratum
}
# Three failures in a row: one missed connection (the server's nc between two
# listens) is not a refusal.
refused() {  # namespace/pod, url
  local _
  for _ in 1 2 3; do
    if reaches "$1" "$2"; then return 1; fi
  done
}
resolves() {  # namespace/pod
  $K -n "${1%%/*}" exec "${1#*/}" -- nslookup kubernetes.default.svc.cluster.local
}
# Any answer from the API server will do, a refusal to an anonymous client
# included: what is being proved is the connection. A busybox whose wget
# cannot speak TLS falls back to a bare TCP connect.
api_reachable() {  # namespace/pod
  local ns=${1%%/*} pod=${1#*/} out
  # Captured, not piped: wget exits 1 on a 401 or 403, which is an answer.
  out=$($K -n "$ns" exec "$pod" -- wget -q -T 3 -O- --no-check-certificate \
    https://kubernetes.default.svc/healthz 2>&1 || true)
  if grep -Eq '^ok$|HTTP/1\.[01] 40[13]' <<<"$out"; then return 0; fi
  $K -n "$ns" exec "$pod" -- nc -z -w 3 kubernetes.default.svc 443
}
# Any TLS answer from host:port, a refusal to an anonymous client included, or
# failing TLS in this busybox, a TCP connect.
tls_answers() {  # namespace/pod, host, port
  local ns=${1%%/*} pod=${1#*/} out
  out=$($K -n "$ns" exec "$pod" -- wget -q -T 3 -O- --no-check-certificate "https://$2:$3/healthz" 2>&1 || true)
  if grep -Eq '^ok$|HTTP/1\.[01] [0-9]{3}' <<<"$out"; then return 0; fi
  $K -n "$ns" exec "$pod" -- nc -z -w 3 "$2" "$3"
}
tls_blocked() {  # namespace/pod, host, port: three failures in a row
  local _
  for _ in 1 2 3; do
    if tls_answers "$@"; then return 1; fi
  done
}
resolves_site() {  # namespace/pod
  $K -n "${1%%/*}" exec "${1#*/}" -- nslookup "$SITE_NAME" 2>/dev/null | grep -q "$SITE_ADDR"
}
expect_reaches() {  # description, namespace/pod, url
  if wait_for "$1" 60 reaches "$2" "$3"; then pass "$1"; else fail "not so: $1"; fi
}
expect_refused() {  # description, namespace/pod, url
  if wait_for "$1" 60 refused "$2" "$3"; then pass "$1"; else fail "not so: $1"; fi
}

# Within a listed namespace: allowed. These also show each server answers, so
# a refusal below is the policy's and not a dead server's.
expect_reaches "tenant-a's client reaches tenant-a's server" tenant-a/client "http://$server_a:8080/"
expect_reaches "tenant-b's client reaches tenant-b's server" tenant-b/client "http://$server_b:8080/"

# Between namespaces: refused. tenant-b's client is stopped by its own egress
# and by tenant-a's ingress. The outsider's egress is open, its namespace not
# being listed, so its refusal is tenant-a's ingress alone; tenant-a's client
# reaching for the unlisted namespace is its own egress alone.
expect_refused "tenant-b's client is refused by tenant-a's server" tenant-b/client "http://$server_a:8080/"
expect_refused "a pod in an unlisted namespace is refused by tenant-a's server" default/outsider "http://$server_a:8080/"
expect_refused "tenant-a's client cannot reach a server in an unlisted namespace" tenant-a/client "http://$server_default:8080/"

# The unlisted namespace is unaffected.
expect_reaches "pods in the unlisted namespace reach each other" default/outsider "http://$server_default:8080/"

# What the default deny still admits for a covered pod: cluster DNS, the API
# server and the kubelet's probes.
for pod in tenant-a/client tenant-b/client; do
  if wait_for "$pod resolves a cluster name" 60 resolves "$pod"; then
    pass "under the default deny, $pod resolves a cluster name"
  else
    fail "under the default deny, $pod cannot resolve kubernetes.default.svc.cluster.local"
  fi
  if wait_for "$pod reaches the API server" 60 api_reachable "$pod"; then
    pass "under the default deny, $pod reaches the API server"
  else
    fail "under the default deny, $pod cannot reach the API server"
  fi
done
# The servers have been covered for well over the probe's three periods by
# now, so Ready here is the probe still getting in.
for pod in tenant-a/server tenant-b/server; do
  if ready "$pod"; then
    pass "under the default deny, the kubelet still probes $pod"
  else
    fail "under the default deny, $pod is no longer Ready: the kubelet's probe is refused"
  fi
done
# The API server calls into a covered pod, as it does a webhook: its pod
# proxy dials the pod's address.
api_proxies() {  # namespace, pod
  $K get --raw "/api/v1/namespaces/$1/pods/$2:8080/proxy/" 2>/dev/null | grep -qx stratum
}
if wait_for "the API server reaches tenant-a's server" 60 api_proxies tenant-a server; then
  pass "under the default deny, the API server reaches a covered pod"
else
  fail "under the default deny, the API server cannot reach tenant-a's server"
fi

# The API server's addresses are the control planes' node addresses, and the
# allow is for the API port alone: a covered pod reaches no other listener
# there. The kubelet answers the unlisted namespace's pod on the same address,
# so the refusal is the policy's and not a closed port.
node_ip=$($K get node "$node" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
if wait_for "tenant-a's client reaches the API server on the node's address" 60 tls_answers tenant-a/client "$node_ip" 6443; then
  pass "a covered pod reaches the API server on the control plane's own address, port 6443"
else
  fail "a covered pod cannot reach https://$node_ip:6443"
fi
if wait_for "the kubelet answers the unlisted namespace's pod" 60 tls_answers default/outsider "$node_ip" 10250; then
  pass "the kubelet's port answers a pod in the unlisted namespace"
else
  fail "the kubelet does not answer default/outsider on $node_ip:10250, so its refusal below proves nothing"
fi
for pod in tenant-a/client tenant-b/client; do
  if wait_for "$pod is refused by the kubelet's port" 60 tls_blocked "$pod" "$node_ip" 10250; then
    pass "under the default deny, $pod reaches no control-plane port but the API server's (the kubelet's is refused)"
  else
    fail "under the default deny, $pod reaches the kubelet on $node_ip:10250"
  fi
done

# A site opens one flow with a pair of policies: ingress where the traffic
# arrives and egress where it leaves. Neither alone is enough, since each
# namespace denies its own side.
$K apply -f - >/dev/null <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: allow-from-tenant-b, namespace: tenant-a}
spec:
  endpointSelector: {matchLabels: {app: server}}
  ingress:
  - fromEndpoints:
    - matchLabels: {"k8s:io.kubernetes.pod.namespace": tenant-b}
    toPorts:
    - ports: [{port: "8080", protocol: TCP}]
EOF
expect_refused "with only tenant-a's ingress allow, tenant-b's client is still refused" tenant-b/client "http://$server_a:8080/"
$K apply -f - >/dev/null <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: allow-to-tenant-a, namespace: tenant-b}
spec:
  endpointSelector: {matchLabels: {app: client}}
  egress:
  - toEndpoints:
    - matchLabels: {"k8s:io.kubernetes.pod.namespace": tenant-a, app: server}
    toPorts:
    - ports: [{port: "8080", protocol: TCP}]
EOF
expect_reaches "with the ingress and egress pair, tenant-b's client reaches tenant-a's server" tenant-b/client "http://$server_a:8080/"
# The pair opens that flow only.
expect_refused "the pair leaves the unlisted namespace's pod refused by tenant-a's server" default/outsider "http://$server_a:8080/"
expect_refused "the pair opens nothing the other way: tenant-a's client is refused by tenant-b's server" tenant-a/client "http://$server_b:8080/"

# The base services. Nothing so far denies them anything: their namespaces
# are not listed, and their own policies only add. Put each under a default
# deny of its own, both ways, so that what its policy allows is all it has.
coredns_ip() { $K -n kube-system get pod -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}'; }
metrics_answer() {  # CoreDNS's metrics port, which its policy does not open
  local ip
  ip=$(coredns_ip) && [[ -n $ip ]] || return 1
  $K -n default exec outsider -- wget -q -T 3 -O- "http://$ip:9153/metrics" 2>/dev/null | grep -q '^coredns_'
}
metrics_refused() {
  local _
  for _ in 1 2 3; do
    if metrics_answer; then return 1; fi
  done
}
if wait_for "CoreDNS's metrics port answers before the deny" 60 metrics_answer; then
  pass "before its default deny, CoreDNS answers a pod on a port its policy does not open"
else
  fail "CoreDNS's metrics port does not answer default/outsider, so its refusal below proves nothing"
fi
enforce() {  # namespace, pod label key, value
  $K apply -f - >/dev/null <<EOF
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: $ENFORCE, namespace: $1}
spec:
  endpointSelector: {matchLabels: {"$2": "$3"}}
  ingress:
  - {}
  egress:
  - {}
EOF
}
enforce kube-system k8s-app kube-dns
enforce local-path-storage app local-path-provisioner
enforce stratum-dashboard app.kubernetes.io/name stratum-dashboard
# New pods, so that no connection made before the deny is still in use: each
# starts, reaches the API server and passes its probes under the deny.
$K -n kube-system delete pod -l k8s-app=kube-dns --wait=true --timeout=120s >/dev/null
$K -n local-path-storage delete pod -l app=local-path-provisioner --wait=true --timeout=120s >/dev/null
$K -n stratum-dashboard delete pod -l app.kubernetes.io/name=stratum-dashboard --wait=true --timeout=120s >/dev/null
for d in kube-system/coredns local-path-storage/local-path-provisioner stratum-dashboard/stratum-dashboard; do
  if $K -n "${d%%/*}" rollout status "deploy/${d#*/}" --timeout=300s >/dev/null 2>&1; then
    pass "under a default deny of its own, $d starts and is Ready on the kubelet's probes"
  else
    fail "under a default deny of its own, $d did not become Ready"
  fi
done
if wait_for "CoreDNS's metrics port is refused" 60 metrics_refused; then
  pass "the default deny on CoreDNS is enforced: a port its policy does not open is refused"
else
  fail "CoreDNS still answers on its metrics port: its pods are not under the deny, and the checks below prove nothing"
fi

# CoreDNS: queries in from pods, listed or not; the API server out, shown by
# a Service created after its pods restarted; and its upstream out, shown by
# the name only the node's resolver knows.
$K -n default create service clusterip after-the-deny --tcp=80:80 >/dev/null
resolves_new_service() {
  $K -n default exec outsider -- nslookup after-the-deny.default.svc.cluster.local
}
if wait_for "DNS from the unlisted namespace" 60 resolves default/outsider; then
  pass "cluster DNS answers a pod in the unlisted namespace"
else
  fail "a pod in the unlisted namespace cannot resolve kubernetes.default.svc.cluster.local"
fi
if wait_for "DNS from a listed namespace" 60 resolves tenant-a/client; then
  pass "cluster DNS answers a pod in a listed namespace"
else
  fail "a pod in a listed namespace cannot resolve kubernetes.default.svc.cluster.local"
fi
if wait_for "CoreDNS learns a new Service from the API server" 120 resolves_new_service; then
  pass "CoreDNS reaches the API server: it resolves a Service created after its pods restarted"
else
  fail "CoreDNS does not resolve a Service created after its pods restarted: it cannot watch the API server"
fi
for pod in default/outsider tenant-a/client; do
  if wait_for "$pod resolves $SITE_NAME" 60 resolves_site "$pod"; then
    pass "CoreDNS reaches its upstream resolver: $pod resolves $SITE_NAME"
  else
    fail "$pod cannot resolve $SITE_NAME, a name only CoreDNS's upstream knows"
  fi
done

# Storage, from a listed namespace: the provisioner watches the API server
# for the claim, and its helper pod and this one use no network.
$K -n tenant-a apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: probe-pvc}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 16Mi}}
---
apiVersion: v1
kind: Pod
metadata: {name: probe-vol}
spec:
  restartPolicy: Never
  containers:
  - name: c
    image: $BB
    command: ["/bin/sh","-c","echo stratum-was-here > /data/probe && cat /data/probe"]
    volumeMounts: [{name: v, mountPath: /data}]
  volumes:
  - name: v
    persistentVolumeClaim: {claimName: probe-pvc}
EOF
if wait_for "volume pod completed" 180 sh -c \
  "$K -n tenant-a get pod probe-vol -o jsonpath='{.status.phase}' | grep -qx Succeeded"; then
  assert_contains "a local-path volume is provisioned and written in a listed namespace" "stratum-was-here" \
    "$($K -n tenant-a logs probe-vol)"
else
  fail "the pod on a local-path claim did not complete: $($K -n tenant-a get pod probe-vol -o jsonpath='{.status.phase}' 2>&1)"
fi
assert_eq "the claim is Bound" "Bound" "$($K -n tenant-a get pvc probe-pvc -o jsonpath='{.status.phase}')"

# The dashboard: its NodePort, asked from the node on its own address, and
# its port asked by a pod, which only the policy's own rule for it admits.
dashboard_answers() {
  python3 - "$node_ip" <<'PY' >/dev/null 2>&1
import ssl, sys, urllib.request
ctx = ssl.create_default_context()
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE
with urllib.request.urlopen(f"https://{sys.argv[1]}:30443/", context=ctx, timeout=5) as r:
    sys.exit(0 if r.status == 200 else 1)
PY
}
if $K -n stratum-dashboard rollout status deploy/stratum-dashboard --timeout=300s >/dev/null 2>&1; then
  pass "the dashboard is rolled out under its policy"
else
  fail "the dashboard did not roll out"
fi
if wait_for "the dashboard NodePort" 60 dashboard_answers; then
  pass "the dashboard answers on its NodePort from the node ($node_ip:30443)"
else
  fail "the dashboard does not answer on https://$node_ip:30443/"
fi
dashboard_ip=$($K -n stratum-dashboard get pod -l app.kubernetes.io/name=stratum-dashboard -o jsonpath='{.items[0].status.podIP}')
if wait_for "the dashboard answers a pod on its port" 60 tls_answers default/outsider "$dashboard_ip" 8443; then
  pass "under a default deny of its own, the dashboard answers a pod on port 8443"
else
  fail "the dashboard does not answer default/outsider on $dashboard_ip:8443"
fi

# The base services go back to how every cluster runs them.
for ns in kube-system local-path-storage stratum-dashboard; do
  $K -n "$ns" delete "$CNP" "$ENFORCE" >/dev/null
  if ! cnp_gone "$ns/$ENFORCE"; then fail "$ns/$ENFORCE was not removed, and still denies"; fi
done
if wait_for "CoreDNS's metrics port answers again" 60 metrics_answer; then
  pass "with its default deny removed, CoreDNS answers on every port again"
else
  fail "CoreDNS's metrics port is still refused with $ENFORCE removed"
fi

# The site's pair goes first. Each is an ordinary CiliumNetworkPolicy, which
# denies whatever else it does not allow for the pods it selects, so left in
# place it would keep tenant-a's server closed to the outsider with the
# default deny gone. Without the pair the flow it opened is refused again,
# so what restores it below is the prune.
$K -n tenant-a delete "$CNP" allow-from-tenant-b >/dev/null
$K -n tenant-b delete "$CNP" allow-to-tenant-a >/dev/null
expect_refused "with the pair removed, tenant-b's client is refused by tenant-a's server again" tenant-b/client "http://$server_a:8080/"

# Turn it off: the key removed and `stratum up` restarted. The pods keep
# running across the restart, with the addresses they had.
write_config
stop_cluster
start_cluster --config "$CFG"
if wait_for "the settings ConfigMap lists no namespaces" 300 settings_are ""; then
  pass "the settings ConfigMap is emptied with the key removed"
else
  fail "kube-system/stratum-network-policy still lists '$(settings)' with the key removed"
fi
if wait_for "the default deny is pruned" 300 ccnp_gone "$DENY"; then
  pass "removing the key prunes the default deny"
else
  fail "$DENY is still there with spec.networkPolicy removed"
fi
for ns in tenant-a tenant-b; do
  if wait_for "$ALLOW-$ns is pruned" 120 ccnp_gone "$ALLOW-$ns"; then
    pass "removing the key prunes $ALLOW-$ns"
  else
    fail "$ALLOW-$ns is still there with spec.networkPolicy removed"
  fi
done
for pol in $BASE; do
  if cnp_exists "$pol" >/dev/null 2>&1; then
    pass "the base policy $pol remains"
  else
    fail "the base policy $pol was pruned with the default deny"
  fi
done
# Every flow that was refused under the default deny, with no site policy
# left to account for it.
expect_reaches "with the default deny off, the unlisted namespace's pod reaches tenant-a's server" default/outsider "http://$server_a:8080/"
expect_reaches "with the default deny off, tenant-a's client reaches tenant-b's server" tenant-a/client "http://$server_b:8080/"
expect_reaches "with the default deny off, tenant-b's client reaches tenant-a's server" tenant-b/client "http://$server_a:8080/"
expect_reaches "with the default deny off, tenant-a's client reaches the unlisted namespace's server" tenant-a/client "http://$server_default:8080/"

done_testing
