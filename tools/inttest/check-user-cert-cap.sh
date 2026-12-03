#!/usr/bin/env bash
# The apiserver signs a user client certificate for at most the cluster maximum, whatever the request asks.
. "$(dirname "$0")/harness.sh"

start_cluster
trap finish EXIT

THIRTY_DAYS=2592000
SLACK=600

# submit_user_csr signer [expirationSeconds]; prints the CSR's name, or fails if it was not created.
# The apiserver picks the name: callers run it in a subshell, so a counter would repeat.
submit_user_csr() {
  local key req name expiry="" rc=0
  key=$(mktemp); req=$(mktemp)
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout "$key" \
    -subj "/O=inttest/CN=inttest-user" -out "$req" 2>/dev/null
  [[ -n ${2:-} ]] && expiry="  expirationSeconds: $2"
  name=$($K create -o jsonpath='{.metadata.name}' -f - <<YAML
apiVersion: certificates.k8s.io/v1
kind: CertificateSigningRequest
metadata:
  generateName: inttest-user-
spec:
  signerName: $1
  usages: [digital signature, client auth]
$expiry
  request: $(base64 -w0 <"$req")
YAML
) || rc=$?
  rm -f "$key" "$req"
  [[ $rc -eq 0 ]] && echo "$name"
}
spec_seconds() { $K get csr "$1" -o jsonpath='{.spec.expirationSeconds}'; }
clamped_to() {  # want; succeeds once a request without a lifetime is admitted with want
  local name
  name=$(submit_user_csr kubernetes.io/kube-apiserver-client) || return 1
  [[ $(spec_seconds "$name") == "$1" ]]
}
signed() { [[ -n $($K get csr "$1" -o jsonpath='{.status.certificate}') ]]; }
# lives_for name seconds: the signed certificate expires within seconds+SLACK and not within seconds-SLACK.
lives_for() {
  local cert
  cert=$(mktemp)
  $K certificate approve "$1" >/dev/null
  wait_for "$1 to be signed" 60 signed "$1" || { rm -f "$cert"; return 1; }
  $K get csr "$1" -o jsonpath='{.status.certificate}' | base64 -d >"$cert"
  ! openssl x509 -in "$cert" -noout -checkend $(($2 + SLACK)) >/dev/null &&
    openssl x509 -in "$cert" -noout -checkend $(($2 - SLACK)) >/dev/null
  local rc=$?
  rm -f "$cert"
  return $rc
}

if wait_for "the user certificate cap to take effect" 180 clamped_to "$THIRTY_DAYS"; then
  pass "a request without a lifetime is admitted with $THIRTY_DAYS seconds"
else
  fail "a request without a lifetime was never capped"
  done_testing; exit 1
fi

name=$(submit_user_csr kubernetes.io/kube-apiserver-client)
if lives_for "$name" "$THIRTY_DAYS"; then pass "its certificate lives 30 days"; else fail "its certificate does not live 30 days"; fi

name=$(submit_user_csr kubernetes.io/kube-apiserver-client 315360000)
assert_eq "a request for 10 years is admitted with 30 days" "$THIRTY_DAYS" "$(spec_seconds "$name")"
if lives_for "$name" "$THIRTY_DAYS"; then pass "its certificate lives 30 days"; else fail "its certificate does not live 30 days"; fi

name=$(submit_user_csr kubernetes.io/kube-apiserver-client 3600)
assert_eq "a request for an hour keeps its hour" "3600" "$(spec_seconds "$name")"

name=$(submit_user_csr kubernetes.io/kube-apiserver-client-kubelet)
assert_eq "a kubelet request is not given a lifetime" "" "$(spec_seconds "$name")"

$K -n kube-system patch configmap stratum-user-certificates --type merge -p '{"data":{"maxExpirationSeconds":"7200"}}' >/dev/null
if wait_for "the new maximum to take effect" 150 clamped_to 7200; then
  pass "raising or lowering the ConfigMap's maximum changes the cap"
else
  fail "the ConfigMap's maximum was not applied"
fi
name=$(submit_user_csr kubernetes.io/kube-apiserver-client)
if lives_for "$name" 7200; then pass "its certificate lives 2 hours"; else fail "its certificate does not live 2 hours"; fi

done_testing
