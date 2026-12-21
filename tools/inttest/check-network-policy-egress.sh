#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# Pod egress out of the cluster under spec.networkPolicy's default deny, on the
# bundled Cilium: a destination an allow rule names is reached and another is
# not, for a rule by address and for a rule by DNS name. The documented export
# command then writes every policy on the cluster to one file.
#
# The cluster is cp1 alone. cp2 and cp3 never start Stratum: they are plain
# hosts outside the cluster, so to Cilium their addresses are the world, not a
# node. Each serves HTTP on 8080. cp2 also answers DNS for two names, one for
# each host, and cp1's resolver points at it, so CoreDNS forwards them there.
#
# Namespace egress is listed in the default deny, so its pods reach neither
# host until a policy of the site's allows one. allow-by-address names cp2's
# address. allow-by-name names cp3's DNS name, with the DNS rule Cilium needs
# to learn the address the name resolves to. Each rule opens its destination
# for the pod it selects and nothing else. Hubble is off, and the Cilium
# agent's monitor still reports each refused packet as a policy drop.
#
# The name rule then holds with net.ipv4.conf.all.src_valid_mark=1, which
# VPN clients such as wg-quick set: the policy rule the Cilium agent's
# proxy-source-check init container adds keeps the DNS proxy receiving the
# lookups it is sent.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

ADDR_HOST=$(ip_of cp2)
NAME_HOST=$(ip_of cp3)
NAMED=allowed.egress.stratum.test  # resolves to cp3
OTHER=other.egress.stratum.test    # resolves to cp2
CCNP=ciliumclusterwidenetworkpolicies.cilium.io
BB=$("$(dirname "$0")/../mirror-images.sh" --list | grep '/busybox:' | cut -d@ -f1)

for n in cp2 cp3; do
  on "$n" "mkdir -p /tmp/www && printf 'stratum\n' > /tmp/www/index.html"
  docker exec -d "$HA_PREFIX-$n" python3 -m http.server 8080 --bind "$(ip_of "$n")" --directory /tmp/www
done
on cp2 "cat > /tmp/egress-dns.py" <<'PY'
import socket, struct, sys

# An A record for each name=address argument, NXDOMAIN for any other name.
addr, records = sys.argv[1], {}
for arg in sys.argv[2:]:
    name, ip = arg.split("=")
    records[name.lower()] = socket.inet_aton(ip)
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
    answer = records.get(".".join(labels).lower())
    hit = answer is not None and qtype == 1
    flags = 0x8180 if answer is not None else 0x8183  # response, RD+RA; NXDOMAIN on a miss
    head = q[:2] + struct.pack("!HHHHH", flags, 1, 1 if hit else 0, 0, 0)
    body = struct.pack("!HHHLH", 0xC00C, 1, 1, 30, 4) + answer if hit else b""
    s.sendto(head + question + body, peer)
PY
docker exec -d "$HA_PREFIX-cp2" python3 /tmp/egress-dns.py "$ADDR_HOST" "$NAMED=$NAME_HOST" "$OTHER=$ADDR_HOST"
# Before `stratum up`: each start chooses what CoreDNS forwards through from
# the node's resolvers.
on cp1 "printf 'nameserver %s\n' $ADDR_HOST > /etc/resolv.conf"

# From cp1's own network namespace, which no policy covers, every URL the pods
# try below answers. A refusal later is then the policy's, not a dead server's
# or an unknown name's.
host_reaches() {  # url
  on cp1 "python3 - $1" <<'PY' | grep -qx stratum
import sys, urllib.request
try:
    print(urllib.request.urlopen(sys.argv[1], timeout=5).read().decode().strip())
except OSError as e:
    print(f"error: {e}")
PY
}
for url in "http://$ADDR_HOST:8080/" "http://$NAME_HOST:8080/" "http://$NAMED:8080/" "http://$OTHER:8080/"; do
  if wait_for "cp1 fetches $url" 30 host_reaches "$url"; then
    pass "outside the cluster, $url answers cp1"
  else
    fail "cp1 cannot fetch $url: the outside hosts are not serving"
  fi
done

# shellcheck disable=SC2034  # read by harness-ha.sh's node_up
HA_SPEC="  networkPolicy:
    defaultDeny:
      namespaces: [egress]"
node_up cp1
wait_for "cp1 to start" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "cp1 Ready" 600 ready_at_least cp1 1 || { node_log cp1; exit 1; }
pass "cp1 Ready"
wait_for "CoreDNS available" 180 on cp1 \
  "$K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}' | grep -qE '^[1-9]'"
# The policy CRDs exist only once cilium-operator has registered them, and the
# leader renders the policies on a pass of its own after that.
wait_for "the default deny" 600 on cp1 "$K get $CCNP stratum-default-deny" \
  || { fail "no CiliumClusterwideNetworkPolicy stratum-default-deny"; done_testing; exit 1; }
pass "the leader applies the default deny"

on cp1 "$K create namespace egress" >/dev/null
wait_for "egress default ServiceAccount" 60 on cp1 "$K -n egress get sa default"
for pod in by-address by-name; do
  on cp1 "$K -n egress run $pod --image=$BB --restart=Never --labels=app=$pod --command -- sleep 86400" >/dev/null
done
ready() {  # pod
  [[ $(on cp1 "$K -n egress get pod $1 -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}'" 2>/dev/null) == True ]]
}
for pod in by-address by-name; do
  wait_for "$pod Ready" 180 ready "$pod" || {
    on cp1 "$K -n egress describe pod $pod" >&2 || true
    fail "$pod is not Ready"; done_testing; exit 1
  }
done

reaches() {  # pod, url
  on cp1 "$K -n egress exec $1 -- wget -q -T 3 -O- $2" 2>/dev/null | grep -qx stratum
}
# Three failures in a row: one lost connection is not a refusal.
refused() {  # pod, url
  local _
  for _ in 1 2 3; do
    if reaches "$1" "$2"; then return 1; fi
  done
}
expect_reaches() {  # description, pod, url
  if wait_for "$1" 60 reaches "$2" "$3"; then pass "$1"; else fail "not so: $1"; fi
}
expect_refused() {  # description, pod, url
  if wait_for "$1" 60 refused "$2" "$3"; then pass "$1"; else fail "not so: $1"; fi
}
resolves() {  # pod
  on cp1 "$K -n egress exec $1 -- nslookup $NAMED" 2>/dev/null | grep -qF "$NAME_HOST"
}

# The default deny admits DNS, so the name resolves, and denies the world.
if wait_for "by-name resolves $NAMED" 60 resolves by-name; then
  pass "under the default deny, a pod resolves $NAMED to $NAME_HOST through CoreDNS"
else
  fail "a pod in egress cannot resolve $NAMED"
fi
expect_refused "under the default deny alone, by-address cannot reach $ADDR_HOST" by-address "http://$ADDR_HOST:8080/"
expect_refused "under the default deny alone, by-name cannot reach $NAMED" by-name "http://$NAMED:8080/"

# With Hubble off, the agent's monitor is what shows a denied packet, as the
# docs say. One node, so the DaemonSet's one pod is this node's agent.
drops=$(mktemp)
on cp1 "$K -n kube-system exec ds/cilium -c cilium-agent -- timeout 20 cilium-dbg monitor --type drop" >"$drops" 2>&1 &
monitor=$!
sleep 5
refused by-address "http://$ADDR_HOST:8080/" || true
wait "$monitor" || true
if grep -q 'Policy denied' "$drops"; then
  pass "the agent's monitor reports the refused packet as Policy denied"
else
  fail "cilium-dbg monitor showed no Policy denied drop: $(tail -5 "$drops")"
fi
rm -f "$drops"

on cp1 "$K apply -f -" >/dev/null <<EOF
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: allow-by-address, namespace: egress}
spec:
  endpointSelector: {matchLabels: {app: by-address}}
  egress:
  - toCIDR: [$ADDR_HOST/32]
    toPorts:
    - ports: [{port: "8080", protocol: TCP}]
EOF
expect_reaches "the address rule lets by-address reach $ADDR_HOST" by-address "http://$ADDR_HOST:8080/"
expect_refused "the address rule leaves $NAME_HOST refused to by-address" by-address "http://$NAME_HOST:8080/"
expect_refused "the address rule opens nothing for by-name" by-name "http://$ADDR_HOST:8080/"

on cp1 "$K apply -f -" >/dev/null <<EOF
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: allow-by-name, namespace: egress}
spec:
  endpointSelector: {matchLabels: {app: by-name}}
  egress:
  - toEndpoints:
    - matchLabels: {"k8s:io.kubernetes.pod.namespace": kube-system, "k8s:k8s-app": kube-dns}
    toPorts:
    - ports: [{port: "53", protocol: UDP}, {port: "53", protocol: TCP}]
      rules:
        dns: [{matchPattern: "*"}]
  - toFQDNs: [{matchName: $NAMED}]
    toPorts:
    - ports: [{port: "8080", protocol: TCP}]
EOF
expect_reaches "the name rule lets by-name reach $NAMED" by-name "http://$NAMED:8080/"
expect_refused "the name rule leaves $OTHER refused to by-name" by-name "http://$OTHER:8080/"
expect_refused "the name rule leaves $ADDR_HOST refused to by-name by address" by-name "http://$ADDR_HOST:8080/"
expect_refused "the name rule opens nothing for by-address" by-address "http://$NAMED:8080/"

if on cp1 "ip -4 rule show" | grep -q '^8:.*fwmark 0x200/0xf00 iif lo lookup main'; then
  pass "the Cilium agent added the proxy source-check rule"
else
  fail "no proxy source-check rule: $(on cp1 'ip -4 rule show' | head -5)"
fi
on cp1 "sysctl -qw net.ipv4.conf.all.src_valid_mark=1"
expect_reaches "with src_valid_mark=1, the name rule still lets by-name reach $NAMED through the DNS proxy" by-name "http://$NAMED:8080/"
on cp1 "sysctl -qw net.ipv4.conf.all.src_valid_mark=0"

# Cilium enforces a Kubernetes NetworkPolicy too, so the export must hold one.
# This one selects no pod, so it changes no traffic.
on cp1 "$K apply -f -" >/dev/null <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: native-selects-nothing
  namespace: egress
spec:
  podSelector:
    matchLabels:
      app: none
  policyTypes: [Ingress]
EOF

# The export the docs give, as an operator runs it.
on cp1 "cd /tmp && $K get ciliumclusterwidenetworkpolicies,ciliumnetworkpolicies,networkpolicies -A -o yaml > network-policies.yaml"
exported=$(on cp1 "cat /tmp/network-policies.yaml")
for p in stratum-default-deny stratum-allow-same-namespace-egress stratum-coredns stratum-local-path-provisioner \
  stratum-dashboard allow-by-address allow-by-name native-selects-nothing; do
  if grep -Eq "^ +name: $p\$" <<<"$exported"; then
    pass "the export holds $p"
  else
    fail "the export has no policy named $p"
  fi
done

done_testing
