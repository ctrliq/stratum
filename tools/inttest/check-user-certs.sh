#!/usr/bin/env bash
# `certs issue-user` signs a person in by name, and removing one person's binding leaves the others working.
. "$(dirname "$0")/harness.sh"

start_cluster
trap finish EXIT

OUT=$(mktemp -d)
issue() { "$STRATUM" certs issue-user "$@" 2>&1; }
as() { "$ROOT/bin/kubectl" --kubeconfig "$OUT/$1.kubeconfig" "${@:2}"; }
can_list() { as "$1" get pods -A >/dev/null 2>&1; }
cannot_list() { ! can_list "$1"; }
labelled() { $K get nodes -l stratum.ciq.com/control-plane=true -o name | grep -q .; }

# issue-user refuses on a node not yet labelled control plane, and the label lands after start_cluster returns.
if ! wait_for "the control-plane label" 120 labelled; then
  fail "this node was never labelled control plane"
  done_testing; exit 1
fi

if out=$(issue --name alice --group team-a --ttl 1h --out "$OUT/alice.kubeconfig"); then
  pass "issue-user issued alice"
else
  fail "issue-user alice: $out"
  done_testing; exit 1
fi
assert_contains "it names the record" "recorded as kube-system/stratum-user-cert-" "$out"
assert_eq "alice's kubeconfig is 0600" "600" "$(stat -c %a "$OUT/alice.kubeconfig")"
assert_eq "the apiserver reads alice's user name" "alice" \
  "$(as alice auth whoami -o jsonpath='{.status.userInfo.username}')"
assert_contains "the apiserver reads alice's group" "team-a" \
  "$(as alice auth whoami -o jsonpath='{.status.userInfo.groups}')"

cert=$(mktemp)
as alice config view --raw -o jsonpath='{.users[0].user.client-certificate-data}' | base64 -d >"$cert"
if ! openssl x509 -in "$cert" -noout -checkend 4200 >/dev/null && openssl x509 -in "$cert" -noout -checkend 3000 >/dev/null; then
  pass "alice's certificate lives the hour asked for"
else
  fail "alice's certificate does not live an hour: $(openssl x509 -in "$cert" -noout -enddate)"
fi
rm -f "$cert"

issue --name bob --ttl 1h --out "$OUT/bob.kubeconfig" >/dev/null || fail "issue-user bob"

out=$(issue --name carol --group team-a --ttl 1h --out "$OUT/carol.kubeconfig" || true)
assert_contains "a group alice carries is refused for carol" "also on alice's certificate" "$out"
if [[ -e $OUT/carol.kubeconfig ]]; then fail "the refusal wrote a kubeconfig"; else pass "the refusal writes no kubeconfig"; fi
out=$(issue --name carol --ttl 721h --out "$OUT/carol.kubeconfig" || true)
assert_contains "a lifetime over the maximum is refused" "is outside 10m0s to 720h0m0s" "$out"
out=$(issue --name system:carol --ttl 1h --out "$OUT/carol.kubeconfig" || true)
assert_contains "a system: name is refused" "reserved" "$out"

if cannot_list alice; then pass "alice can do nothing before a binding"; else fail "alice listed pods with no binding"; fi
$K create clusterrolebinding alice-view --clusterrole view --user alice >/dev/null
$K create clusterrolebinding bob-view --clusterrole view --user bob >/dev/null
if wait_for "alice to list pods" 30 can_list alice; then pass "alice lists pods through her binding"; else fail "alice cannot list pods"; fi
if wait_for "bob to list pods" 30 can_list bob; then pass "bob lists pods through his binding"; else fail "bob cannot list pods"; fi

$K delete clusterrolebinding alice-view >/dev/null
if wait_for "alice to be refused" 30 cannot_list alice; then pass "deleting alice's binding removes her access"; else fail "alice still lists pods"; fi
if can_list bob; then pass "bob keeps his access"; else fail "bob lost his access with alice's binding"; fi

out=$("$STRATUM" certs list-users 2>&1)
if grep -Eq '^alice +team-a +[0-9TZ:-]+ +valid +stratum-user-cert-[0-9a-f]{16} +[^ ]+$' <<<"$out"; then
  pass "list-users shows alice valid"
else
  fail "list-users has no valid alice row: $out"
fi
if grep -Eq '^bob +- +[0-9TZ:-]+ +valid +stratum-user-cert-[0-9a-f]{16} +[^ ]+$' <<<"$out"; then
  pass "list-users shows bob valid"
else
  fail "list-users has no valid bob row: $out"
fi

done_testing
