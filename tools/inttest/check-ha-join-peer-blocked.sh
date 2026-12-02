#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A control-plane join from a node whose firewall drops inbound 2380/tcp,
# then the same join command once the port is open.
#
# The existing controller's etcd cannot reach such a member, so the member
# would stay a learner that never catches up, and no other control plane
# could join while it waits. The join must refuse within its 30-second wait,
# name the ports to open, and remove its member again, so that a re-run with
# the port open joins.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

ha_seed_up

CP2_PEER="https://$(ip_of cp2):2380"
# Every source but the node itself, as a host firewall with no rule for the
# port drops it.
peer_block() { on cp2 "iptables $1 INPUT ! -i lo -p tcp --dport 2380 -j DROP"; }
peer_block -I || { fail "could not block cp2's etcd peer port"; done_testing; exit 1; }

# in_log TEXT — cp2's join log holds TEXT. Read on the host: `on` joins its
# arguments into one command string, and TEXT carries quotes.
in_log() { local log; log=$(on cp2 "cat /tmp/stratum.log" 2>/dev/null) || return 1; [[ $log == *"$1"* ]]; }
# The join's own process: the bracket keeps the pattern from matching the
# shell that runs pgrep.
join_gone() { on cp2 "! pgrep -f '/dist/stratum u[p]' >/dev/null"; }

ha_join_start cp2
if ! wait_for "cp2's join to wait for the peer dial" 600 in_log "waiting for the other control planes to reach"; then
  fail "cp2's join never reached the peer-dial wait"; node_log cp2; done_testing; exit 1
fi
waited_at=$SECONDS
if wait_for "cp2's join to refuse" 120 in_log "no other control plane connected to this node's etcd peer URL $CP2_PEER"; then
  took=$((SECONDS - waited_at))
  if (( took <= 90 )); then pass "cp2's join refused ${took}s into the peer-dial wait"
  else fail "cp2's join took ${took}s to refuse, want about 30s"
  fi
else
  fail "cp2's join did not refuse with the peer-dial error"; node_log cp2; done_testing; exit 1
fi
wait_for "cp2's join to exit" 60 join_gone || fail "cp2's refused join is still running"
if in_log "2379-2380/tcp"; then pass "the refusal names the ports to open"
else fail "the refusal does not name 2379-2380/tcp"; node_log cp2
fi
if in_log "removed again by ID"; then pass "the refusal says the member was removed again"
else fail "the refusal does not say the member was removed"; node_log cp2
fi
if ! members=$(on cp1 "/dist/stratum etcdctl member list" 2>&1); then fail "could not read cp1's member list: $members"
elif [[ $members != *"$CP2_PEER"* ]]; then pass "cp1's etcd lists no member at $CP2_PEER"
else fail "cp1's etcd still lists cp2's member: $members"
fi

peer_block -D || { fail "could not unblock cp2's etcd peer port"; done_testing; exit 1; }
if ha_join cp2 && wait_for "etcd to reach 2 started voters" 300 etcd_at_least cp1 2; then
  pass "the same join command joins cp2 once the port is open"
else
  fail "cp2 did not join after the port was opened"; node_log cp2
fi
if in_log "adopting it instead"; then fail "the re-run adopted a member the refused join should have removed"
else pass "the re-run joined as a fresh member"
fi

done_testing
