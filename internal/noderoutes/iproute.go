package noderoutes

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// routeProtocol is the routing protocol number every route this package adds
// on Linux carries, which is how it finds its own again: the kernel keeps the
// number with the route, and iproute2 and every routing daemon leave a
// protocol they do not know alone. It is one no rt_protos file assigns.
const routeProtocol = 173

func protocolArg() string { return strconv.Itoa(routeProtocol) }

// ipRouteListArgs, ipRouteAddArgs and ipRouteDelArgs are the iproute2 command
// lines of the three table operations. add, not replace: replace would take
// over a route to the same range that someone else added.
func ipRouteListArgs() []string {
	return []string{"-4", "route", "show", "proto", protocolArg()}
}

// ipRouteToArgs lists every route to exactly dst, whoever added it and at
// whatever metric.
func ipRouteToArgs(dst netip.Prefix) []string {
	return []string{"-4", "route", "show", "exact", dst.String()}
}

func ipRouteAddArgs(r Route) []string {
	return []string{"-4", "route", "add", r.Dst.String(), "via", r.Via.String(), "proto", protocolArg()}
}

func ipRouteDelArgs(r Route) []string {
	return []string{"-4", "route", "del", r.Dst.String(), "via", r.Via.String(), "proto", protocolArg()}
}

// parseIPRoutes reads the gatewayed routes out of `ip -4 route show`: each
// line opens with the destination, a bare address for a host route, and names
// its next hop after "via". Lines of any other shape are not routes this
// package adds, and are skipped.
func parseIPRoutes(out string) []Route {
	var routes []Route
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		dst, err := netip.ParsePrefix(f[0])
		if err != nil {
			addr, aerr := netip.ParseAddr(f[0])
			if aerr != nil {
				continue
			}
			dst = netip.PrefixFrom(addr, addr.BitLen())
		}
		for i := 1; i+1 < len(f); i++ {
			if f[i] != "via" {
				continue
			}
			if via, err := netip.ParseAddr(f[i+1]); err == nil {
				routes = append(routes, Route{Dst: dst, Via: via})
			}
			break
		}
	}
	return routes
}

// ipTable is a Linux host's routing table, changed through iproute2. run runs
// ip and returns what it printed, with what it complained of in the error.
type ipTable struct {
	run func(args ...string) (string, error)
}

func (t ipTable) Owned() ([]Route, error) {
	out, err := t.run(ipRouteListArgs()...)
	if err != nil {
		return nil, err
	}
	return parseIPRoutes(out), nil
}

// Add looks for a route to the range before it adds one. The kernel keeps
// routes to one range at different metrics side by side, so the add alone
// would not fail beside someone else's route at another metric: it would add
// stratum's at the lowest, which takes the traffic from theirs.
func (t ipTable) Add(r Route) error {
	out, err := t.run(ipRouteToArgs(r.Dst)...)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" && !ownIPRoute(line) {
			return fmt.Errorf("a route to %s that stratum did not add is in the way (%s); remove it, or set "+
				"spec.network.windowsNodeRoutes: false if the network routes pod ranges itself", r.Dst, line)
		}
	}
	_, err = t.run(ipRouteAddArgs(r)...)
	if err != nil && strings.Contains(err.Error(), "File exists") {
		return fmt.Errorf("%w: a route to %s that stratum did not add is in the way; remove it, or set "+
			"spec.network.windowsNodeRoutes: false if the network routes pod ranges itself", err, r.Dst)
	}
	return err
}

// ownIPRoute reports whether a line of `ip route show` is a route of this
// package's protocol.
func ownIPRoute(line string) bool {
	f := strings.Fields(line)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "proto" && f[i+1] == protocolArg() {
			return true
		}
	}
	return false
}

func (t ipTable) Delete(r Route) error {
	_, err := t.run(ipRouteDelArgs(r)...)
	return err
}
