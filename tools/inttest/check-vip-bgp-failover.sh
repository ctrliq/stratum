#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# Announce the VIP over BGP (spec.vip.bgp) and assert the router follows the
# kube-vip lease: exactly one path for the VIP's /32, its next hop the lease
# holder, and the path moving when the holder hands over and when it is lost.
#
# The nodes share one docker network, where ARP alone would carry the VIP.
# So each node reaches the VIP through the router (a /32 route via it) and
# refuses to answer ARP for an address on lo: the VIP answering then proves
# the router learned it over BGP, the way a host in another rack reaches it.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

LOCAL_ASN=64512
HA_VIP_BGP="    bgp:
      localASN: $LOCAL_ASN
      holdTime: 9
      keepaliveTime: 3
      peers:
      - address: $HA_PEER_IP
        asn: $HA_PEER_ASN"
export HA_VIP_BGP

bgp_peer_up "$LOCAL_ASN" || { fail "the BGP router did not start"; done_testing; exit 1; }
pass "BGP router up at $HA_PEER_IP (AS $HA_PEER_ASN)"
for n in $HA_NODES; do bgp_route_via_peer "$n"; done
pass "every node reaches the VIP through the router, with ARP for it off"

ha_bring_up

# Every control plane renders the peering into kube-vip: the VIP on lo, and
# this node's own address as its router ID.
for n in $HA_NODES; do
  # Whitespace folded, so the args read as one line whatever the indent.
  args=$(on "$n" "cat $ROOT/config/manifests/kube-vip.yaml" | tr -s '[:space:]' ' ')
  assert_contains "$n: kube-vip binds the VIP to lo" '- --interface - lo ' "$args"
  assert_contains "$n: kube-vip peers with the router" "$HA_PEER_IP:$HA_PEER_ASN::false:179" "$args"
  assert_contains "$n: kube-vip's router ID is its node IP" "- --bgpRouterID - $(ip_of "$n") " "$args"
  assert_contains "$n: kube-vip's hold timer" '- --bgpHoldTimer - "9" ' "$args"
done

# one_path — the router holds exactly one next hop for the VIP, a node's. It
# sets path_holder to that node.
path_holder=
one_path() {
  local hops; hops=$(bgp_nexthops)
  [[ -n $hops && $hops != *$'\n'* ]] || return 1
  path_holder=$(node_named "$hops"); [[ -n $path_holder ]]
}
if wait_for "the router to learn the VIP from one node" 180 one_path; then
  pass "the router has one path for $HA_VIP/32, via $path_holder"
else
  fail "the router does not hold exactly one path for $HA_VIP/32: $(bgp_nexthops | paste -sd, -)"
  docker exec "$HA_PREFIX-peer" vtysh -c 'show ip bgp summary' >&2 || true
  done_testing; exit 1
fi

# Only the lease holder announces: the path stays single while every node is
# up, and its next hop is the node that holds the VIP.
holder=
has_holder() { holder=$(vip_holder); [[ -n $holder ]]; }
wait_for "a VIP holder" 120 has_holder || true
assert_eq "the path's next hop is the lease holder" "$holder" "$path_holder"
# one_path, not a line count: bgp_nexthops prints an empty line when there
# is no path, which counts the same as one.
single=1
for _ in 1 2 3 4 5 6; do
  sleep 3
  one_path || { single=0; break; }
done
if (( single )); then pass "no other control plane announces the VIP"; else fail "more than one path: $(bgp_nexthops | paste -sd, -)"; fi

watcher=cp1; [[ $holder == cp1 ]] && watcher=cp2
if api_via "$HA_VIP" "$watcher"; then pass "$watcher reaches the API on the VIP through the router"
else fail "$watcher cannot reach the API on the VIP through the router"; fi

# moved_from NODE — the single path now names a node other than NODE.
moved_from() { one_path && [[ $path_holder != "$1" ]]; }

# A handover: kube-vip stopped cleanly on the holder releases its lease and
# withdraws the route, so another node takes both without waiting out a timer.
manifest=$ROOT/config/manifests/kube-vip.yaml
on "$holder" "mv $manifest $ROOT/kube-vip.yaml.parked"
handed=$SECONDS
if wait_for "the path to move off $holder after a clean stop" 120 moved_from "$holder"; then
  pass "a clean kube-vip stop on $holder moved the path to $path_holder in $((SECONDS - handed))s"
else
  fail "the path did not move off $holder after a clean stop: $(bgp_nexthops | paste -sd, -)"
fi
on "$holder" "mv $ROOT/kube-vip.yaml.parked $manifest"

# A loss: the holder disappears without withdrawing anything. The router
# drops its path when the 9s hold timer expires, and the new holder's is the
# one left.
wait_for "a VIP holder" 120 has_holder || true
wait_for "one path, via the holder" 120 one_path || true
[[ -n $holder && $holder == "$path_holder" ]] || { fail "no settled holder before the loss (VIP $holder, path $path_holder)"; done_testing; exit 1; }
docker stop -t 5 "$HA_PREFIX-$holder" >/dev/null
lost=$SECONDS
pass "stopped $holder"
if wait_for "the path to move off $holder after its loss" 120 moved_from "$holder"; then
  pass "losing $holder moved the path to $path_holder in $((SECONDS - lost))s"
else
  fail "the path did not move off $holder after its loss: $(bgp_nexthops | paste -sd, -)"
  done_testing; exit 1
fi
# The path must name the node now holding the VIP, and the probes below run
# from the third node: the new holder has the VIP on its own lo and would
# reach it without the router.
old_holder=$holder
wait_for "a new VIP holder" 120 has_holder || true
assert_eq "the new path's next hop is the new lease holder" "$holder" "$path_holder"
watcher=
for n in $HA_NODES; do
  if [[ $n != "$old_holder" && $n != "$path_holder" ]]; then watcher=$n; fi
done
[[ -n $watcher ]] || { fail "no surviving node other than the new holder to probe from"; done_testing; exit 1; }
if wait_for "the API on the VIP" 120 api_via "$HA_VIP" "$watcher"; then
  pass "API answering on the VIP through the router, TLS-verified, from $watcher, $((SECONDS - lost))s after losing $old_holder"
else
  fail "the API on the VIP did not come back"
fi
if on "$watcher" "$K --server https://$HA_VIP:6443 create configmap vip-bgp-failover-probe -n default --from-literal=at=\$(date +%s)" >/dev/null 2>&1; then
  pass "a write through the VIP succeeds after failover"
else
  fail "a write through the VIP failed after failover"
fi

done_testing
