// Package noderoutes keeps the host routes a cluster with Windows workers
// needs. Cilium does not run on Windows, so nothing programs a path to a
// Windows node's pod range: every Linux node keeps a route to it through the
// Windows node's address, and a Windows node keeps one to every other node's
// pod range. Each node reconciles its own routing table from the cluster's
// Nodes, read with the kubelet's credential, and touches no route it did not
// add.
//
// Routes are IPv4 only: a Windows node's pod network is.
package noderoutes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"time"
)

// Route is a host route to a node's pod range through that node's address.
type Route struct {
	Dst netip.Prefix `json:"dst"`
	Via netip.Addr   `json:"via"`
}

func (r Route) String() string { return fmt.Sprintf("%s via %s", r.Dst, r.Via) }

// Node is what a route is derived from: a Node's name, its pod ranges and its
// InternalIP addresses, as the API gives them.
type Node struct {
	Name        string
	PodCIDRs    []string
	InternalIPs []string
}

// route is the route to n's pod range: its first IPv4 pod range through its
// first IPv4 address. A node that lacks either, as one the controller manager
// has not given a range yet, has none.
func route(n Node) (Route, bool) {
	var r Route
	for _, c := range n.PodCIDRs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
			r.Dst = p.Masked()
			break
		}
	}
	for _, a := range n.InternalIPs {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() {
			r.Via = ip
			break
		}
	}
	return r, r.Dst.IsValid() && r.Via.IsValid()
}

// Routes are the routes to the pod ranges of nodes, leaving out the node named
// self, sorted by range. Two nodes never share a range; were they to, the
// first by name keeps the route, so the result does not flap.
func Routes(nodes []Node, self string) []Route {
	nodes = slices.Clone(nodes)
	slices.SortFunc(nodes, func(a, b Node) int { return cmp.Compare(a.Name, b.Name) })
	seen := map[netip.Prefix]bool{}
	var out []Route
	for _, n := range nodes {
		r, ok := route(n)
		if !ok || n.Name == self || seen[r.Dst] {
			continue
		}
		seen[r.Dst] = true
		out = append(out, r)
	}
	slices.SortFunc(out, compareRoutes)
	return out
}

func compareRoutes(a, b Route) int {
	return cmp.Or(a.Dst.Addr().Compare(b.Dst.Addr()), cmp.Compare(a.Dst.Bits(), b.Dst.Bits()), a.Via.Compare(b.Via))
}

// Table is a host's routing table, as far as the reconciler may change it.
type Table interface {
	// Owned lists the routes in the table that this package added.
	Owned() ([]Route, error)
	// Add adds a route and marks it as this package's. It fails, changing
	// nothing, when a route it did not add already leads to the range.
	Add(Route) error
	// Delete removes a route Owned listed.
	Delete(Route) error
}

// diff is what turns have into want: the routes to remove and the routes to
// add. A route whose next hop changed is both removed and added.
func diff(have, want []Route) (remove, add []Route) {
	for _, r := range have {
		if !slices.Contains(want, r) {
			remove = append(remove, r)
		}
	}
	for _, r := range want {
		if !slices.Contains(have, r) {
			add = append(add, r)
		}
	}
	return remove, add
}

// Sync makes the routes t owns equal to want, removing before adding so a
// changed next hop never meets its old route, and returns what it changed. It
// goes on past a route that fails and returns every failure.
func Sync(t Table, want []Route) (removed, added []Route, err error) {
	have, err := t.Owned()
	if err != nil {
		return nil, nil, fmt.Errorf("list the routes stratum added: %w", err)
	}
	remove, add := diff(have, want)
	var errs []error
	for _, r := range remove {
		if err := t.Delete(r); err != nil {
			errs = append(errs, fmt.Errorf("remove the route %s: %w", r, err))
			continue
		}
		removed = append(removed, r)
	}
	for _, r := range add {
		if err := t.Add(r); err != nil {
			errs = append(errs, fmt.Errorf("add the route %s: %w", r, err))
			continue
		}
		added = append(added, r)
	}
	return removed, added, errors.Join(errs...)
}

// Source is where the reconciler reads the cluster from.
type Source interface {
	// Nodes lists the Nodes that match the label selector.
	Nodes(ctx context.Context, selector string) ([]Node, error)
	// Enabled reports the cluster's spec.network.windowsNodeRoutes.
	Enabled(ctx context.Context) (bool, error)
}

// Reconciler keeps one host's routes to other nodes' pod ranges.
type Reconciler struct {
	// Self is this node's name, which gets no route.
	Self string
	// Selector picks the nodes to route to; empty is every node.
	Selector string
	Source   Source
	Table    Table
	// Interval is how often the Nodes are read.
	Interval time.Duration
	Out      io.Writer

	// settled is set once the table is known to hold no route of this
	// package's while none is wanted: until a node to route to appears, a
	// pass then reads the Nodes and nothing else.
	settled bool
	lastErr string
}

// Run reconciles until ctx ends.
func (r *Reconciler) Run(ctx context.Context) {
	tick := time.NewTicker(r.Interval)
	defer tick.Stop()
	for {
		r.report(r.pass(ctx))
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pass reconciles once. A cluster setting it cannot read changes nothing:
// routes are neither added on a fabric that may route pod ranges itself nor
// taken from under running pods.
func (r *Reconciler) pass(ctx context.Context) error {
	nodes, err := r.Source.Nodes(ctx, r.Selector)
	if errors.Is(err, ErrNoCredential) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the cluster's nodes: %w", err)
	}
	want := Routes(nodes, r.Self)
	if len(want) == 0 && r.settled {
		return nil
	}
	if len(want) > 0 {
		on, err := r.Source.Enabled(ctx)
		if err != nil {
			return fmt.Errorf("read spec.network.windowsNodeRoutes from the cluster: %w", err)
		}
		if !on {
			want = nil
		}
	}
	removed, added, err := Sync(r.Table, want)
	for _, rt := range removed {
		fmt.Fprintf(r.Out, "stratum: node routes: removed %s\n", rt)
	}
	for _, rt := range added {
		fmt.Fprintf(r.Out, "stratum: node routes: added %s\n", rt)
	}
	r.settled = err == nil && len(want) == 0
	return err
}

// report prints a failure when it differs from the last pass's, and its end.
func (r *Reconciler) report(err error) {
	msg := ""
	if err != nil && !errors.Is(err, context.Canceled) {
		msg = err.Error()
	}
	switch {
	case msg == r.lastErr:
	case msg == "":
		fmt.Fprintln(r.Out, "stratum: node routes: reconciled again")
	default:
		fmt.Fprintf(r.Out, "stratum: WARN: node routes: %s\n", msg)
	}
	r.lastErr = msg
}
