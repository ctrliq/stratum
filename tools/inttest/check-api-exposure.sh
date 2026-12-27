#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A control plane's host listeners, limited to the networks that need them by
# the firewalld zones the installation docs give ("Limit who can reach the
# API server"), on a node with three interfaces and a VIP.
#
# The cluster is cp1 alone, with the VIP. cp2 never starts Stratum: it is a
# plain machine on the node subnet, which is where another node's traffic
# comes from. cp1 also gets two veth pairs whose far ends sit in network
# namespaces of their own: mgmt0, a management network, and pub0, a network
# nothing should manage the cluster from. A connection from a namespace
# arrives on that interface with that network's source address, as one from
# another machine would.
#
# cp1 also gets lxcbr0, a bridge as LXC makes it. It matches both interface
# bindings `stratum up` adds, lxc+ in trusted and lxcbr+ in the default zone,
# and the node image's firewalld applies the default zone to it, whose name
# sorts first. So it is named with the other interfaces while the default
# zone opens the port, and no longer once the zones are applied.
#
# First 6443/tcp is opened in the interfaces' own zone, the configuration the
# zones replace: the API answers on pub0 and `stratum up` names both extra
# interfaces. Then the zones are applied. The node subnet must still reach
# the API on the node IP and the VIP, and the kubelet and the admission
# webhook; the management network must reach the API on every address and the
# Cilium metrics ports; pub0 must reach none of them; and the next start must
# print no exposure line.
#
# Skipped, with the reason, where firewalld cannot run in the node container.
. "$(dirname "$0")/harness-ha.sh"

MGMT_NET=198.51.100 PUB_NET=203.0.113 LXC_NET=10.0.3
NODE_IP=$(ip_of cp1)
NODE_SUBNET=$HA_SUBNET.0/24
POD_RANGE=10.245.0.0/16

# Cilium serves its metrics only when told to.
# shellcheck disable=SC2034  # read by harness-ha.sh's node_up
HA_NETWORK="    cilium:
      metrics: true"

skip() { echo "  skip  $*"; echo "PASS: $(basename "$0") (skipped)"; exit 0; }

firewalld_running() { [[ $(on cp1 "firewall-cmd --state" 2>/dev/null) == running ]]; }
firewalld_up() {
  on cp1 "command -v firewalld dbus-daemon >/dev/null && mkdir -p /run/dbus && dbus-daemon --system --fork" >/dev/null 2>&1 || return 1
  docker exec -d "$HA_PREFIX-cp1" bash -c 'firewalld --nofork >/tmp/firewalld.log 2>&1'
  wait_for "firewalld to start" 60 firewalld_running 2>/dev/null
}
fw() { on cp1 "firewall-cmd -q $*"; }

# far_end IFACE NS NET — IFACE on cp1 as NET.1, its peer in NS as NET.2, with
# every other address routed through cp1.
far_end() {
  on cp1 "ip netns add $2 &&
    ip link add $1 type veth peer name far0 netns $2 &&
    ip addr add $3.1/24 dev $1 && ip link set $1 up &&
    ip -n $2 addr add $3.2/24 dev far0 && ip -n $2 link set lo up && ip -n $2 link set far0 up &&
    ip -n $2 route add default via $3.1"
}

# dial FROM ADDRESS PORT — "open" when a TCP connection is accepted, otherwise
# why it was not. FROM is cp2, cp1 (the node itself) or one of cp1's
# namespaces.
dial() {
  local run="python3 - $2 $3"
  case $1 in
    cp1 | cp2) ;;
    *) run="ip netns exec $1 $run"; set -- cp1 ;;
  esac
  on "$1" "$run" 2>&1 <<'PY' || true
import socket, sys
try:
    socket.create_connection((sys.argv[1], int(sys.argv[2])), 5).close()
    print("open")
except OSError as e:
    print("closed: %s" % e)
PY
}
answers() { [[ $(dial "$@") == open ]]; }
assert_open() {  # description, from, address, port
  if wait_for "$1" 30 answers "$2" "$3" "$4"; then pass "$1"; else fail "$1: $(dial "$2" "$3" "$4")"; fi
}
assert_closed() {  # description, from, address, port
  local got; got=$(dial "$2" "$3" "$4")
  if [[ $got == closed:* ]]; then pass "$1 (${got#closed: })"; else fail "$1: the connection was accepted"; fi
}
# A port nothing listens on is closed to everyone, which would prove nothing.
listening() { answers cp1 127.0.0.1 "$1"; }

if ! firewalld_up; then
  skip "firewalld does not run in this node container: $(on cp1 "tail -3 /tmp/firewalld.log" 2>/dev/null | tr '\n' ' ')"
fi
lxc_bridge() { on cp1 "ip link add lxcbr0 type bridge && ip addr add $LXC_NET.1/24 dev lxcbr0 && ip link set lxcbr0 up"; }
if ! out=$({ far_end mgmt0 mgmt "$MGMT_NET" && far_end pub0 pub "$PUB_NET" && lxc_bridge; } 2>&1); then
  skip "cannot add a second interface to this node container: $(tr '\n' ' ' <<<"$out")"
fi
trap finish EXIT

# The configuration the zones replace: the ports opened in the zone every
# interface falls into.
fw --zone=public --add-port=6443/tcp --add-port=9962-9964/tcp

node_up cp1
wait_for "cp1 to start" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "the VIP to answer" 300 api_via "$HA_VIP" cp1 || { node_log cp1; exit 1; }
pass "cp1 up, API answering on the VIP"

assert_open "before the zones, the API answers pub0" pub "$PUB_NET.1" 6443
exposure='the API server port 6443/tcp is admitted from any address on lxcbr0 (zone "public"), mgmt0 (zone "public"), pub0 (zone "public"), none of which holds the node IP.'
assert_contains "stratum up names the interfaces that admit the API server port" "$exposure" "$(on cp1 "grep 'WARN: firewalld:' /tmp/stratum.log" || true)"
bridge_zones=$(on cp1 "firewall-cmd --get-zone-of-interface=lxcbr+; firewall-cmd --get-zone-of-interface=lxc+" 2>&1 | tr '\n' ' ')
assert_contains "stratum up bound lxcbr+ to the default zone and lxc+ to trusted" "public trusted" "$bridge_zones"

# A working cluster first, so that what the zones change is the only change.
coredns_available() { [[ $(on cp1 "$K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}'" 2>/dev/null) -ge 1 ]]; }
if wait_for "cp1 Ready" 600 ready_at_least cp1 1 && wait_for "CoreDNS available" 300 coredns_available; then
  pass "the cluster works with firewalld running"
else
  fail "the cluster does not work with firewalld running, before the zones"; done_testing; exit 1
fi
wait_for "cilium-envoy's metrics listener" 120 listening 9964 || { fail "nothing listens on 9964/tcp"; done_testing; exit 1; }
assert_open "before the zones, cilium-envoy's metrics answer pub0" pub "$NODE_IP" 9964

# The zones of the installation docs, with this node's networks.
fw --permanent --new-zone=stratum
fw --permanent --zone=stratum --add-source="$NODE_SUBNET"
fw --permanent --zone=stratum \
  --add-port=6443/tcp --add-port=10250/tcp --add-port=2379-2380/tcp \
  --add-port=8472/udp --add-port=4240/tcp --add-port=9448/tcp
fw --permanent --zone=stratum --add-service=ssh
fw --permanent --zone=trusted --add-source="$POD_RANGE"
fw --permanent --new-zone=stratum-mgmt
fw --permanent --zone=stratum-mgmt --add-source="$MGMT_NET.0/24"
fw --permanent --zone=stratum-mgmt --add-port=6443/tcp
fw --permanent --zone=stratum-mgmt --add-port=9962-9964/tcp
fw --permanent --zone=stratum-mgmt --add-service=ssh
fw --reload
for port in 6443/tcp 9962-9964/tcp; do
  if fw --zone=public --query-port="$port"; then fail "$port is still open in the public zone"
  else pass "$port is no longer open in the public zone"
  fi
done

zones_hold() {
  local port
  # The node subnet: the node IPs and the VIP stay admitted.
  assert_open "$1the API answers the node subnet on the node IP" cp2 "$NODE_IP" 6443
  assert_open "$1the API answers the node subnet on the VIP" cp2 "$HA_VIP" 6443
  assert_open "$1the kubelet answers the node subnet" cp2 "$NODE_IP" 10250
  assert_open "$1the admission webhook answers the node subnet" cp2 "$NODE_IP" 9448
  assert_closed "$1cilium-envoy's metrics refuse the node subnet" cp2 "$NODE_IP" 9964

  assert_open "$1the API answers the management network on mgmt0" mgmt "$MGMT_NET.1" 6443
  assert_open "$1the API answers the management network on the node IP" mgmt "$NODE_IP" 6443
  assert_open "$1the API answers the management network on the VIP" mgmt "$HA_VIP" 6443
  assert_open "$1cilium-envoy's metrics answer the management network" mgmt "$NODE_IP" 9964
  assert_closed "$1the kubelet refuses the management network" mgmt "$NODE_IP" 10250
  assert_closed "$1the admission webhook refuses the management network" mgmt "$NODE_IP" 9448

  assert_closed "$1the API refuses pub0 on that interface's address" pub "$PUB_NET.1" 6443
  assert_closed "$1the API refuses pub0 on the node IP" pub "$NODE_IP" 6443
  assert_closed "$1the API refuses pub0 on the VIP" pub "$HA_VIP" 6443
  assert_closed "$1the kubelet refuses pub0" pub "$NODE_IP" 10250
  assert_closed "$1the admission webhook refuses pub0" pub "$NODE_IP" 9448
  assert_closed "$1cilium-envoy's metrics refuse pub0" pub "$NODE_IP" 9964

  # The operator's metrics are served only once its pod runs, so a port
  # nothing listens on yet is noted, not probed.
  for port in 9962 9963; do
    if listening "$port"; then
      assert_open "$1$port/tcp answers the management network" mgmt "$NODE_IP" "$port"
      assert_closed "$1$port/tcp refuses pub0" pub "$NODE_IP" "$port"
      assert_closed "$1$port/tcp refuses the node subnet" cp2 "$NODE_IP" "$port"
    else
      echo "  note  nothing listens on $port/tcp, so it is not probed"
    fi
  done

  # With the serving certificate verified for each address.
  if wait_for "the API to answer cp1 itself" 60 api_via "$NODE_IP" cp1 && api_via "$HA_VIP" cp1; then
    pass "$1the API answers the node itself on the node IP and the VIP"
  else
    fail "$1the API does not answer the node itself on the node IP and the VIP"
  fi
}
zones_hold ""

# A new CoreDNS pod is Ready only once it has listed the cluster's Services
# from the API server, which it reaches from its pod address through the
# lxc+ binding `stratum up` added. The reload must not have taken that away.
if on cp1 "$K -n kube-system rollout restart deploy/coredns" >/dev/null &&
   on cp1 "$K -n kube-system rollout status deploy/coredns --timeout=300s" >/dev/null 2>&1; then
  pass "new pods reach the API server with the zones applied"
else
  fail "new CoreDNS pods did not become Ready with the zones applied"
fi

# The next start, as a reboot or `systemctl restart stratum` would make it.
on cp1 "pkill -TERM -f '/dist/stratum u[p]'" || true
wait_for "cp1's stratum to stop" 120 on cp1 "! pgrep -f '/dist/stratum u[p]'" || fail "cp1's stratum did not stop"
on cp1 "mv /tmp/stratum.log /tmp/stratum.first.log"
node_up cp1
wait_for "cp1 to start again" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "the VIP to answer again" 300 api_via "$HA_VIP" cp1 || { node_log cp1; exit 1; }
warnings=$(on cp1 "grep 'WARN: firewalld:' /tmp/stratum.log" || true)
if [[ $warnings == *"the API server port"* ]]; then fail "stratum up still reports the API server port with the zones applied: $warnings"
else pass "stratum up reports no interface that admits the API server port"
fi
wait_for "cilium-envoy's metrics listener" 300 listening 9964 || fail "nothing listens on 9964/tcp after the restart"
zones_hold "after a restart, "

done_testing
