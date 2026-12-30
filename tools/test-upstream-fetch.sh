#!/usr/bin/env bash
# Asserts tools/upstream_sources.py rides out a 5xx or a dropped connection, and
# that tools/gen-fences.sh --check tells an upstream outage (exit 3) apart from
# fence drift (exit 1).
#
# Hermetic: the real gen-fences.sh runs in a scratch tree, and a sitecustomize
# module points its requests at a local python3 stub (and skips the retry
# waits). The versions are made up, which keeps this file off
# lint-versions.sh's radar.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d)
stub=""
trap '[[ -z $stub ]] || kill "$stub" 2>/dev/null; rm -rf "$WORK"' EXIT
fail=0

mkdir -p "$WORK/shim" "$WORK/tree/tools" "$WORK/tree/build"
cp tools/gen-fences.sh tools/upstream_sources.py "$WORK/tree/tools/"
echo 9.1 > "$WORK/tree/build/branches.txt"
: > "$WORK/tree/build/versions.mk"  # read for etcd_security_floor; none here
cat > "$WORK/tree/renovate.json5" <<'EOT'
{
  // BEGIN GENERATED baseBranchPatterns
  // END GENERATED baseBranchPatterns
  packageRules: [
    // BEGIN GENERATED FENCES
    // END GENERATED FENCES
  ],
}
EOT

cat > "$WORK/shim/sitecustomize.py" <<'EOF_SHIM'
import os, time, urllib.request
_urlopen = urllib.request.urlopen
def urlopen(req, *args, **kwargs):
    # A new request: fetch() retries with the original one.
    url = os.environ["STUB_BASE"] + "/" + req.full_url.split("://", 1)[1]
    return _urlopen(urllib.request.Request(url, headers=dict(req.header_items())),
                    *args, **kwargs)
urllib.request.urlopen = urlopen
time.sleep = lambda seconds: None
EOF_SHIM

# $WORK/fault holds "<503|404|drop> <times> <path substring>": the first <times>
# requests for a matching path get that answer. $WORK/hits logs every request.
python3 - "$WORK" <<'EOF_STUB' &
import http.server, os, sys
work = sys.argv[1]
RAW = "/raw.githubusercontent.com"
ROUTES = {
    "/dl.k8s.io/release/stable-9.1.txt": "v9.1.2\n",
    RAW + "/kubernetes/kubernetes/v9.1.2/cmd/kubeadm/app/constants/constants.go":
        'DefaultEtcdVersion = "7.6.5-0"\nCoreDNSVersion = "v6.5.4"\nPauseVersion = "5.4"\n',
    RAW + "/kubernetes/kubernetes/v9.1.2/.go-version": "8.3.4\n",
    RAW + "/containerd/containerd/main/RELEASES.md": "| 9.1 | 4.3.0+ |\n",
    "/api.github.com/repos/cilium/cilium/tags?per_page=100":
        '[{"name": "v3.2.0"}, {"name": "v3.1.0"}]',
    # v3.2 has no compatibility table: a real 404 that the caller probes past.
    RAW + "/cilium/cilium/v3.1/Documentation/network/kubernetes/compatibility.rst": "9.1\n",
}
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(work + "/hits", "a+") as f:
            f.seek(0)
            before = f.read().splitlines().count(self.path)
            f.write(self.path + "\n")
        kind, times, match = open(work + "/fault").read().split()
        body = ROUTES.get(self.path)
        status = 404 if body is None else 200
        if match in self.path and before < int(times):
            if kind == "drop":
                return  # closed without a response
            status, body = int(kind), None
        data = (body or "").encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def log_message(self, *args):
        pass
srv = http.server.HTTPServer(("127.0.0.1", 0), H)
# Written then renamed, so the shell never reads a half-written port.
open(work + "/port.tmp", "w").write(str(srv.server_port))
os.rename(work + "/port.tmp", work + "/port")
srv.serve_forever()
EOF_STUB
stub=$!
disown  # killed on exit; no "Terminated" job notice in the output
for _ in $(seq 50); do [[ -s $WORK/port ]] && break; sleep 0.1; done
[[ -s $WORK/port ]] || { echo "test-upstream-fetch: stub server did not start" >&2; exit 1; }
STUB_BASE="http://127.0.0.1:$(cat "$WORK/port")"
export STUB_BASE PYTHONPATH="$WORK/shim" no_proxy=127.0.0.1

fault() { echo "$*" > "$WORK/fault"; : > "$WORK/hits"; }

# description, want_exit, text the output must contain, [requests for the faulted path]
expect() {
  local what=$1 want=$2 needle=$3 tries=${4:-} got=0 seen match
  "$WORK/tree/tools/gen-fences.sh" --check >"$WORK/out" 2>&1 || got=$?
  read -r _ _ match < "$WORK/fault"
  seen=$(grep -cF -- "$match" "$WORK/hits" || true)
  if [[ $got -ne $want ]] || ! grep -qF -- "$needle" "$WORK/out" ||
      { [[ -n $tries ]] && [[ $seen -ne $tries ]]; }; then
    printf '  FAIL  %s: want exit %s, "%s", %s requests; got exit %s, %s requests\n' \
      "$what" "$want" "$needle" "${tries:-any}" "$got" "$seen" >&2
    sed 's/^/        /' "$WORK/out" >&2
    fail=1
  else
    printf '  ok    %s\n' "$what"
  fi
}

fault 503 0 none
"$WORK/tree/tools/gen-fences.sh" --write >"$WORK/out" 2>&1 ||
  { cat "$WORK/out" >&2; echo "test-upstream-fetch: cannot build the fixture fences" >&2; exit 1; }
cp "$WORK/tree/renovate.json5" "$WORK/good.json5"

expect "a healthy upstream passes"            0 "gen-fences: ok"
fault 503 1 compatibility.rst
# Both Cilium tables fail once: v3.2 then gives its 404, v3.1 its table.
expect "a 503 then an answer passes"          0 "gen-fences: ok" 4
fault drop 1 .go-version
expect "a dropped connection is retried"      0 "gen-fences: ok" 2
fault 503 99 .go-version
expect "a persistent 503 is inconclusive"     3 "INCONCLUSIVE" 4
rc=0
"$WORK/tree/tools/gen-fences.sh" --write >"$WORK/out" 2>&1 || rc=$?
if [[ $rc -eq 3 ]] && cmp -s "$WORK/good.json5" "$WORK/tree/renovate.json5"; then
  echo "  ok    an outage leaves --write's config alone"
else
  echo "  FAIL  --write during an outage: exit $rc, or the config changed" >&2
  fail=1
fi
fault 404 99 .go-version
expect "a 404 still fails, without retries"   1 "no .go-version" 1

fault 503 0 none
STUB_BASE=http://127.0.0.1:1 expect "an unreachable upstream is inconclusive" 3 "INCONCLUSIVE"

echo '9.1 # maintenance' > "$WORK/tree/build/branches.txt"
expect "a malformed branches.txt line fails"  1 "InvalidURL"
echo 9.1 > "$WORK/tree/build/branches.txt"

sed 's/<=4\.3/<=4.2/' "$WORK/good.json5" > "$WORK/tree/renovate.json5"
expect "fence drift still fails"              1 "gen-fences: FAILED"
fault 503 1 .go-version
expect "drift behind a 503 still fails"       1 "gen-fences: FAILED" 2

if [[ $fail -ne 0 ]]; then
  echo "test-upstream-fetch: FAILED" >&2
  exit 1
fi
echo "test-upstream-fetch: ok"
