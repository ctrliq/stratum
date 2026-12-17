#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# The default deny between namespaces, across nodes. check-network-policy.sh
# proves the policies on one node, where every flow is node-local and the API
# server is the pod's own host. Here a covered pod and its peer are on
# different control planes, so their traffic crosses the overlay, and the API
# server that calls into a covered pod runs on another node.
#
# tenant-a is listed in spec.networkPolicy.defaultDeny.namespaces on every
# control plane; `default` is not. A server runs in tenant-a on cp2, with a
# client beside it on cp3 and an outsider in `default` on cp1.
#
#   - The client reaches the server: the same-namespace allow holds between
#     nodes.
#   - The outsider does not: the deny holds between nodes.
#   - Each control plane's own API server reaches the server through the pod
#     proxy, as it would an admission webhook or an aggregated API there. From
#     cp1 and cp3 that is a call from another node, which the pod's own host
#     does not cover, and which arrives from that node's Cilium router
#     address and not from the address its API server listens on.
#   - The client, on a node other than the one it dials, reaches each control
#     plane's API server on its port and is refused by its kubelet.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

# shellcheck disable=SC2034  # read by harness-ha.sh's node_up
HA_SPEC="  networkPolicy:
    defaultDeny:
      namespaces: [tenant-a]"
ha_bring_up

CCNP=ciliumclusterwidenetworkpolicies.cilium.io
k() { on cp1 "$K $*"; }

# The policy CRDs exist only once cilium-operator has registered them, and the
# leader renders the stack on a pass of its own after that.
wait_for "the default deny" 600 k get "$CCNP" stratum-default-deny || { fail "no stratum-default-deny"; done_testing; exit 1; }
wait_for "tenant-a's same-namespace allow" 120 k get "$CCNP" stratum-allow-same-namespace-tenant-a \
  || { fail "no stratum-allow-same-namespace-tenant-a"; done_testing; exit 1; }
pass "the leader applies the default deny and tenant-a's allow"

node_of() { k get nodes -o wide --no-headers | awk -v ip="$(ip_of "$1")" '$6 == ip {print $1}'; }
NODE1=$(node_of cp1) NODE2=$(node_of cp2) NODE3=$(node_of cp3)
[[ -n $NODE1 && -n $NODE2 && -n $NODE3 ]] || { fail "could not name the three nodes: '$NODE1' '$NODE2' '$NODE3'"; done_testing; exit 1; }

# The payload's busybox is the only image the nodes have.
BB=$("$(dirname "$0")/../mirror-images.sh" --list | grep '/busybox:' | cut -d@ -f1)
k create namespace tenant-a >/dev/null
wait_for "tenant-a's default ServiceAccount" 60 k -n tenant-a get sa default
# nodeName places each pod without the scheduler. The server answers
# "stratum" on 8080, one connection at a time.
on cp1 "$K apply -f -" >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: server, namespace: tenant-a, labels: {app: server}}
spec:
  nodeName: $NODE2
  tolerations: [{operator: Exists}]
  containers:
  - name: c
    image: $BB
    command: [sh, -c, 'while true; do printf "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nstratum" | nc -l -p 8080; done']
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: tenant-a, labels: {app: client}}
spec:
  nodeName: $NODE3
  tolerations: [{operator: Exists}]
  containers:
  - name: c
    image: $BB
    command: [sleep, "86400"]
---
apiVersion: v1
kind: Pod
metadata: {name: outsider, namespace: default, labels: {app: outsider}}
spec:
  nodeName: $NODE1
  tolerations: [{operator: Exists}]
  containers:
  - name: c
    image: $BB
    command: [sleep, "86400"]
YAML
running() { [[ $(k -n "$1" get pod "$2" -o "jsonpath={.status.phase}" 2>/dev/null) == Running ]]; }
for pod in tenant-a/server tenant-a/client default/outsider; do
  wait_for "$pod Running" 300 running "${pod%%/*}" "${pod#*/}" || { fail "$pod is not Running"; done_testing; exit 1; }
done
server=$(k -n tenant-a get pod server -o "jsonpath={.status.podIP}")
[[ -n $server ]] || { fail "tenant-a/server has no address"; done_testing; exit 1; }

reaches() {  # namespace, pod
  k -n "$1" exec "$2" -- wget -q -T 3 -O- "http://$server:8080/" 2>/dev/null | grep -qx stratum
}
# Three failures in a row: one missed connection (the server's nc between two
# listens) is not a refusal.
refused() {  # namespace, pod
  local _
  for _ in 1 2 3; do
    if reaches "$@"; then return 1; fi
  done
}
if wait_for "the client reaches the server on another node" 120 reaches tenant-a client; then
  pass "within a listed namespace, a pod on $NODE3 reaches a pod on $NODE2"
else
  fail "tenant-a's client on $NODE3 cannot reach tenant-a's server on $NODE2: the same-namespace allow does not hold between nodes"
fi
if wait_for "the outsider is refused by the server on another node" 60 refused default outsider; then
  pass "a pod in an unlisted namespace on $NODE1 is refused by tenant-a's server on $NODE2"
else
  fail "default/outsider on $NODE1 reaches tenant-a's server on $NODE2 under the default deny"
fi

# The API server calls into a covered pod: its pod proxy dials the pod's
# address, as it dials a webhook's. Asked of each control plane's own API
# server in turn; cp2's is the server's own host, the other two are not.
api_proxies() {  # node
  on cp1 "$K --server https://$(ip_of "$1"):6443 get --raw /api/v1/namespaces/tenant-a/pods/server:8080/proxy/" 2>/dev/null | grep -qx stratum
}
for n in $HA_NODES; do
  if wait_for "$n's API server reaches the covered pod" 60 api_proxies "$n"; then
    pass "under the default deny, the API server on $n reaches a covered pod on $NODE2"
  else
    fail "under the default deny, the API server on $n cannot reach tenant-a's server on $NODE2"
  fi
done

# Out of the covered client on cp3: each control plane's API server on its
# port, and no other listener on those addresses. The outsider shows the
# kubelet's port answers a pod, so the refusal is the policy's.
tls_answers() {  # namespace, pod, host, port: any TLS answer, or failing TLS in this busybox, a TCP connect
  local out
  out=$(k -n "$1" exec "$2" -- wget -q -T 3 -O- --no-check-certificate "https://$3:$4/healthz" 2>&1 || true)
  if grep -Eq '^ok$|HTTP/1\.[01] [0-9]{3}' <<<"$out"; then return 0; fi
  k -n "$1" exec "$2" -- nc -z -w 3 "$3" "$4"
}
tls_blocked() {
  local _
  for _ in 1 2 3; do
    if tls_answers "$@"; then return 1; fi
  done
}
for n in $HA_NODES; do
  ip=$(ip_of "$n")
  if wait_for "the client reaches $n's API server" 60 tls_answers tenant-a client "$ip" 6443; then
    pass "a covered pod on $NODE3 reaches the API server on $n ($ip:6443)"
  else
    fail "a covered pod on $NODE3 cannot reach https://$ip:6443"
  fi
  if ! wait_for "$n's kubelet answers the outsider" 60 tls_answers default outsider "$ip" 10250; then
    fail "the kubelet on $n does not answer default/outsider on $ip:10250, so the refusal below proves nothing"
    continue
  fi
  if wait_for "the client is refused by $n's kubelet" 60 tls_blocked tenant-a client "$ip" 10250; then
    pass "a covered pod is refused by the kubelet on $n ($ip:10250), which answers an uncovered one"
  else
    fail "a covered pod reaches the kubelet on $n ($ip:10250)"
  fi
done

done_testing
