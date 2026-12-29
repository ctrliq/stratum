#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A join token takes the node name of a control plane that has not joined yet.
#
# The token's holder gets a kubelet client certificate for an unused name, as
# any new worker does. A control plane must then not join under that name, and
# the holder must not get a kubelet serving certificate for the API server's
# names, not even once a Node of that name carries the control-plane label.
# Once the name is freed the same join command works, and a join token can no
# longer take the name.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

ha_seed_up || exit 1

W=/tmp/squat
in_log() { local log; log=$(on cp2 "cat /tmp/stratum.log" 2>/dev/null) || return 1; [[ $log == *"$1"* ]]; }
join_gone() { on cp2 "! pgrep -f '/dist/stratum u[p]' >/dev/null"; }
operator_log() { on cp1 "cat $ROOT/log/operator.log"; }
operator_says() { local log; log=$(operator_log 2>/dev/null) || return 1; [[ $log == *"$1"* ]]; }
decision() { on cp1 "$K get csr $1 -o jsonpath='{.status.conditions[*].type}'"; }
approved() { [[ $(decision "$1") == *Approved* ]]; }

out=$(on cp1 "/dist/stratum token create --server https://$HA_VIP:6443" 2>&1) || { fail "token create: $out"; done_testing; exit 1; }
TOKEN=$(grep -oE '[a-z0-9]{6}\.[a-z0-9]{16}' <<<"$out" | head -1 || true)
[[ -n $TOKEN ]] || { fail "no token in: $out"; done_testing; exit 1; }

# as_token and as_cp2 use only what a token's holder has.
on cp1 "mkdir -p $W && umask 077 && cat > $W/token" <<<"$TOKEN"
as_token() { on cp1 "$ROOT/bin/kubectl --kubeconfig /dev/null --server https://$HA_VIP:6443 --certificate-authority $ROOT/pki/ca.crt --token \$(cat $W/token) $*"; }
as_cp2() { on cp1 "$ROOT/bin/kubectl --kubeconfig /dev/null --server https://$HA_VIP:6443 --certificate-authority $ROOT/pki/ca.crt --client-certificate $W/cp2.crt --client-key $W/cp2.key $*"; }
# request NAME SIGNER USAGE FILE — a CSR object for the request in $W/FILE.
request() {
  printf '{"apiVersion":"certificates.k8s.io/v1","kind":"CertificateSigningRequest","metadata":{"name":"%s"},"spec":{"signerName":"kubernetes.io/%s","usages":["digital signature","%s"],"request":"%s"}}' \
    "$1" "$2" "$3" "$(on cp1 "base64 -w0 $W/$4")"
}

# --- the token takes the name ---------------------------------------------------
on cp1 "openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout $W/cp2.key -subj /O=system:nodes/CN=system:node:cp2 -out $W/client.csr" 2>/dev/null
request squat-cp2 kube-apiserver-client-kubelet "client auth" client.csr | as_token create -f - || { fail "the token could not request a certificate"; done_testing; exit 1; }
wait_for "the token's request to be approved" 120 approved squat-cp2 || { fail "the token's request for an unused name was not approved"; done_testing; exit 1; }
has_cert() { on cp1 "$K get csr squat-cp2 -o jsonpath='{.status.certificate}' | base64 -d > $W/cp2.crt && test -s $W/cp2.crt"; }
wait_for "the certificate to be issued" 60 has_cert || { fail "no certificate for the approved request"; done_testing; exit 1; }
pass "a join token has a certificate for cp2, which has not joined"

# --- the control plane does not join under it -----------------------------------
ha_join_start cp2
if wait_for "cp2's join to refuse" 600 in_log "a client certificate issued to a join token holds this node's name"; then
  pass "cp2's join refuses the name"
else
  fail "cp2's join did not refuse the name"; node_log cp2; done_testing; exit 1
fi
wait_for "cp2's join to exit" 60 join_gone || fail "cp2's refused join is still running"
if in_log "stratum kubectl delete csr squat-cp2 --ignore-not-found"; then pass "the refusal says how to free the name"
else fail "the refusal does not say how to free the name"; node_log cp2
fi
if ! members=$(on cp1 "/dist/stratum etcdctl member list" 2>&1); then fail "could not read cp1's member list: $members"
elif [[ $members == *"$(ip_of cp2)"* ]]; then fail "cp1's etcd lists cp2: $members"
else pass "the refused join added nothing to etcd"
fi

# --- no serving certificate for the API server's names --------------------------
# The label stands in for a control plane that joined under the name before its
# join checked for a token.
printf '{"apiVersion":"v1","kind":"Node","metadata":{"name":"cp2","labels":{"kubernetes.io/hostname":"cp2"}},"status":{"addresses":[{"type":"Hostname","address":"cp2"},{"type":"InternalDNS","address":"kubernetes"},{"type":"InternalIP","address":"%s"}]}}' "$HA_VIP" | as_cp2 create -f - >/dev/null ||
  { fail "the certificate cannot register its Node"; done_testing; exit 1; }
on cp1 "openssl req -new -key $W/cp2.key -subj /O=system:nodes/CN=system:node:cp2 -addext subjectAltName=DNS:kubernetes,IP:$HA_VIP -out $W/serving.csr" 2>/dev/null
request serving-worker kubelet-serving "server auth" serving.csr | as_cp2 create -f - >/dev/null || { fail "could not request a serving certificate"; done_testing; exit 1; }
wait_for "the operator to look at the request" 120 operator_says "kubelet-serving CSR serving-worker pending: SAN kubernetes is one the API server answers on" ||
  fail "the operator did not leave the request pending: $(decision serving-worker)"
on cp1 "$K label node cp2 stratum.ciq.com/control-plane=true" >/dev/null
request serving-cp kubelet-serving "server auth" serving.csr | as_cp2 create -f - >/dev/null || { fail "could not request a serving certificate"; done_testing; exit 1; }
wait_for "the operator to look at the labelled node's request" 120 operator_says "kubelet-serving CSR serving-cp pending: node cp2 is a control plane, but a client certificate issued to a join token holds its name" ||
  fail "the operator did not leave the labelled node's request pending: $(decision serving-cp)"
wait_for "the operator's warning" 60 operator_says "WARN: node cp2 is a control plane, but a client certificate issued to a join token holds its name" ||
  fail "the operator does not warn of the name a token holds"
assert_eq "no serving certificate for the API server's names, without the label" "" "$(decision serving-worker)"
assert_eq "no serving certificate for the API server's names, with the label" "" "$(decision serving-cp)"

# --- the name is freed ----------------------------------------------------------
claim=$(on cp1 "$K -n kube-system get configmaps -l stratum.ciq.com/node-client-claim=true -o jsonpath='{.items[?(@.data.nodeName==\"cp2\")].metadata.name}'")
[[ -n $claim ]] || { fail "no claim on cp2"; done_testing; exit 1; }
on cp1 "$K delete node cp2 && $K delete csr squat-cp2 serving-worker serving-cp && $K -n kube-system delete configmap $claim" >/dev/null || { fail "could not free the name"; done_testing; exit 1; }
if ha_join cp2 && wait_for "etcd to reach 2 started voters" 300 etcd_at_least cp1 2; then
  pass "the same join command joins cp2 once the name is free"
else
  fail "cp2 did not join under the freed name"; node_log cp2; done_testing; exit 1
fi
assert_eq "cp2's join holds its name" "node/control-plane-join" "$(on cp1 "$K -n kube-system get configmap $claim -o jsonpath='{.data.csrUID}'")"

on cp1 "openssl req -new -key $W/cp2.key -subj /O=system:nodes/CN=system:node:cp2 -out $W/late.csr" 2>/dev/null
request late-cp2 kube-apiserver-client-kubelet "client auth" late.csr | as_token create -f - >/dev/null || { fail "the token could not request a certificate"; done_testing; exit 1; }
looked_at() { [[ -n $(on cp1 "$K get csr late-cp2 -o jsonpath='{.metadata.annotations.stratum\.ciq\.com/node-client-pending}'") ]]; }
wait_for "the operator to look at the late request" 120 looked_at || fail "the operator never looked at the late request"
assert_eq "a join token cannot take a joined control plane's name" "" "$(decision late-cp2)"

done_testing
