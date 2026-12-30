#!/usr/bin/env bash
# ske-inttest: topology=ha3
#
# A worker gets a kubelet serving certificate for its own name and address, and
# never one for the VIP or a control plane's address, whatever it writes to its
# own Node status.
#
# The cluster CA signs these certificates, and every client trusts that CA for
# the API server. A node writes its own status addresses, so an approval that
# reads only those hands any worker a certificate to pose as the API server.
. "$(dirname "$0")/harness-ha.sh"
trap finish EXIT

node_up cp1
wait_for "cp1 to start" 600 node_started cp1 || { node_log cp1; exit 1; }
wait_for "the VIP to answer" 300 api_via "$HA_VIP" cp1 || { node_log cp1; exit 1; }
pass "cp1 up"

for _ in 1 2 3 4 5 6; do
  out=$(on cp1 "/dist/stratum token create --server https://$HA_VIP:6443" 2>&1) && break
  sleep 10
done
line=$(grep -F -- '--worker' <<<"$out" | head -1 || true)
[[ -n $line ]] || { fail "token create never succeeded: $out"; done_testing; exit 1; }
read -r token cahash < <(python3 -c '
import shlex, sys
a = shlex.split(sys.stdin.read())
print(a[a.index("--token") + 1], a[a.index("--discovery-token-ca-cert-hash") + 1])
' <<<"$line") || { fail "no parseable worker join line in token output"; done_testing; exit 1; }
node_up cp2 --worker --server "https://$HA_VIP:6443" --token "$token" \
  --discovery-token-ca-cert-hash "$cahash" --node-ip "$(ip_of cp2)"
wait_for "the worker to start" 600 node_started cp2 || { node_log cp2; exit 1; }
wait_for "2 nodes Ready" 600 ready_at_least cp1 2 || { on cp1 "$K get nodes -o wide" || true; exit 1; }

# --- a normal join gets its serving certificate ---------------------------------
serving=$ROOT/pki/kubelet/kubelet-server-current.pem
has_serving() { on cp2 "openssl x509 -noout -in $serving"; }
wait_for "the worker's serving certificate" 180 has_serving || on cp1 "$K get csr" >&2 || true
san=$(on cp2 "openssl x509 -noout -ext subjectAltName -in $serving" 2>&1) || true
assert_contains "the joined worker's serving certificate names its address" "IP Address:$(ip_of cp2)" "$san"

# --- the worker, with only its kubelet's credential -----------------------------
on cp2 "cat > /tmp/api.py" <<'PY'
# METHOD URL CONTENT-TYPE, the body on stdin: prints the status code. The image has no curl.
import ssl, sys, urllib.error, urllib.request
method, url, kind = sys.argv[1:]
pki = "/var/lib/stratum/pki/"
ctx = ssl.create_default_context(cafile=pki + "ca.crt")
ctx.load_cert_chain(pki + "kubelet/kubelet-client-current.pem")
req = urllib.request.Request(url, sys.stdin.buffer.read(), {"Content-Type": kind}, method=method)
try:
    print(urllib.request.urlopen(req, context=ctx, timeout=30).status)
except urllib.error.HTTPError as e:
    print(e.code, e.read().decode())
PY
# as_worker METHOD PATH TYPE — an API request with the body on stdin; prints the status code.
as_worker() { on cp2 "python3 /tmp/api.py $1 'https://$HA_VIP:6443$2' $3"; }
# ask NAME SAN — send a serving request for SAN as the worker.
ask() {
  local req
  req=$(on cp2 "openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout /tmp/$1.key \
    -subj /O=system:nodes/CN=system:node:cp2 -addext 'subjectAltName=$2' 2>/dev/null | base64 -w0")
  as_worker POST /apis/certificates.k8s.io/v1/certificatesigningrequests application/json <<JSON
{"apiVersion":"certificates.k8s.io/v1","kind":"CertificateSigningRequest","metadata":{"name":"$1"},
 "spec":{"signerName":"kubernetes.io/kubelet-serving","usages":["digital signature","server auth"],"request":"$req"}}
JSON
}
condition() { on cp1 "$K get csr $1 -o jsonpath='{.status.conditions[*].type}'"; }
message() { on cp1 "$K get csr $1 -o jsonpath='{.status.conditions[*].message}'"; }
decided() { [[ -n $(condition "$1") ]]; }
issued() { [[ -n $(on cp1 "$K get csr $1 -o jsonpath='{.status.certificate}'") ]]; }

# The kubelet writes its own list back within its status period, so each
# request follows the patch it relies on.
patch="{\"status\":{\"addresses\":[{\"type\":\"InternalIP\",\"address\":\"$(ip_of cp2)\"},{\"type\":\"InternalIP\",\"address\":\"$HA_VIP\"},{\"type\":\"InternalIP\",\"address\":\"$(ip_of cp1)\"},{\"type\":\"Hostname\",\"address\":\"cp2\"}]}}"
lie() { assert_eq "the worker can write addresses to its own Node status" 200 "$(as_worker PATCH /api/v1/nodes/cp2/status application/merge-patch+json <<<"$patch")"; }

refused() {  # request, what it asks for, text the refusal carries
  wait_for "a decision on $1" 120 decided "$1" || true
  assert_eq "a request for $2 is denied" Denied "$(condition "$1")"
  assert_contains "…and the refusal says why" "$3" "$(message "$1")"
  if issued "$1"; then fail "a certificate was issued for $2"; else pass "no certificate was issued for $2"; fi
}

lie
assert_eq "the worker can ask for the VIP and a control plane's address" 201 "$(ask steal-vip "IP:$HA_VIP,IP:$(ip_of cp1)")"
refused steal-vip "the VIP and a control plane's address" "VIP"
lie
assert_eq "the worker can ask for a control plane's address" 201 "$(ask steal-cp "IP:$(ip_of cp1)")"
refused steal-cp "a control plane's address" "recorded for node cp1"
assert_eq "the worker can ask for an API server name" 201 "$(ask steal-name "DNS:kubernetes")"
refused steal-name "the name kubernetes" "is not the node's name"

# --- the same credential, for what is its own -----------------------------------
# An approval here shows the refusals above were about the names asked for.
assert_eq "the worker can ask for its own name and address" 201 "$(ask own "DNS:cp2,IP:$(ip_of cp2)")"
wait_for "the worker's own request to be signed" 180 issued own || true
assert_contains "the worker's own request is approved" "Approved" "$(condition own)"

done_testing
