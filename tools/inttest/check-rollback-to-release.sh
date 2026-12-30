#!/usr/bin/env bash
# ske-inttest: previous=v1.37.1-stratum.0-rc.1
#
# A node upgraded from a published engine release to this build, then rolled
# back to that release with `stratum rollback`: the release's operator must
# go on applying and pruning the add-ons.
#
# The release's operator applies nothing unless the staged tree under the
# manifests directory digests to what its own start recorded, and it digests
# every file under a stack name the cluster's desired record has ever held.
# Its start removes only the files it did not render from the stack
# directories it stages itself. So a file this build stages in a directory
# the release does not know would outlive the rollback and refuse every pass
# from then on: no add-on applied, none pruned, and a log line that asks for
# a `stratum up` which changes nothing.
#
# This build stages two files the release does not: the network policy
# settings and the user roles. After the rollback the release's start must
# have removed them, a stack directory dropped afterwards must be applied, and
# the objects only this build declares, the settings ConfigMap, the network
# policies and the user roles, must be pruned.
#
# It also stages a bundled stack directory the release does not know,
# runtime-classes, from spec.runtimeClasses, which the config gets only after
# the release started. The rollback is refused while the config sets the key,
# then, with the key removed, must remove the directory itself; the release's
# operator must then apply again and prune the RuntimeClass.
#
# previous= is the release check-upgrade-from-release.sh upgrades from: one on
# another Kubernetes patch than this build, so the upgrade is one, and leaves
# the backup set the rollback restores. Move the two forward together.
. "$(dirname "$0")/harness.sh"

PREVIOUS=/dist/stratum-previous
NEW=/dist/stratum
if [[ ! -x $PREVIOUS ]]; then
  echo "FAIL: no previous release at $PREVIOUS; tools/inttest-run.sh stages it from PREVIOUS=<path> or dist/stratum-previous" >&2
  exit 1
fi

# The documented install location: the upgrade replaces this file and the
# rollback restores it.
STRATUM=/usr/local/bin/stratum
cp "$PREVIOUS" "$STRATUM"
chmod 0755 "$STRATUM"
PREV_VERSION=$("$STRATUM" version 2>&1 | head -1)
NEW_VERSION=$("$NEW" version 2>&1 | head -1)
echo "previous: $PREV_VERSION"
echo "under test: $NEW_VERSION"

sha() { sha256sum "$1" | cut -d' ' -f1; }
if [[ $(sha "$PREVIOUS") == "$(sha "$NEW")" ]]; then
  echo "FAIL: the previous release and the build under test are the same file; nothing to upgrade" >&2
  exit 1
fi

start_cluster
trap finish EXIT

wait_for "node registration" 120 sh -c "$K get nodes --no-headers | grep -q ."
node=$($K get nodes -o jsonpath='{.items[0].metadata.name}')
wait_for "node Ready" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"
pass "node Ready on $PREV_VERSION"

STACKS=$ROOT/manifests
SETTINGS_FILE=$STACKS/cilium/network-policy-settings.yaml
ROLES_FILE=$STACKS/node-mark/user-roles.yaml
CNP=ciliumnetworkpolicies.cilium.io
# Absence is the API server's own NotFound for that one object: a `get` that
# fails another way has not shown the object gone.
gone() {  # `kubectl get` arguments that name one object
  local out
  if out=$($K get "$@" 2>&1); then return 1; fi
  grep -qF 'Error from server (NotFound)' <<<"$out"
}
# The refusal this check exists for, as the operator logs it: counted only to
# say more when the check fails. A pass may refuse between the restored
# binary starting and its staging being recorded, so the count proves nothing.
refusals() { grep -rhc "does not match the recorded desired generation" "$ROOT/log" /tmp/stratum.log 2>/dev/null | awk '{s+=$1} END {print s+0}'; }
# apply_stack NAME — drop a one-ConfigMap stack directory, the way an
# administrator does, written elsewhere and moved into place.
apply_stack() {
  mkdir -p "$STACKS/$1"
  cat >"/tmp/$1.yaml" <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: $1
  namespace: default
data:
  written: by-the-operator
EOF
  mv "/tmp/$1.yaml" "$STACKS/$1/$1.yaml"
}
applied() { [[ $($K -n default get configmap "$1" -o jsonpath='{.data.written}' 2>/dev/null) == by-the-operator ]]; }

# The release's operator applies a dropped stack before the upgrade, so its
# doing so afterwards is the same thing asked twice, and a failure there is
# the rollback's.
apply_stack canary-before
if wait_for "the release's operator applies a dropped stack" 300 applied canary-before; then
  pass "$PREV_VERSION's operator applies a stack dropped into $STACKS"
else
  fail "$PREV_VERSION's operator did not apply a dropped stack: the check cannot tell a rollback's failure from its own"
  done_testing; exit 1
fi
if [[ -e $SETTINGS_FILE ]]; then
  fail "$PREV_VERSION already stages $SETTINGS_FILE: this check needs a release from before the network policies"
  done_testing; exit 1
fi

# A bundled stack directory the release does not stage: the release must not
# know it, or the rollback has no new directory to remove.
RC_DIR=$STACKS/runtime-classes
CONFIG=/etc/stratum/config.yaml
if grep -qaF 'runtime-classes/runtime-classes.yaml' "$PREVIOUS"; then
  fail "$PREV_VERSION stages runtime-classes: pick a bundled stack it lacks for this check"
  done_testing; exit 1
fi
if [[ -e $CONFIG ]]; then
  fail "$CONFIG already exists: this check writes its own"
  done_testing; exit 1
fi
# The release started without a config and does not read it again; this
# build's start after the upgrade does.
mkdir -p /etc/stratum
printf 'spec:\n  runtimeClasses: [inttest-rc]\n' >"$CONFIG"

# --- the upgrade, from the installed release ---------------------------------
rc=0
out=$(timeout 900 "$STRATUM" upgrade --from "$NEW" --soak 10 2>&1) || rc=$?
if [[ $rc -ne 0 ]]; then
  printf '%s\n' "$out" | tail -40 >&2
  fail "upgrade from $PREV_VERSION exited $rc"
  done_testing; exit 1
fi
assert_eq "installed stratum is this build" "$(sha "$NEW")" "$(sha "$STRATUM")"
wait_for "node Ready after the upgrade" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"

# This build has staged its settings and its operator has applied them and
# the policies made from them: the state a rollback starts from.
wait_for "this build to stage the network policy settings" 120 test -s "$SETTINGS_FILE"
pass "this build stages $SETTINGS_FILE"
wait_for "this build to stage the user roles" 120 test -s "$ROLES_FILE"
wait_for "the viewer role" 300 sh -c "$K get clusterrole stratum:viewer"
wait_for "the settings ConfigMap" 300 sh -c "$K -n kube-system get configmap stratum-network-policy"
wait_for "the CoreDNS policy" 600 sh -c "$K -n kube-system get $CNP stratum-coredns"
pass "this build's operator applied the settings and the base services' policies"
wait_for "this build to stage the RuntimeClasses" 120 test -s "$RC_DIR/runtime-classes.yaml"
wait_for "the inttest-rc RuntimeClass" 300 sh -c "$K get runtimeclass inttest-rc"
pass "this build stages $RC_DIR and its operator published RuntimeClass inttest-rc"

# --- the rollback --------------------------------------------------------------
# The release does not read spec.runtimeClasses, so it is refused first.
if out=$("$STRATUM" rollback --soak 5 2>&1); then
  fail "stratum rollback was not refused while $CONFIG sets spec.runtimeClasses"
  done_testing; exit 1
fi
assert_contains "the refusal names the key" "spec.runtimeClasses" "$out"
assert_contains "the refusal changed nothing" "nothing was changed" "$out"
assert_eq "the refused rollback kept this build installed" "$(sha "$NEW")" "$(sha "$STRATUM")"
rm -f "$CONFIG"

if ! out=$("$STRATUM" rollback --soak 5 2>&1); then
  printf '%s\n' "$out" | tail -30 >&2
  fail "stratum rollback failed"
  done_testing; exit 1
fi
assert_eq "the rollback restored the release's stratum binary" "$(sha "$PREVIOUS")" "$(sha "$STRATUM")"
assert_contains "the rollback says it removed the new stack directory" "removed $RC_DIR" "$out"
if [[ -e $RC_DIR ]]; then
  fail "$RC_DIR is still there after the rollback: $PREV_VERSION's operator digests it and applies nothing"
else
  pass "the rollback removed $RC_DIR, which $PREV_VERSION does not stage"
fi
if kill -0 "$STRATUM_PID" 2>/dev/null && cmp -s "/proc/$STRATUM_PID/exe" "$STRATUM"; then
  pass "the supervisor (pid $STRATUM_PID) runs the restored release"
else
  fail "the supervisor (pid $STRATUM_PID) is gone or runs $(readlink "/proc/$STRATUM_PID/exe" 2>&1), not $STRATUM"
fi
wait_for "apiserver healthy after the rollback" 180 sh -c "$K get --raw /healthz 2>/dev/null | grep -qx ok"
wait_for "node Ready after the rollback" 300 sh -c "$K get node $node --no-headers | grep -vq NotReady"

# The release's own start cleans the directory the file was staged in.
if wait_for "the release's start to remove the settings file" 120 sh -c "! test -e $SETTINGS_FILE"; then
  pass "$PREV_VERSION's start removed $SETTINGS_FILE, which it did not render"
else
  fail "$SETTINGS_FILE is still staged after the rollback: $PREV_VERSION's operator digests it and applies nothing"
fi
if wait_for "the release's start to remove the user roles file" 120 sh -c "! test -e $ROLES_FILE"; then
  pass "$PREV_VERSION's start removed $ROLES_FILE, which it did not render"
else
  fail "$ROLES_FILE is still staged after the rollback: $PREV_VERSION's operator digests it and applies nothing"
fi
if [[ -e $STACKS/user-roles ]]; then
  fail "$STACKS/user-roles exists: a stack directory $PREV_VERSION does not clean"
fi

# The operator applies again: a stack dropped only now reaches the cluster.
apply_stack canary-after
if wait_for "the release's operator applies a stack dropped after the rollback" 300 applied canary-after; then
  pass "after the rollback, $PREV_VERSION's operator applies a dropped stack"
else
  fail "after the rollback, $PREV_VERSION's operator applies nothing (digest refusals logged: $(refusals))"
  grep -rh "does not match the recorded desired generation" "$ROOT/log" /tmp/stratum.log 2>/dev/null | tail -3 >&2 || true
fi
# And prunes again: what only this build declared goes.
if wait_for "the settings ConfigMap is pruned" 300 gone -n kube-system configmap stratum-network-policy; then
  pass "after the rollback, $PREV_VERSION's operator prunes the settings ConfigMap"
else
  fail "kube-system/stratum-network-policy is still there: $PREV_VERSION's operator is not pruning"
fi
if wait_for "the CoreDNS policy is pruned" 300 gone -n kube-system "$CNP" stratum-coredns; then
  pass "after the rollback, $PREV_VERSION's operator prunes the network policies"
else
  fail "kube-system/stratum-coredns is still there: $PREV_VERSION's operator is not pruning"
fi
if wait_for "the viewer role is pruned" 300 gone clusterrole stratum:viewer; then
  pass "after the rollback, $PREV_VERSION's operator prunes the user roles"
else
  fail "ClusterRole stratum:viewer is still there: $PREV_VERSION's operator is not pruning"
fi
if wait_for "the inttest-rc RuntimeClass is pruned" 300 gone runtimeclass inttest-rc; then
  pass "after the rollback, $PREV_VERSION's operator prunes the RuntimeClasses"
else
  fail "RuntimeClass inttest-rc is still there: $PREV_VERSION's operator is not pruning"
fi

done_testing
