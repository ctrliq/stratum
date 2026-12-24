package operator

// fetchguard.go: which addresses a chart fetch may connect to.
//
// The operator fetches charts from the control-plane host's network, which
// reaches services a tenant cannot: the host's loopback, a cloud's metadata
// service, the private network. A HelmChart outside a privileged namespace is
// a tenant's, and the tenant picks the repository, what its index points at
// and where it redirects, so its connections are checked by address after the
// name is resolved. One in a privileged namespace installs as the operator, so
// its author already holds more than the check would protect.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	repo "helm.sh/helm/v4/pkg/repo/v1"
)

var errFetchRefused = errors.New("address not allowed for a chart fetch")

var (
	// neverFetched are refused whatever the administrator allows, beside what
	// netip classifies as loopback, link-local or multicast. Linux treats
	// 0.0.0.0 as the host itself.
	neverFetched = netip.MustParsePrefix("0.0.0.0/8")

	// privateRanges are refused unless allowed, beside netip's IsPrivate:
	// carrier-grade NAT space, which clouds and overlays use internally, and
	// the prefix for a network's own IPv4 translation.
	privateRanges = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
	}

	// These IPv6 ranges carry an IPv4 address that a gateway connects to.
	nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour   = netip.MustParsePrefix("2002::/16")
)

// fetchGuard refuses connections to internal addresses, except private ones
// within allowed.
type fetchGuard struct {
	allowed []netip.Prefix
}

// fetchGuard returns the guard for a HelmChart in ns, nil in a privileged
// namespace.
func (pol helmPolicy) fetchGuard(ns string) *fetchGuard {
	if !impersonationRequired(ns, pol.privilegedNamespaces) {
		return nil
	}
	return &fetchGuard{allowed: pol.fetchAllowed}
}

// parseAllowedRanges parses a comma-separated list of CIDR ranges.
func parseAllowedRanges(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range splitNamespaces(s) {
		p, err := netip.ParsePrefix(item)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address range such as 10.20.0.0/16", item)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// check returns errFetchRefused when addr is one the fetch may not reach.
func (g *fetchGuard) check(addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")
	if b := addr.As16(); nat64Prefix.Contains(addr) {
		return g.check(netip.AddrFrom4([4]byte(b[12:16])))
	} else if sixToFour.Contains(addr) {
		return g.check(netip.AddrFrom4([4]byte(b[2:6])))
	}
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || neverFetched.Contains(addr) {
		return fmt.Errorf("%s: %w", addr, errFetchRefused)
	}
	contains := func(p netip.Prefix) bool { return p.Contains(addr) }
	private := addr.IsPrivate()
	for _, p := range privateRanges {
		private = private || contains(p)
	}
	if !private {
		return nil
	}
	for _, p := range g.allowed {
		if contains(p) {
			return nil
		}
	}
	return fmt.Errorf("%s: %w", addr, errFetchRefused)
}

// control is a net.Dialer.Control: it sees every address a name resolved to,
// just before the connection, so an answer cannot change in between.
func (g *fetchGuard) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%s: %w", address, errFetchRefused)
	}
	return g.check(ap.Addr())
}

// apply puts the guard on transport. Two destinations are the administrator's
// choice and stay reachable at any address: the registered repository the
// fetch uses, at its own host and port only, and the proxy in the operator's
// environment.
func (g *fetchGuard) apply(transport *http.Transport, entry *repo.Entry) {
	var trusted sync.Map // host:port as the transport dials it, lowercased
	if entry != nil {
		if u, err := url.Parse(entry.URL); err == nil {
			trusted.Store(dialAddress(u), true)
		}
	}
	open := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	guarded := &net.Dialer{Timeout: open.Timeout, KeepAlive: open.KeepAlive, Control: g.control}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if _, ok := trusted.Load(strings.ToLower(addr)); ok {
			return open.DialContext(ctx, network, addr)
		}
		return guarded.DialContext(ctx, network, addr)
	}
	pick := transport.Proxy
	if pick == nil {
		return
	}
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, err := pick(req)
		if proxy == nil || err != nil {
			return proxy, err
		}
		// Through a proxy the dialer sees only the proxy's address, so the
		// destination is checked here.
		if _, ok := trusted.Load(dialAddress(req.URL)); !ok {
			if err := g.checkHost(req.Context(), req.URL.Hostname()); err != nil {
				return nil, err
			}
		}
		trusted.Store(dialAddress(proxy), true)
		return proxy, nil
	}
}

// checkHost checks every address host has. A name that does not resolve here
// is refused: the proxy might resolve it to an internal address.
func (g *fetchGuard) checkHost(ctx context.Context, host string) error {
	if addr, err := netip.ParseAddr(host); err == nil {
		return g.check(addr)
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("resolve %s to check it before using the proxy: %w", host, err)
	}
	for _, addr := range addrs {
		if err := g.check(addr); err != nil {
			return err
		}
	}
	return nil
}

// dialAddress is the lowercased host:port net/http dials for u.
func dialAddress(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}[strings.ToLower(u.Scheme)]
	}
	return strings.ToLower(net.JoinHostPort(u.Hostname(), port))
}

// fetchStopped is loadChart's error for a fetch that ran into spec.timeout. Its
// text names no address, unlike a connection's own timeout.
type fetchStopped struct{ error }

func (e fetchStopped) Unwrap() error { return e.error }

// chartLoadFailure is the status text for a chart that did not load. For a
// guarded fetch it leaves out why a connection failed, which would tell a
// tenant which hosts and ports answer; the operator's log has the reason.
func chartLoadFailure(ns, name string, guard *fetchGuard, err error) string {
	if guard == nil {
		return err.Error()
	}
	var msg string
	var urlErr *url.Error
	var netErr net.Error
	switch {
	case errors.As(err, &fetchStopped{}):
		return err.Error()
	case errors.Is(err, errFetchRefused):
		msg = "the chart's repository, or an address it points to, is internal (loopback, link-local or private), and HelmCharts in this namespace may not be fetched from there; an administrator can allow a private range"
	case errors.As(err, &urlErr) && urlErr.Op != "parse", errors.As(err, &netErr):
		msg = "could not connect to the chart's repository, or to an address it points to; check spec.repo, spec.chart and spec.repoCA, or ask an administrator for the reason in the operator's log"
	default:
		return err.Error()
	}
	log.Printf("helmchart %s/%s: load chart: %v", ns, name, err)
	return msg
}
