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
# alone, and the base services keep working: cluster DNS, local-path
# provisioning and the dashboard's NodePort.
#
# Removing the key and restarting `stratum up` prunes the default deny and
# the same-namespace allows, restores traffic between the namespaces, and
# leaves the base services' policies in place.
#
# One node means every flow here is node-local. Flows between nodes take the
# same policy path through the overlay; this check does not prove it.
. "$(dirname "$0")/harness.sh"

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
ALLOW=stratum-allow-same-namespace
BASE="kube-system/stratum-coredns local-path-storage/stratum-local-path-provisioner stratum-dashboard/stratum-dashboard"

cnp_exists() { $K -n "${1%%/*}" get "$CNP" "${1#*/}"; }  # namespace/name
ccnp_exists() { $K get "$CCNP" "$1"; }  # name
# Absence is read from a list that succeeded: an API server still coming back
# after the restart fails the `get`, and that must not count as "pruned".
ccnp_gone() {  # name
  local out
  out=$($K get "$CCNP" -o name 2>/dev/null) || return 1
  ! grep -qx "$CCNP/$1" <<<"$out"
}
cnp_gone() {  # namespace/name
  local out
  out=$($K -n "${1%%/*}" get "$CNP" -o name 2>/dev/null) || return 1
  ! grep -qx "$CNP/${1#*/}" <<<"$out"
}
settings() {
  $K -n kube-system get configmap stratum-network-policy -o jsonpath='{.data.defaultDenyNamespaces}' 2>/dev/null
}
settings_are() { [[ $(settings) == "$1" ]]; }
ready() {  # namespace/pod
  [[ $($K -n "${1%%/*}" get pod "${1#*/}" \
    -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) == True ]]
}

write_config "  networkPolicy:
    defaultDeny:
      namespaces: [tenant-a, tenant-b]
"
start_cluster --config "$CFG"
trap finish EXIT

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

# A same-namespace allow is rendered only for a namespace that exists, so
# before these are created there is none to find.
$K create namespace tenant-a >/dev/null
$K create namespace tenant-b >/dev/null
for ns in tenant-a tenant-b; do
  if wait_for "$ns/$ALLOW" 180 cnp_exists "$ns/$ALLOW"; then
    pass "a listed namespace gets $ALLOW once it exists ($ns)"
  else
    fail "no CiliumNetworkPolicy $ns/$ALLOW after the namespace was created"
  fi
  wait_for "$ns default ServiceAccount" 60 sh -c "$K -n $ns get sa default"
done
if cnp_gone "default/$ALLOW"; then
  pass "the unlisted namespace gets no $ALLOW"
else
  fail "default has a $ALLOW policy, and is not listed"
fi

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

# The base services, each under its own policy, with the default deny on.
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

# The dashboard's NodePort, asked from the node on its own address.
node_ip=$($K get node "$node" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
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
  if wait_for "$ns/$ALLOW is pruned" 120 cnp_gone "$ns/$ALLOW"; then
    pass "removing the key prunes $ns/$ALLOW"
  else
    fail "$ns/$ALLOW is still there with spec.networkPolicy removed"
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
