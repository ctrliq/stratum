// Package registry translates an RKE2/k3s-compatible /etc/stratum/registries.yaml
// into containerd's certs.d configuration so image pulls can be redirected to a
// mirror (the air-gap / sovereign-registry case).
//
// Mechanism (containerd 2.x): the deprecated in-config `registry.mirrors` /
// `registry.configs` tables were REMOVED, leaving `config_path` (certs.d) as the
// only supported path. We therefore:
//   - set `config_path = <CertsDir>` via a conf.d drop-in (containerd's default
//     config already imports /etc/containerd/conf.d/*.toml, so no surgery on the
//     generated config.toml);
//   - write one certs.d/<registry>/hosts.toml per configured registry — every
//     `mirrors` key, plus every `configs` key that carries auth or TLS on its
//     own (a configs-only host is pulled directly) — with the endpoints,
//     per-registry TLS, and — since 2.x has no config.toml auth block —
//     credentials as an `authorization` request header (Basic user:pass / Bearer
//     identity token). The registry's own auth/TLS is written as root-level
//     hosts.toml keys, applied after any mirror endpoints. A hosts.toml that
//     carries a credential is written 0600.
//
// containerd reads certs.d/*/hosts.toml LIVE per pull; only first-time
// enablement of config_path (the conf.d drop-in) needs a containerd restart.
package registry

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/version"
)

// Config is the RKE2/k3s registries.yaml schema (the subset containerd's certs.d
// can honor). Field names match RKE2 so an existing file is a drop-in.
type Config struct {
	Mirrors map[string]Mirror    `json:"mirrors"`
	Configs map[string]RegConfig `json:"configs"`

	credentialWarnings []string
}

// CredentialWarnings reports what Load left out of the file's URLs, without
// repeating it. Nil-safe.
func (c *Config) CredentialWarnings() []string {
	if c == nil {
		return nil
	}
	return c.credentialWarnings
}

// Mirror lists the endpoints to try for a registry (in order) plus optional
// regex path rewrites (see note on Rewrites in Render — unsupported by upstream
// containerd's certs.d and reported, not silently dropped).
type Mirror struct {
	Endpoint []string          `json:"endpoint"`
	Rewrite  map[string]string `json:"rewrite"`
}

// RegConfig holds the auth + TLS for a specific endpoint host (keyed by host in
// registries.yaml `configs`).
type RegConfig struct {
	Auth Auth `json:"auth"`
	TLS  TLS  `json:"tls"`
}

// Auth is registry credentials. Username/Password take precedence; Auth is a
// pre-encoded base64("user:password"); IdentityToken is a bearer token.
type Auth struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	Auth          string `json:"auth"`
	IdentityToken string `json:"identitytoken"`
}

// TLS is per-registry transport security for talking to a mirror endpoint.
type TLS struct {
	CAFile             string `json:"ca_file"`
	CertFile           string `json:"cert_file"`
	KeyFile            string `json:"key_file"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

// generatedMarker prefixes every file stratum writes so prune can distinguish
// stratum-managed certs.d/conf.d files from operator-hand-authored ones. Kept
// path-free so it is stable under test path redirection.
const generatedMarker = version.GeneratedMarker + " (source: stratum registries.yaml)\n"

// NothingConfigured is the one copy of the "nothing configured" sentence,
// shared by the CLI apply/check output and the MCP registry tools' notes. It
// names neither mirrors nor the file's presence, because a file can exist and
// still configure nothing usable.
const NothingConfigured = "no registry mirrors or credentials are configured; this node pulls from upstream registries directly"

// DefaultIsNotAFault is the one copy of the reassurance the MCP notes append to
// NothingConfigured: nothing configured is the common, healthy case.
const DefaultIsNotAFault = "That is the default and not a fault."

// confdDropin sets config_path so containerd reads certs.d. It targets the
// containerd 2.x CRI images plugin; the drop-in is merged via containerd's
// default `imports = ['/etc/containerd/conf.d/*.toml']`. A func (not a const)
// because version.CertsDir is a var (redirected in tests).
func confdDropin() string {
	return generatedMarker + "[plugins.'io.containerd.cri.v1.images'.registry]\n  config_path = '" + version.CertsDir + "'\n"
}

// Load parses registries.yaml. An absent file is the common case and returns
// (nil, nil) — callers treat nil as "nothing configured, nothing to do".
//
// Credentials written into a mirror endpoint or a registry name are left out
// of the result, so no caller can print them or write them to a world-readable
// hosts.toml. containerd never sends them: it keeps only an endpoint's scheme,
// host and path. CredentialWarnings says what was left out.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.stripCredentials()
	return &c, nil
}

// stripCredentials removes the credentials c's names and endpoints carry.
func (c *Config) stripCredentials() {
	c.Mirrors = stripKeys(c, "mirrors", c.Mirrors)
	c.Configs = stripKeys(c, "configs", c.Configs)
	for _, reg := range slices.Sorted(maps.Keys(c.Mirrors)) {
		m := c.Mirrors[reg]
		endpoints := make([]string, 0, len(m.Endpoint))
		for i, ep := range m.Endpoint {
			clean, ok := stripURL(ep)
			if !ok {
				c.warnCredentials("mirrors.%q: endpoint %d is ignored: its URL has no valid host, or an \"@\" in its path, once credentials are left out; "+
					"write it as scheme, host and port, and put credentials in the auth of its configs entry", reg, i+1)
				continue
			}
			if clean != ep {
				c.warnCredentials("mirrors.%q: the user part, query or fragment in the URL of endpoint %s is ignored, "+
					"because containerd never sends it; put credentials in configs.%q.auth", reg, clean, EndpointHost(clean))
			}
			endpoints = append(endpoints, clean)
		}
		m.Endpoint = endpoints
		c.Mirrors[reg] = m
	}
}

func (c *Config) warnCredentials(format string, args ...any) {
	c.credentialWarnings = append(c.credentialWarnings, fmt.Sprintf(format, args...))
}

// stripKeys returns entries with the credentials removed from its keys. An
// entry whose key is then taken, or cannot be read, is left out.
func stripKeys[V any](c *Config, section string, entries map[string]V) map[string]V {
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		clean, ok := stripURL(key)
		if clean == key {
			continue
		}
		entry := entries[key]
		delete(entries, key)
		if _, taken := entries[clean]; !ok || taken {
			c.warnCredentials("a %s entry is ignored: its name holds a user part, a query or a fragment; "+
				"name the registry by host and port only", section)
			continue
		}
		entries[clean] = entry
		c.warnCredentials("%s.%q: the user part, query or fragment in the name is ignored; "+
			"put credentials in configs.%q.auth", section, clean, EndpointHost(clean))
	}
	return entries
}

// stripURL returns s, a URL with or without its scheme, without user part,
// query and fragment, and otherwise as written. ok is false, and the result
// empty, when what is left has no valid host or still holds an "@": a password
// with an unescaped "/", "?" or "#" ends the host early, so part of it would
// be left. No registry path has an "@": repository names cannot hold one.
func stripURL(s string) (clean string, ok bool) {
	scheme, rest := "", s
	for _, prefix := range []string{"https://", "http://"} {
		if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			scheme, rest = s[:len(prefix)], s[len(prefix):]
			break
		}
	}
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	host, path := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	host = host[strings.LastIndexByte(host, '@')+1:]
	clean = scheme + host + path
	if clean == s && !strings.Contains(s, "@") {
		return s, true
	}
	if _, err := url.Parse("https://" + host + path); err != nil || host == "" || strings.Contains(path, "@") {
		return "", false
	}
	return clean, true
}

// authHeader renders the value for an `authorization` request header, or "" if
// the endpoint has no credentials. Basic for user/pass or a pre-encoded blob;
// Bearer for an identity token.
func authHeader(a Auth) string {
	switch {
	case a.IdentityToken != "":
		return "Bearer " + a.IdentityToken
	case a.Auth != "":
		return "Basic " + a.Auth
	case a.Username != "" || a.Password != "":
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Password))
	}
	return ""
}

// endpointHost strips the scheme (and any path) from an endpoint URL so it can
// be matched against a `configs` key, which RKE2 keys by host[:port].
// EndpointHost strips the scheme (and any path) from an endpoint URL so it can be
// matched against a `configs` key, which RKE2 keys by host[:port]. Shared by the
// renderer and `stratum registry check` so both agree on the configs lookup.
func EndpointHost(endpoint string) string {
	h := endpoint
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	return h
}

// isLoopbackHost reports whether a registries.yaml key is a concrete loopback
// host (localhost or a loopback IP, with or without port). This mirrors
// containerd's own localhost special case, which the root server line below
// exists to defeat.
func isLoopbackHost(reg string) bool {
	if h, _, err := net.SplitHostPort(reg); err == nil {
		reg = h
	}
	if reg == "localhost" {
		return true
	}
	if ip := net.ParseIP(reg); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// certsDirName maps a registries.yaml mirror key to its certs.d directory. RKE2's
// wildcard "*" (mirror all registries) is containerd's "_default" catch-all dir;
// used verbatim it would create a literal certs.d/*/ that containerd never reads.
func certsDirName(mirrorKey string) string {
	if mirrorKey == "*" {
		return "_default"
	}
	return mirrorKey
}

// WildcardCredentialsIgnored is the one copy of the operator warning for a
// configs."*" entry that carries credentials or a client certificate.
const WildcardCredentialsIgnored = `configs."*" auth and client certificate are not applied: ` +
	`the catch-all hosts.toml cannot name a server, and containerd turns TLS verification off ` +
	`for a loopback registry reached that way, so they could be sent to a local listener ` +
	`unverified; give each registry its own configs entry`

// Effective returns the part of a registry's own `configs` entry that hosts.toml
// carries, and whether anything was left out. The catch-all "*" entry keeps only
// its CA and skip_verify: its hosts.toml (_default) has no server, so containerd
// fills in whichever registry is pulled and, for a loopback one, forces
// skip_verify — credentials or a client certificate there would reach a local
// listener without verification. Every other key is returned unchanged.
func Effective(reg string, c RegConfig) (RegConfig, bool) {
	if reg != "*" {
		return c, false
	}
	dropped := authHeader(c.Auth) != "" || c.TLS.CertFile != "" || c.TLS.KeyFile != ""
	c.Auth = Auth{}
	c.TLS.CertFile, c.TLS.KeyFile = "", ""
	return c, dropped
}

// WildcardCredentialsDropped reports whether the config's configs."*" entry
// carries credentials or a client certificate that Effective leaves out, so
// every caller warns with WildcardCredentialsIgnored on the same condition.
func WildcardCredentialsDropped(c *Config) bool {
	if c == nil {
		return false
	}
	_, dropped := Effective("*", c.Configs["*"])
	return dropped
}

// Registries reports every registry the config configures: all mirror keys plus
// any `configs` key that carries auth or TLS on its own. Sorted, nil-safe. This
// is the one "what is configured" predicate: a configs-only host is pulled
// directly, so it needs a hosts.toml even without a mirror, while an entry with
// neither credentials nor TLS configures nothing containerd can use.
func Registries(c *Config) []string {
	if c == nil {
		return nil
	}
	regs := make([]string, 0, len(c.Mirrors)+len(c.Configs))
	for k := range c.Mirrors {
		regs = append(regs, k)
	}
	for k, cfg := range c.Configs {
		cfg, _ = Effective(k, cfg)
		if _, mirrored := c.Mirrors[k]; !mirrored && hasAuthOrTLS(cfg) {
			regs = append(regs, k)
		}
	}
	sort.Strings(regs)
	return regs
}

// hasAuthOrTLS reports whether a configs entry carries credentials or TLS on
// its own. Any non-zero Auth renders an authorization header, so authHeader is
// the authority for the auth half. The TLS half must match what hostsToml
// renders: `client` needs BOTH cert and key, so a lone cert_file or key_file
// would produce a marker-only hosts.toml that shadows the _default ("*")
// mirror without configuring anything.
func hasAuthOrTLS(c RegConfig) bool {
	return authHeader(c.Auth) != "" || c.TLS.CAFile != "" || c.TLS.InsecureSkipVerify || (c.TLS.CertFile != "" && c.TLS.KeyFile != "")
}

// insecureSkipVerifyWarning is the one copy of the operator warning for a
// disabled TLS verification, used for mirror endpoints and for the registry's
// own root-level entry alike.
func insecureSkipVerifyWarning(target string) string {
	return "insecure_skip_verify is set for " + target + " — TLS verification is DISABLED"
}

// hostsToml renders a certs.d hosts.toml for one registry. reg is the
// registries.yaml key and self its own `configs` entry (auth/TLS for pulling
// from the registry itself); cfgs is looked up per mirror endpoint. secret is
// true when the output embeds a credential (→ the file must be written 0600).
// warnings collects non-fatal issues (rewrite rules containerd can't honor, TLS
// verification disabled, duplicate endpoints skipped).
func hostsToml(reg string, self RegConfig, cfgs map[string]RegConfig, m Mirror) (out string, secret bool, warnings []string) {
	var b strings.Builder
	b.WriteString(generatedMarker)
	// The registry's own auth/TLS must be written BEFORE any [host.*] table:
	// TOML root keys after the first table header land inside that table, where
	// containerd would ignore them. They apply to pulls from the registry
	// itself, which containerd tries after every mirror endpoint. Blank lines
	// separate the blocks, matching the [host.*] style below.
	var root []string
	// containerd forces skip_verify on an implicit localhost host (no root
	// `server` in hosts.toml), which would drop TLS verification — and send the
	// registry's credentials — for a loopback registry configured with TLS. An
	// explicit server makes the host non-implicit, so containerd keeps the
	// configured TLS; with skip_verify already set there is nothing to protect.
	// A bare IPv6 key ("::1", or IPv4-mapped like "::ffff:127.0.0.1") must be
	// bracketed in a URL: net/url rejects an unbracketed IPv6 literal, which
	// would make containerd discard the whole hosts.toml.
	if hasAuthOrTLS(self) && !self.TLS.InsecureSkipVerify && isLoopbackHost(reg) {
		server := "https://" + reg
		if ip := net.ParseIP(reg); ip != nil && strings.Contains(reg, ":") {
			server = "https://[" + reg + "]"
		}
		root = append(root, fmt.Sprintf("server = %q\n", server))
	}
	if self.TLS.CAFile != "" {
		root = append(root, fmt.Sprintf("ca = %q\n", self.TLS.CAFile))
	}
	if self.TLS.CertFile != "" && self.TLS.KeyFile != "" {
		root = append(root, fmt.Sprintf("client = [[%q, %q]]\n", self.TLS.CertFile, self.TLS.KeyFile))
	}
	if self.TLS.InsecureSkipVerify {
		root = append(root, "skip_verify = true\n")
		warnings = append(warnings, insecureSkipVerifyWarning(reg))
	}
	if h := authHeader(self.Auth); h != "" {
		secret = true
		root = append(root, fmt.Sprintf("[header]\n  authorization = %q", h))
	}
	if len(root) > 0 {
		b.WriteString("\n")
		b.WriteString(strings.Join(root, "\n"))
		b.WriteString("\n")
	}
	seen := map[string]bool{}
	for _, ep := range m.Endpoint {
		// Dedup: two identical [host."<ep>"] tables are a TOML "table already
		// exists" error, which makes containerd reject the WHOLE hosts.toml and
		// silently drop this registry's mirroring — skip repeats instead.
		if seen[ep] {
			warnings = append(warnings, "duplicate endpoint "+ep+" ignored")
			continue
		}
		seen[ep] = true
		host := EndpointHost(ep)
		cfg := cfgs[host]
		fmt.Fprintf(&b, "\n[host.%q]\n", ep)
		b.WriteString("  capabilities = [\"pull\", \"resolve\"]\n")
		if cfg.TLS.CAFile != "" {
			fmt.Fprintf(&b, "  ca = %q\n", cfg.TLS.CAFile)
		}
		if cfg.TLS.CertFile != "" && cfg.TLS.KeyFile != "" {
			fmt.Fprintf(&b, "  client = [[%q, %q]]\n", cfg.TLS.CertFile, cfg.TLS.KeyFile)
		}
		if cfg.TLS.InsecureSkipVerify {
			b.WriteString("  skip_verify = true\n")
			warnings = append(warnings, insecureSkipVerifyWarning(ep))
		}
		if h := authHeader(cfg.Auth); h != "" {
			secret = true
			fmt.Fprintf(&b, "  [host.%q.header]\n    authorization = %q\n", ep, h)
		}
	}
	if len(m.Rewrite) > 0 {
		// Upstream containerd's certs.d has no regex path-rewrite; RKE2 implements
		// it in its own containerd. Surface it rather than silently dropping.
		warnings = append(warnings, "rewrite rules are not supported by upstream containerd certs.d and were ignored")
	}
	return b.String(), secret, warnings
}

// Result reports what Apply did, so its callers can act on it: runtime.ApplyRegistry
// restarts containerd when Changed is set and containerd is running (its Restarted
// is the restart fact a caller reports from), and runtime.EnsureConfig prints Warnings.
type Result struct {
	Configured bool     // a registries.yaml configuring mirrors or configs (auth/TLS) was present and applied
	Changed    bool     // the conf.d drop-in was created/updated (restarting containerd is the caller's decision)
	Registries []string // registries a hosts.toml was written for
	Warnings   []string
}

// Apply reads registries.yaml and writes the conf.d drop-in + certs.d hosts.toml
// files, one per configured registry (a mirror key, or a configs key with auth
// or TLS — Registries is the predicate). It prunes stratum-generated certs.d
// entries no longer in the config (so removing a mirror or registry config +
// re-applying removes its redirect) while leaving any operator-hand-authored
// certs.d dirs untouched. Absent registries.yaml is a no-op. Returns whether
// containerd needs a restart.
func Apply() (Result, error) {
	var r Result
	c, err := Load(version.RegistriesConfig)
	if err != nil {
		return r, err
	}
	if WildcardCredentialsDropped(c) {
		r.Warnings = append(r.Warnings, WildcardCredentialsIgnored)
	}
	r.Warnings = append(r.Warnings, c.CredentialWarnings()...)
	regs := Registries(c)
	if c == nil || len(regs) == 0 {
		// Nothing configured: prune any stale stratum drop-in/entries so a removed
		// registries.yaml fully reverts, then report a no-op.
		changed, err := prune(nil)
		if err != nil {
			return r, err
		}
		r.Changed = changed
		return r, nil
	}
	r.Configured = true

	if err := os.MkdirAll(version.CertsDir, 0o755); err != nil {
		return r, err
	}
	keep := map[string]bool{}
	for _, reg := range regs {
		// A configs-only reg has no Mirror entry, so hostsToml renders just the
		// registry's own auth/TLS as root-level keys (zero endpoints).
		self, _ := Effective(reg, c.Configs[reg])
		content, secret, warns := hostsToml(reg, self, c.Configs, c.Mirrors[reg])
		r.Warnings = append(r.Warnings, warns...)
		// certs.d dir name may differ from the mirror key ("*" → "_default"); prune
		// keys off the DIR name, so keep must too or it would delete what we wrote.
		dirName := certsDirName(reg)
		dir := filepath.Join(version.CertsDir, dirName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return r, err
		}
		mode := os.FileMode(0o644)
		if secret {
			mode = 0o600
		}
		hp := filepath.Join(dir, "hosts.toml")
		if err := os.WriteFile(hp, []byte(content), mode); err != nil {
			return r, err
		}
		// os.WriteFile does NOT change an existing file's mode, so a hosts.toml that
		// gains (or loses) a credential on re-apply would keep its old perms — force
		// it, since a credentialed hosts.toml must be 0600.
		if err := os.Chmod(hp, mode); err != nil {
			return r, err
		}
		keep[dirName] = true                     // prune matches on the certs.d dir name
		r.Registries = append(r.Registries, reg) // report the configured key
	}
	if _, err := prune(keep); err != nil {
		return r, err
	}

	// The conf.d drop-in enables config_path; writing/updating it needs a restart.
	changed, err := writeConfd()
	if err != nil {
		return r, err
	}
	r.Changed = changed
	return r, nil
}

// writeConfd writes the config_path drop-in idempotently, reporting whether it
// changed (an unchanged file must NOT trigger a needless containerd restart).
func writeConfd() (bool, error) {
	if err := os.MkdirAll(filepath.Dir(version.ContainerdConfD), 0o755); err != nil {
		return false, err
	}
	if b, err := os.ReadFile(version.ContainerdConfD); err == nil && string(b) == confdDropin() {
		return false, nil
	}
	if err := os.WriteFile(version.ContainerdConfD, []byte(confdDropin()), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// prune removes stratum-generated certs.d/<reg>/hosts.toml files whose registry is
// not in keep (nil keep = remove all stratum-generated ones), and the conf.d
// drop-in when keep is empty. It identifies stratum files by the generated header,
// so hand-authored certs.d entries are never touched. Returns whether the conf.d
// drop-in was removed (→ restart).
func prune(keep map[string]bool) (confdRemoved bool, err error) {
	entries, err := os.ReadDir(version.CertsDir)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	for _, e := range entries {
		if !e.IsDir() || keep[e.Name()] {
			continue
		}
		f := filepath.Join(version.CertsDir, e.Name(), "hosts.toml")
		b, rerr := os.ReadFile(f)
		if rerr != nil || !strings.HasPrefix(string(b), generatedMarker) {
			continue // absent or not ours — leave it
		}
		if err := os.Remove(f); err != nil {
			return false, err
		}
		_ = os.Remove(filepath.Join(version.CertsDir, e.Name())) // rmdir if now empty
	}
	if len(keep) == 0 {
		if b, rerr := os.ReadFile(version.ContainerdConfD); rerr == nil && strings.HasPrefix(string(b), generatedMarker) {
			if err := os.Remove(version.ContainerdConfD); err != nil {
				return false, err
			}
			confdRemoved = true
		}
	}
	return confdRemoved, nil
}
