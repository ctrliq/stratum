package operator

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/registry"

	"github.com/ctrliq/stratum/internal/version"
)

const widgetIndex = "apiVersion: v1\nentries:\n  widget:\n  - name: widget\n    version: 1.0.0\n    apiVersion: v2\n    urls: [%q]\n"

// writeRepositories stores repositories.yaml with one entry named private at
// repoURL, and its cached index listing archive.
func writeRepositories(t *testing.T, repoURL, archive string) {
	t.Helper()
	cache := filepath.Join(version.HelmCacheDir, "cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("repositories:\n- name: private\n  url: %s\n  username: reader\n  password: test-password\n", repoURL)
	if err := os.WriteFile(filepath.Join(version.HelmCacheDir, "repositories.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "private-index.yaml"), fmt.Appendf(nil, widgetIndex, archive), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFetchGuardAddresses(t *testing.T) {
	ranges := func(s string) []netip.Prefix {
		p, err := parseAllowedRanges(s)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	all := ranges("0.0.0.0/0, ::/0")
	for _, tc := range []struct {
		addr    string
		allowed []netip.Prefix
		refused bool
	}{
		{"8.8.8.8:443", nil, false},
		{"[2606:4700::1111]:443", nil, false},
		{"127.0.0.1:80", nil, true},
		{"127.0.0.1:80", all, true},
		{"[::1]:80", all, true},
		{"[::ffff:127.0.0.1]:80", all, true},
		{"0.0.0.0:80", all, true},
		{"0.0.0.5:80", all, true},
		{"[::]:80", all, true},
		{"169.254.169.254:80", all, true},
		{"[fe80::1%eth0]:80", all, true},
		{"224.0.0.1:80", all, true},
		{"10.1.2.3:443", nil, true},
		{"172.16.0.1:443", nil, true},
		{"192.168.1.1:443", nil, true},
		{"100.64.0.1:443", nil, true},
		{"[fd00::1]:443", nil, true},
		{"[::ffff:10.1.2.3]:443", nil, true},
		{"[64:ff9b::a01:203]:443", nil, true},
		{"[64:ff9b::808:808]:443", nil, false},
		{"[2002:a01:203::1]:443", nil, true},
		{"[64:ff9b:1::1]:443", nil, true},
		{"10.1.2.3:443", ranges("10.1.0.0/16"), false},
		{"[::ffff:10.1.2.3]:443", ranges("10.1.0.0/16"), false},
		{"10.2.0.1:443", ranges("10.1.0.0/16"), true},
		{"[fd00::1]:443", ranges("fd00::/64"), false},
		{"not-an-address", all, true},
	} {
		err := (&fetchGuard{allowed: tc.allowed}).control("tcp", tc.addr, nil)
		if errors.Is(err, errFetchRefused) != tc.refused || (err != nil) != tc.refused {
			t.Errorf("control(%s) with %v allowed = %v, want refused = %v", tc.addr, tc.allowed, err, tc.refused)
		}
	}
}

func TestParseFlagsHelmAllowedRanges(t *testing.T) {
	want := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("fd00::/8")}
	check := func(o Options, err error) {
		t.Helper()
		if err != nil || fmt.Sprint(o.HelmAllowedRanges) != fmt.Sprint(want) {
			t.Fatalf("HelmAllowedRanges = %v, %v; want %v", o.HelmAllowedRanges, err, want)
		}
	}
	check(ParseFlags([]string{"--helm-allowed-ranges", "10.20.3.4/16, fd00::/8"}))
	t.Setenv(helmAllowedRangesEnv, "10.20.0.0/16,fd00::/8")
	check(ParseFlags(nil))
	t.Setenv(helmAllowedRangesEnv, "10.20.0.0")
	if _, err := ParseFlags(nil); err == nil || !strings.Contains(err.Error(), helmAllowedRangesEnv) {
		t.Fatalf("a range without a prefix length = %v, want an error naming %s", err, helmAllowedRangesEnv)
	}
}

// TestGuardedFetchReachesOnlyTheRegisteredRepository: a tenant's fetch may use
// a repository the administrator registered at an internal address, but not
// one that is not registered, nor an address the registered one points to.
func TestGuardedFetchReachesOnlyTheRegisteredRepository(t *testing.T) {
	tgz := makeChartTGZ(t, "widget", "1.0.0")
	for _, tc := range []struct {
		name       string
		registered bool
		redirect   bool
		index      bool // the index itself names the other server
		wantErr    bool
	}{
		{name: "not registered", wantErr: true},
		{name: "registered", registered: true},
		{name: "registered, redirects elsewhere", registered: true, redirect: true, wantErr: true},
		{name: "registered, index points elsewhere", registered: true, index: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirectHelmCacheDir(t)
			var hits, otherHits atomic.Int32
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				otherHits.Add(1)
				_, _ = w.Write(tgz)
			}))
			t.Cleanup(other.Close)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch {
				case strings.HasSuffix(r.URL.Path, "/index.yaml") && tc.index:
					fmt.Fprintf(w, widgetIndex, other.URL+"/widget.tgz")
				case strings.HasSuffix(r.URL.Path, "/index.yaml"):
					fmt.Fprintf(w, widgetIndex, "widget.tgz")
				case tc.redirect:
					http.Redirect(w, r, other.URL+"/widget.tgz", http.StatusFound)
				default:
					_, _ = w.Write(tgz)
				}
			}))
			t.Cleanup(srv.Close)
			if tc.registered {
				writeRepositories(t, srv.URL, srv.URL+"/widget.tgz")
			}
			spec := helmSpec{chart: "widget", repo: srv.URL, version: "1.0.0", timeout: 3 * time.Second}
			_, err := loadChart(t.Context(), spec, "team-a", "widget", &fetchGuard{})
			if tc.wantErr != errors.Is(err, errFetchRefused) || (!tc.wantErr && err != nil) {
				t.Fatalf("loadChart = %v, want refused = %v", err, tc.wantErr)
			}
			if !tc.registered && hits.Load() != 0 {
				t.Error("the operator connected to an internal repository that is not registered")
			}
			if otherHits.Load() != 0 {
				t.Error("the operator connected to an internal address the repository pointed to")
			}
		})
	}
}

// TestGuardChecksTheDestinationBehindAProxy: the dialer sees only the proxy, so
// the destination has to be refused before the request reaches it.
func TestGuardChecksTheDestinationBehindAProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	(&fetchGuard{}).apply(transport, nil)
	client := &http.Client{Transport: transport}
	for _, dest := range []string{"http://169.254.169.254/", "http://10.0.0.1/", "http://localhost/", "http://name.invalid/"} {
		if resp, err := client.Get(dest); err == nil {
			resp.Body.Close()
			t.Errorf("GET %s through the proxy succeeded, want it refused", dest)
		}
	}
	if n := proxied.Load(); n != 0 {
		t.Fatalf("the proxy was sent %d requests for refused destinations", n)
	}
	resp, err := client.Get("http://8.8.8.8/")
	if err != nil {
		t.Fatalf("a public destination must go through the proxy, itself at an internal address: %v", err)
	}
	resp.Body.Close()
	if proxied.Load() != 1 {
		t.Fatal("the request did not go through the proxy")
	}
}

// TestTenantStatusHidesWhyAConnectionFailed: the reason tells which hosts and
// ports answer. The same failure in a privileged namespace is shown in full.
func TestTenantStatusHidesWhyAConnectionFailed(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close() // nothing listens there now
	for _, tc := range []struct {
		name  string
		guard *fetchGuard
	}{{"tenant", &fetchGuard{}}, {"privileged", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			redirectHelmCacheDir(t)
			if tc.guard != nil {
				// Registered, so the connection is attempted and refused by
				// the host rather than by the guard.
				writeRepositories(t, srv.URL, srv.URL+"/widget.tgz")
			}
			_, err := loadChart(t.Context(), helmSpec{chart: "widget", repo: srv.URL, timeout: 3 * time.Second}, "ns", "widget", tc.guard)
			if err == nil {
				t.Fatal("the fetch from a closed port succeeded")
			}
			msg := chartLoadFailure("ns", "widget", tc.guard, err)
			if shown := strings.Contains(msg, addr); shown != (tc.guard == nil) {
				t.Errorf("status %q shows the address = %v, want %v", msg, shown, tc.guard == nil)
			}
		})
	}
	stopped := fetchStopped{fmt.Errorf("fetch stopped (spec.timeout 3s): %w", context.DeadlineExceeded)}
	if msg := chartLoadFailure("ns", "widget", &fetchGuard{}, stopped); !strings.Contains(msg, "spec.timeout") {
		t.Errorf("status %q does not name spec.timeout", msg)
	}
	refused := &url.Error{Op: "Get", URL: "http://x.example/", Err: fmt.Errorf("10.9.8.7: %w", errFetchRefused)}
	if msg := chartLoadFailure("ns", "widget", &fetchGuard{}, refused); strings.Contains(msg, "10.9.8.7") || !strings.Contains(msg, "administrator") {
		t.Errorf("status %q must send the tenant to an administrator without the address", msg)
	}
}

// TestRepoCANeverVouchesForARegisteredRepository: spec.repoCA must not decide
// which server gets a registered repository's credentials, whichever way the
// repository was found. The test server stands in for one that holds a
// certificate from the tenant's CA.
func TestRepoCANeverVouchesForARegisteredRepository(t *testing.T) {
	tgz := makeChartTGZ(t, "widget", "1.0.0")
	for _, found := range []string{"spec.repo", "repository name", "archive URL", "archive behind another repository"} {
		t.Run(found, func(t *testing.T) {
			redirectHelmCacheDir(t)
			var hits, indexed atomic.Int32
			registered := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if strings.HasSuffix(r.URL.Path, "/index.yaml") {
					fmt.Fprintf(w, widgetIndex, "widget.tgz")
					return
				}
				_, _ = w.Write(tgz)
			}))
			t.Cleanup(registered.Close)
			archive := registered.URL + "/widget.tgz"
			writeRepositories(t, registered.URL, archive)
			ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registered.Certificate().Raw}))
			spec := helmSpec{chart: "widget", version: "1.0.0", timeout: 3 * time.Second, repoCA: ca}
			switch found {
			case "spec.repo":
				spec.repo = registered.URL
			case "repository name":
				spec.chart = "private/widget"
			case "archive URL":
				spec.chart = archive
			default:
				tenant := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					indexed.Add(1)
					fmt.Fprintf(w, widgetIndex, archive)
				}))
				t.Cleanup(tenant.Close)
				spec.repo = tenant.URL
			}
			if _, err := loadChart(t.Context(), spec, "team-a", "widget", nil); err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Errorf("loadChart = %v, want the certificate refused", err)
			}
			if hits.Load() != 0 {
				t.Error("a request reached the server only spec.repoCA vouches for")
			}
			if found == "archive behind another repository" && indexed.Load() == 0 {
				t.Error("the tenant's own repository, which spec.repoCA does cover, was not read")
			}
		})
	}
}

// TestRepoCAKeepsStoredRegistryLoginsHome is the same for oci://, where the
// administrator's credentials are registry logins stored on the host.
func TestRepoCAKeepsStoredRegistryLoginsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HELM_CONFIG_HOME", home)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	var logins atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			logins.Add(1)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="charts"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := os.MkdirAll(filepath.Join(home, "registry"), 0o700); err != nil {
		t.Fatal(err)
	}
	// cmVhZGVyOnNlY3JldA== is reader:secret.
	stored := fmt.Sprintf(`{"auths":{%q:{"auth":"cmVhZGVyOnNlY3JldA=="}}}`, host)
	if err := os.WriteFile(filepath.Join(home, "registry", "config.json"), []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		repoCA string
		want   bool
	}{{"without repoCA", "", true}, {"with repoCA", "tenant CA", false}} {
		t.Run(tc.name, func(t *testing.T) {
			logins.Store(0)
			client, err := registry.NewClient(registryClientOptions(srv.Client(), helmSpec{repoCA: tc.repoCA}, &fetchGuard{})...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Pull(host + "/charts/widget:1.0.0"); err == nil {
				t.Fatal("the pull succeeded against a registry that refuses every login")
			}
			if got := logins.Load() > 0; got != tc.want {
				t.Errorf("the stored login was sent = %v, want %v", got, tc.want)
			}
		})
	}
}
