// Package noderoutes keeps the host routes a cluster with Windows workers
// needs. Cilium does not run on Windows, so nothing programs a path to a
// Windows node's pod range: every Linux node keeps a route to it through the
// Windows node's address, and a Windows node keeps one to every other node's
// pod range. Each node reconciles its own routing table from the cluster's
// Nodes, read with the kubelet's credential, and touches no route it did not
// add.
//
// A Node is written with a node's own credential, so what one says is checked
// before it becomes a route: a stolen credential must not be able to send
// another node's traffic, or the traffic of anything outside the pod range,
// its way.
//
// Routes are IPv4 only: a Windows node's pod network is.
package noderoutes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/netip"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Route is a host route to a node's pod range through that node's address.
type Route struct {
	Dst netip.Prefix `json:"dst"`
	Via netip.Addr   `json:"via"`
}

func (r Route) String() string { return fmt.Sprintf("%s via %s", r.Dst, r.Via) }

// Node is what a route is derived from: a Node's name, when it was created,
// its pod ranges and its InternalIP addresses, as the API gives them.
type Node struct {
	Name        string
	Created     time.Time
	PodCIDRs    []string
	InternalIPs []string
}

// podRange is n's first IPv4 pod range. A node the controller manager has not
// given a range yet has none.
func podRange(n Node) (netip.Prefix, bool) {
	for _, c := range n.PodCIDRs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
			return p.Masked(), true
		}
	}
	return netip.Prefix{}, false
}

// addresses are n's InternalIP addresses that parse.
func addresses(n Node) []netip.Addr {
	var out []netip.Addr
	for _, a := range n.InternalIPs {
		if ip, err := netip.ParseAddr(a); err == nil {
			out = append(out, ip.Unmap())
		}
	}
	return out
}

// nextHop is the address n's pod range is reached through: its first IPv4
// address.
func nextHop(n Node) (netip.Addr, bool) {
	for _, ip := range addresses(n) {
		if ip.Is4() {
			return ip, true
		}
	}
	return netip.Addr{}, false
}

// Cluster is what a node knows of the cluster without asking it, which every
// route is checked against.
type Cluster struct {
	// PodCIDR is the cluster's IPv4 pod range, which every node's is cut from.
	PodCIDR netip.Prefix
	// Self is this node's name, which gets no route, and SelfIP its address.
	Self   string
	SelfIP netip.Addr
}

// Dropped is a node that gets no route, and why.
type Dropped struct {
	Node, Reason string
}

// Routes are the routes to the pod ranges of the nodes named in to, or of
// every node when to is nil, leaving out this node, sorted by range; and the
// nodes among them whose route was refused. A range is taken only when it is
// a part of the cluster's pod range and not all of it, overlaps no range
// taken before it and does not hold this node's address, and a route to it is
// added only when it does not lead back to this node.
//
// A Node's addresses are its own word, and are believed of no node but the
// one that gives them: a Node that says it is at an address inside the pod
// range gets no route, and no other node's range is refused for it. Were a
// range refused for holding another Node's address, any node could take a
// route from another by claiming an address in its range.
//
// Ranges are taken in the order the Nodes were created, this node's own
// first: the cluster gives every node a range no other has, so of two Nodes
// that claim overlapping ones the later was written by something else, and a
// Node's range cannot be changed without creating the Node anew. Nodes of one
// age are taken by name, so the result does not flap. A node keeps its range
// whether or not it has an address to be reached at.
func Routes(nodes []Node, to map[string]bool, c Cluster) ([]Route, []Dropped) {
	nodes = slices.Clone(nodes)
	slices.SortFunc(nodes, func(a, b Node) int {
		return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.Name, b.Name))
	})
	if i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == c.Self }); i > 0 {
		self := nodes[i]
		nodes = slices.Insert(slices.Delete(nodes, i, i+1), 0, self)
	}
	taken := newRanges()
	var out []Route
	var dropped []Dropped
	for _, n := range nodes {
		dst, ok := podRange(n)
		if !ok {
			continue
		}
		self := n.Name == c.Self
		wanted := !self && (to == nil || to[n.Name])
		why := c.refuse(dst, self, addresses(n), taken)
		if why != "" {
			if wanted {
				dropped = append(dropped, Dropped{Node: n.Name, Reason: why})
			}
			continue
		}
		taken.take(dst, n.Name)
		via, ok := nextHop(n)
		switch {
		case !wanted || !ok:
		case c.SelfIP.IsValid() && via == c.SelfIP.Unmap():
			dropped = append(dropped, Dropped{Node: n.Name, Reason: fmt.Sprintf("its address %s is this node's own", via)})
		default:
			out = append(out, Route{Dst: dst, Via: via})
		}
	}
	slices.SortFunc(out, compareRoutes)
	return out, dropped
}

// refuse says why dst, the range of a node at addrs, is not one to keep for
// it, or nothing when it is. taken are the ranges of the nodes before it,
// each with whose it is. This node's own range is not held against its own
// address.
func (c Cluster) refuse(dst netip.Prefix, self bool, addrs []netip.Addr, taken *ranges) string {
	if !c.holds(dst) {
		return fmt.Sprintf("its pod range %s is not a part of the cluster's pod range %s", dst, c.PodCIDR)
	}
	for _, ip := range addrs {
		if c.PodCIDR.Contains(ip) {
			return fmt.Sprintf("its address %s is inside the cluster's pod range %s, where no node is", ip, c.PodCIDR)
		}
	}
	if other, ok := taken.overlapping(dst); ok {
		return fmt.Sprintf("its pod range %s overlaps %s, the pod range of node %s", dst, other, taken.owner[other])
	}
	if !self && c.SelfIP.IsValid() && dst.Contains(c.SelfIP.Unmap()) {
		return fmt.Sprintf("its pod range %s holds %s, this node's address", dst, c.SelfIP.Unmap())
	}
	return ""
}

// ranges are the pod ranges taken so far, each with whose it is. Two prefixes
// overlap only when one holds the other, so a range is looked up by the
// prefixes that hold it and by the first range taken inside it, and the cost
// of a pass does not grow with the square of the nodes.
type ranges struct {
	owner  map[netip.Prefix]string
	inside map[netip.Prefix]netip.Prefix
}

func newRanges() *ranges {
	return &ranges{owner: map[netip.Prefix]string{}, inside: map[netip.Prefix]netip.Prefix{}}
}

// take records p as the range of the node named.
func (r *ranges) take(p netip.Prefix, name string) {
	p = p.Masked()
	r.owner[p] = name
	for bits := p.Bits() - 1; bits >= 0; bits-- {
		up := netip.PrefixFrom(p.Addr(), bits).Masked()
		if _, ok := r.inside[up]; ok {
			break
		}
		r.inside[up] = p
	}
}

// overlapping is a range taken before that overlaps p: the widest one that
// holds p, or else the first taken inside it.
func (r *ranges) overlapping(p netip.Prefix) (netip.Prefix, bool) {
	p = p.Masked()
	for bits := 0; bits <= p.Bits(); bits++ {
		up := netip.PrefixFrom(p.Addr(), bits).Masked()
		if _, ok := r.owner[up]; ok {
			return up, true
		}
	}
	in, ok := r.inside[p]
	return in, ok
}

// holds reports whether p is a part of the cluster's pod range, and not all
// of it.
func (c Cluster) holds(p netip.Prefix) bool {
	return c.PodCIDR.IsValid() && c.PodCIDR.Contains(p.Addr()) && p.Bits() > c.PodCIDR.Bits()
}

// ErrPodRangeRecord is the error of a pass on a node whose record of the
// cluster's pod range is not the cluster's.
var ErrPodRangeRecord = errors.New("this node's record of the cluster's pod range is wrong")

// checkRecord tells a wrong record of the cluster's pod range from wrong
// Nodes: the cluster cut this node's own range from its pod range, so when
// the range on record does not hold it, the record is what is wrong, and
// every route would be refused for it.
func (c Cluster) checkRecord(nodes []Node) error {
	for _, n := range nodes {
		if n.Name != c.Self {
			continue
		}
		if own, ok := podRange(n); ok && !c.holds(own) {
			return fmt.Errorf("%w: the cluster gave this node the pod range %s, which is not a part of %s, the cluster pod "+
				"range this node has on record, so it can check no route and adds and removes none until it is restarted. A worker has the range its join "+
				"line gave it, and the default without one: restart it with `stratum up --worker --pod-cidr <the cluster's "+
				"pod range>`, the --pod-cidr `stratum token create` prints on a control plane", ErrPodRangeRecord, own, c.PodCIDR)
		}
	}
	return nil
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

// keeper is a Table whose routes can need changing while they stay wanted:
// one that keeps a route on an interface, which the node's address can
// leave. Keep puts such a route right, and reports whether it changed it.
type keeper interface {
	Keep(Route) (changed bool, err error)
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
// changed next hop never meets its old route, and returns what it changed: a
// route that was kept but moved is both removed and added. It goes on past a
// route that fails and returns every failure.
func Sync(t Table, want []Route) (removed, added []Route, err error) {
	have, err := t.Owned()
	if err != nil {
		return nil, nil, fmt.Errorf("list the routes stratum added: %w", err)
	}
	remove, add := diff(have, want)
	var errs []error
	if k, ok := t.(keeper); ok {
		for _, r := range have {
			if !slices.Contains(want, r) {
				continue
			}
			changed, err := k.Keep(r)
			if err != nil {
				errs = append(errs, fmt.Errorf("keep the route %s: %w", r, err))
			}
			if changed {
				removed, added = append(removed, r), append(added, r)
			}
		}
	}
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

// errNoRouteTool is a Table's error when the host lacks the tool its routes
// are changed with.
var errNoRouteTool = errors.New("the tool that changes host routes is not installed")

// Reconciler keeps one host's routes to other nodes' pod ranges.
type Reconciler struct {
	// Cluster is this node and the pod range the routes are checked against.
	Cluster Cluster
	// Selector picks the nodes to route to; empty is every node.
	Selector string
	Source   Source
	Table    Table
	// Interval is how often the Nodes are read while there is a node to
	// route to, or a route to remove, and IdleInterval how often otherwise:
	// zero is Interval.
	Interval, IdleInterval time.Duration
	Out                    io.Writer

	// settled is set once the table is known to hold no route of this
	// package's while none is wanted: until a node to route to appears, a
	// pass then reads the Nodes and nothing else.
	settled bool
	// idle is set while the cluster has no node to route to, which is when
	// the Nodes are read at IdleInterval.
	idle    bool
	lastErr string
	// filtered is the Nodes the selector picked when every Node was last
	// read, all is what that read gave, and allAt when it was.
	filtered, all []Node
	allAt         time.Time
	// now is the clock, which a test replaces.
	now func() time.Time
	// dropped is the nodes the last pass refused a route to, each with the
	// reason it was told.
	dropped map[string]string
}

// Run reconciles until ctx ends.
func (r *Reconciler) Run(ctx context.Context) {
	for {
		r.report(r.pass(ctx))
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.wait()):
		}
	}
}

// wait is how long to leave before the next pass. A cluster with nothing to
// route to is looked at seldom, and not by every node at once.
func (r *Reconciler) wait() time.Duration {
	if !r.idle || r.IdleInterval <= 0 {
		return r.Interval
	}
	return r.IdleInterval + rand.N(r.IdleInterval/5+1)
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
	// A route is checked against every node, so where only some are routed
	// to, and one of those is there, the rest are read as well.
	var to map[string]bool
	if r.Selector != "" && len(nodes) > 0 {
		to = make(map[string]bool, len(nodes))
		for _, n := range nodes {
			to[n.Name] = true
		}
		if nodes, err = r.everyNode(ctx, nodes); err != nil {
			return fmt.Errorf("list the cluster's nodes: %w", err)
		}
	}
	if err := r.Cluster.checkRecord(nodes); err != nil {
		return err
	}
	want, dropped := Routes(nodes, to, r.Cluster)
	r.warnDropped(dropped)
	if len(want) == 0 && r.settled {
		return nil
	}
	nothing := len(want) == 0
	r.settled, r.idle = false, false
	if len(want) > 0 {
		on, err := r.Source.Enabled(ctx)
		if apierrors.IsForbidden(err) {
			return fmt.Errorf("read spec.network.windowsNodeRoutes from the cluster: %w; the grant a node reads it with "+
				"comes with the operator, and is missing where spec.operator is false: Windows workers need the operator", err)
		}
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
	// A host without the tool holds no route it added, and with nothing to
	// add has nothing to say.
	if len(want) == 0 && errors.Is(err, errNoRouteTool) {
		err = nil
	}
	r.settled = err == nil && len(want) == 0
	r.idle = r.settled && nothing
	return err
}

// everyNode is every Node of the cluster, for the picked ones to be checked
// against. The whole list is large on a large cluster and every node reads
// it, so it is read when the picked Nodes changed, which is when a route
// may, and otherwise at IdleInterval: until then the last one stands.
func (r *Reconciler) everyNode(ctx context.Context, picked []Node) ([]Node, error) {
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	picked = slices.Clone(picked)
	slices.SortFunc(picked, func(a, b Node) int { return cmp.Compare(a.Name, b.Name) })
	fresh := r.all != nil && r.IdleInterval > 0 && now().Sub(r.allAt) < r.IdleInterval
	if fresh && slices.EqualFunc(picked, r.filtered, sameNode) {
		return r.all, nil
	}
	all, err := r.Source.Nodes(ctx, "")
	if err != nil {
		return nil, err
	}
	r.filtered, r.all, r.allAt = picked, all, now()
	return all, nil
}

func sameNode(a, b Node) bool {
	return a.Name == b.Name && a.Created.Equal(b.Created) &&
		slices.Equal(a.PodCIDRs, b.PodCIDRs) && slices.Equal(a.InternalIPs, b.InternalIPs)
}

// warnDropped says which nodes get no route, each once for as long as its
// reason stands.
func (r *Reconciler) warnDropped(dropped []Dropped) {
	now := make(map[string]string, len(dropped))
	for _, d := range dropped {
		now[d.Node] = d.Reason
		if r.dropped[d.Node] != d.Reason {
			fmt.Fprintf(r.Out, "stratum: WARN: node routes: no route to node %s: %s\n", d.Node, d.Reason)
		}
	}
	r.dropped = now
}

// report prints a failure when it differs from the last pass's, and its end.
// A pass the run's end cut short says nothing of either.
func (r *Reconciler) report(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	msg := ""
	if err != nil {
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
