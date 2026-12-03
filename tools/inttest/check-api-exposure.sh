#!/usr/bin/env bash
# The API server port, limited to the node subnet and a management network by
# the firewalld zones the installation docs give ("Limit who can reach the API
# server"), on a node with three interfaces.
#
# The node container has one interface, eth0, which holds the node IP. The
# check adds two veth pairs whose far ends sit in network namespaces of their
# own: mgmt0, a management network, and pub0, a network nothing should manage
# the cluster from. A connection from a namespace arrives on that interface
# with that network's source address, as one from another machine would.
#
# First 6443/tcp is opened in the interfaces' own zone, the configuration the
# zones replace: the API answers on pub0 and `stratum up` names both extra
# interfaces. Then the zones are applied: the API must still answer on mgmt0
# and to the node itself, must refuse pub0 on that interface's address and on
# the node IP, and the next start must print no exposure line.
#
# Skipped, with the reason, where firewalld cannot run in the node container.
. "$(dirname "$0")/harness.sh"

MGMT_NET=198.51.100 PUB_NET=203.0.113
NODE_IP=$(ip -o -4 addr show dev eth0 scope global | awk '{print $4}' | cut -d/ -f1 | head -1)
NODE_SUBNET=$(ip -o -4 route show dev eth0 scope link | awk '{print $1}' | head -1)
POD_RANGE=10.245.0.0/16

skip() { echo "  skip  $*"; }

firewalld_running() { [[ $(firewall-cmd --state 2>/dev/null) == running ]]; }
firewalld_up() {
  command -v firewalld >/dev/null && command -v dbus-daemon >/dev/null || return 1
  mkdir -p /run/dbus
  dbus-daemon --system --fork >/tmp/dbus.log 2>&1 || return 1
  firewalld --nofork >/tmp/firewalld.log 2>&1 &
  wait_for "firewalld to start" 60 firewalld_running 2>/dev/null
}

# far_end IFACE NS NET — IFACE on the node as NET.1, its peer in NS as NET.2,
# with every other address routed through the node.
far_end() {
  ip netns add "$2"
  ip link add "$1" type veth peer name far0 netns "$2"
  ip addr add "$3.1/24" dev "$1"
  ip link set "$1" up
  ip -n "$2" addr add "$3.2/24" dev far0
  ip -n "$2" link set lo up
  ip -n "$2" link set far0 up
  ip -n "$2" route add default via "$3.1"
}

# dial NS ADDRESS — "open" when a TCP connection from NS to ADDRESS:6443 is
# accepted, otherwise why it was not.
dial() {
  ip netns exec "$1" python3 - "$2" <<'PY' 2>&1 || true
import socket, sys
try:
    socket.create_connection((sys.argv[1], 6443), 5).close()
    print("open")
except OSError as e:
    print("closed: %s" % e)
PY
}
answers() { [[ $(dial "$1" "$2") == open ]]; }
assert_open() {  # description, namespace, address
  if wait_for "$1" 30 answers "$2" "$3"; then pass "$1"; else fail "$1: $(dial "$2" "$3")"; fi
}
assert_closed() {  # description, namespace, address
  local got; got=$(dial "$2" "$3")
  if [[ $got == closed:* ]]; then pass "$1 (${got#closed: })"; else fail "$1: the connection was accepted"; fi
}

if [[ -z $NODE_IP || -z $NODE_SUBNET ]]; then
  skip "no IPv4 node subnet on eth0, so there is no node network to write the zones for"
  echo "PASS: $(basename "$0") (skipped)"
  exit 0
fi
if ! firewalld_up; then
  skip "firewalld does not run in this node container: $(tail -3 /tmp/firewalld.log 2>/dev/null | tr '\n' ' ')"
  echo "PASS: $(basename "$0") (skipped)"
  exit 0
fi
if ! { far_end mgmt0 mgmt "$MGMT_NET" && far_end pub0 pub "$PUB_NET"; } 2>/tmp/far-end.log; then
  skip "cannot add a second interface to this node container: $(tr '\n' ' ' </tmp/far-end.log)"
  echo "PASS: $(basename "$0") (skipped)"
  exit 0
fi

# The configuration the zones replace: the port opened in the zone every
# interface falls into.
firewall-cmd -q --zone=public --add-port=6443/tcp

start_cluster
trap finish EXIT

assert_open "before the zones, the API answers on pub0" pub "$PUB_NET.1"
exposure='the API server port 6443/tcp is admitted from any address on mgmt0 (zone "public"), pub0 (zone "public"), none of which holds the node IP.'
assert_contains "stratum up names the interfaces that admit the API server port" "$exposure" "$(grep 'WARN: firewalld:' /tmp/stratum.log || true)"

# A working cluster first, so that what the zones change is the only change.
coredns_available() { [[ $($K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}' 2>/dev/null) -ge 1 ]]; }
if wait_for "CoreDNS available" 300 coredns_available; then pass "CoreDNS is available with firewalld running"
else fail "CoreDNS is not available with firewalld running, before the zones"; done_testing; exit 1
fi

# The zones of the installation docs, with this node's networks.
firewall-cmd -q --permanent --new-zone=stratum
firewall-cmd -q --permanent --zone=stratum --add-source="$NODE_SUBNET"
firewall-cmd -q --permanent --zone=stratum \
  --add-port=6443/tcp --add-port=10250/tcp --add-port=2379-2380/tcp \
  --add-port=8472/udp --add-port=4240/tcp --add-port=9448/tcp
firewall-cmd -q --permanent --zone=stratum --add-service=ssh
firewall-cmd -q --permanent --zone=trusted --add-source="$POD_RANGE"
firewall-cmd -q --permanent --new-zone=stratum-mgmt
firewall-cmd -q --permanent --zone=stratum-mgmt --add-source="$MGMT_NET.0/24"
firewall-cmd -q --permanent --zone=stratum-mgmt --add-port=6443/tcp
firewall-cmd -q --permanent --zone=stratum-mgmt --add-service=ssh
firewall-cmd -q --permanent --zone=public --remove-port=6443/tcp 2>/dev/null || true
firewall-cmd -q --reload
if firewall-cmd -q --zone=public --query-port=6443/tcp; then fail "6443/tcp is still open in the public zone"
else pass "6443/tcp is no longer open in the public zone"
fi

zones_hold() {
  assert_open "$1the API answers the management network on mgmt0" mgmt "$MGMT_NET.1"
  assert_open "$1the API answers the management network on the node IP" mgmt "$NODE_IP"
  assert_closed "$1the API refuses pub0 on that interface's address" pub "$PUB_NET.1"
  assert_closed "$1the API refuses pub0 on the node IP" pub "$NODE_IP"
  # shellcheck disable=SC2086  # $K is a command line, split on purpose
  if wait_for "the API to answer the node itself" 60 $K get --raw /healthz; then pass "$1the API answers the node itself"
  else fail "$1the API does not answer the node itself"
  fi
}
zones_hold ""

# A new CoreDNS pod is Ready only once it has listed the cluster's Services
# from the API server, which it reaches from its pod address through the
# lxc+ binding `stratum up` added. The reload must not have taken that away.
if $K -n kube-system rollout restart deploy/coredns >/dev/null &&
   $K -n kube-system rollout status deploy/coredns --timeout=300s >/dev/null 2>&1; then
  pass "new pods reach the API server with the zones applied"
else
  fail "new CoreDNS pods did not become Ready with the zones applied"
fi

stop_cluster
start_cluster
warnings=$(grep 'WARN: firewalld:' /tmp/stratum.log || true)
if [[ $warnings == *"the API server port"* ]]; then fail "stratum up still reports the API server port with the zones applied: $warnings"
else pass "stratum up reports no interface that admits the API server port"
fi
zones_hold "after a restart, "

done_testing
