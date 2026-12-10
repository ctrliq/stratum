package noderoutes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// testCluster is the cluster the tests' nodes are in, seen from the node
// named self.
func testCluster(self string) Cluster {
	return Cluster{PodCIDR: netip.MustParsePrefix("10.245.0.0/16"), Self: self, SelfIP: netip.MustParseAddr("192.168.1.10")}
}

func rt(dst, via string) Route {
	return Route{Dst: netip.MustParsePrefix(dst), Via: netip.MustParseAddr(via)}
}

// born is n as a Node created so many minutes into the cluster's life.
func born(minutes int, n Node) Node {
	n.Created = time.Date(2025, 1, 1, 0, minutes, 0, 0, time.UTC)
	return n
}

func TestRoutesLeadToEveryOtherNodesIPv4PodRange(t *testing.T) {
	nodes := []Node{
		{Name: "win2", PodCIDRs: []string{"10.245.4.0/24"}, InternalIPs: []string{"192.168.1.42"}},
		{Name: "self", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"192.168.1.10"}},
		{Name: "dual", PodCIDRs: []string{"fd00:245:2::/64", "10.245.2.0/24"}, InternalIPs: []string{"fd00::12", "192.168.1.12"}},
		{Name: "no-range-yet", InternalIPs: []string{"192.168.1.13"}},
		{Name: "no-address", PodCIDRs: []string{"10.245.5.0/24"}},
		{Name: "v6-only", PodCIDRs: []string{"fd00:245:6::/64"}, InternalIPs: []string{"fd00::16"}},
		{Name: "host-bits", PodCIDRs: []string{"10.245.3.7/24"}, InternalIPs: []string{"192.168.1.33"}},
	}
	want := []Route{
		rt("10.245.2.0/24", "192.168.1.12"),
		rt("10.245.3.0/24", "192.168.1.33"),
		rt("10.245.4.0/24", "192.168.1.42"),
	}
	got, dropped := Routes(nodes, nil, testCluster("self"))
	if !slices.Equal(got, want) || len(dropped) != 0 {
		t.Errorf("Routes = %v with %v dropped, want %v and none", got, dropped, want)
	}
}

func TestRoutesGiveASharedRangeToTheFirstNodeByName(t *testing.T) {
	nodes := []Node{
		{Name: "b", PodCIDRs: []string{"10.245.2.0/24"}, InternalIPs: []string{"192.168.1.2"}},
		{Name: "a", PodCIDRs: []string{"10.245.2.0/24"}, InternalIPs: []string{"192.168.1.1"}},
	}
	want := []Route{rt("10.245.2.0/24", "192.168.1.1")}
	got, dropped := Routes(nodes, nil, testCluster(""))
	if !slices.Equal(got, want) {
		t.Errorf("Routes = %v, want %v", got, want)
	}
	if len(dropped) != 1 || dropped[0].Node != "b" || !strings.Contains(dropped[0].Reason, "node a") {
		t.Errorf("dropped = %v, want node b named with the node that has its range", dropped)
	}
}

// TestRoutesTakeOnlyWhatANodeMayClaim: a Node is written with the node's own
// credential, so a route is taken only for a part of the cluster's pod range
// that no node had before, that holds no node, and that does not lead back
// here. The claimant's name sorts first: the order of names decides nothing
// between it and a node that was there before it.
func TestRoutesTakeOnlyWhatANodeMayClaim(t *testing.T) {
	honest := []Node{
		born(0, Node{Name: "self", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"192.168.1.10"}}),
		born(1, Node{Name: "win1", PodCIDRs: []string{"10.245.3.0/24"}, InternalIPs: []string{"192.168.1.31"}}),
		born(2, Node{Name: "win2", PodCIDRs: []string{"10.245.4.0/24"}, InternalIPs: []string{"192.168.1.42"}}),
	}
	valid := []Route{rt("10.245.3.0/24", "192.168.1.31"), rt("10.245.4.0/24", "192.168.1.42")}
	claim := func(cidr, ip string) Node {
		return born(9, Node{Name: "a", PodCIDRs: []string{cidr}, InternalIPs: []string{ip}})
	}
	for name, tc := range map[string]struct {
		node Node
		why  string
	}{
		"everything":                  {claim("0.0.0.0/0", "192.168.1.66"), "not a part of the cluster's pod range"},
		"the service range":           {claim("10.96.0.0/12", "192.168.1.66"), "not a part of the cluster's pod range"},
		"the whole pod range":         {claim("10.245.0.0/16", "192.168.1.66"), "not a part of the cluster's pod range"},
		"a range around the pods'":    {claim("10.244.0.0/15", "192.168.1.66"), "not a part of the cluster's pod range"},
		"a node's address":            {claim("192.168.1.42/32", "192.168.1.66"), "not a part of the cluster's pod range"},
		"a slice of another's range":  {claim("10.245.3.128/25", "192.168.1.66"), "overlaps 10.245.3.0/24, the pod range of node win1"},
		"a range around another's":    {claim("10.245.4.0/23", "192.168.1.66"), "overlaps 10.245.4.0/24, the pod range of node win2"},
		"another's range exactly":     {claim("10.245.3.0/24", "192.168.1.66"), "overlaps 10.245.3.0/24, the pod range of node win1"},
		"a host route inside another": {claim("10.245.4.9/32", "192.168.1.66"), "overlaps 10.245.4.0/24, the pod range of node win2"},
		"this node's own range":       {born(-9, Node{Name: "a", PodCIDRs: []string{"10.245.1.0/25"}, InternalIPs: []string{"192.168.1.66"}}), "overlaps 10.245.1.0/24, the pod range of node self"},
		"an address among the pods":   {claim("10.245.9.0/24", "10.245.9.7"), "its address 10.245.9.7 is inside the cluster's pod range"},
		"a range around this node":    {born(9, Node{Name: "a", PodCIDRs: []string{"192.168.1.0/24"}, InternalIPs: []string{"192.168.1.66"}}), "not a part of the cluster's pod range"},
		"a route back to this node":   {claim("10.245.9.0/24", "192.168.1.10"), "is this node's own"},
	} {
		got, dropped := Routes(append(slices.Clone(honest), tc.node), nil, testCluster("self"))
		if !slices.Equal(got, valid) {
			t.Errorf("%s: Routes = %v, want only the valid routes %v", name, got, valid)
		}
		if len(dropped) != 1 || dropped[0].Node != "a" || !strings.Contains(dropped[0].Reason, tc.why) {
			t.Errorf("%s: dropped = %v, want node a with a reason that says %q", name, dropped, tc.why)
		}
	}
	fine := claim("10.245.9.0/24", "192.168.1.66")
	if got, dropped := Routes(append(slices.Clone(honest), fine), nil, testCluster("self")); len(got) != 3 || len(dropped) != 0 {
		t.Errorf("a range no node has: Routes = %v with %v dropped, want it routed to", got, dropped)
	}
	if got, dropped := Routes(honest, nil, Cluster{Self: "self"}); len(got) != 0 || len(dropped) != 2 {
		t.Errorf("without the cluster's pod range Routes = %v with %v dropped, want no route", got, dropped)
	}
}

// TestRoutesBelieveANodesAddressOfThatNodeOnly: a Node's addresses are
// written with the node's own credential. One that says it is at an address
// inside another node's pod range takes no route from that node, and gets
// none itself.
func TestRoutesBelieveANodesAddressOfThatNodeOnly(t *testing.T) {
	win1 := born(1, Node{Name: "win1", PodCIDRs: []string{"10.245.3.0/24"}, InternalIPs: []string{"192.168.1.31"}})
	for name, liar := range map[string]Node{
		"its only address":   born(9, Node{Name: "a", PodCIDRs: []string{"10.245.9.0/24"}, InternalIPs: []string{"10.245.3.7"}}),
		"a second address":   born(9, Node{Name: "a", PodCIDRs: []string{"10.245.9.0/24"}, InternalIPs: []string{"192.168.1.66", "10.245.3.7"}}),
		"an address, no pod": born(9, Node{Name: "a", InternalIPs: []string{"192.168.1.66", "10.245.3.7"}}),
	} {
		got, dropped := Routes([]Node{win1, liar}, nil, testCluster("self"))
		if want := []Route{rt("10.245.3.0/24", "192.168.1.31")}; !slices.Equal(got, want) {
			t.Errorf("%s: Routes = %v, want %v: win1 keeps its route and the claimant gets none", name, got, want)
		}
		for _, d := range dropped {
			if d.Node != "a" || !strings.Contains(d.Reason, "its address 10.245.3.7 is inside the cluster's pod range") {
				t.Errorf("%s: dropped = %v, want only the claimant, for its own address", name, dropped)
			}
		}
		if _, ranged := podRange(liar); ranged && len(dropped) != 1 {
			t.Errorf("%s: dropped = %v, want the claimant named", name, dropped)
		}
	}
}

// TestRoutesKeepARangeForANodeWithoutAnAddress: a node's range is its own
// from its pod range alone. Without an IPv4 address it gets no route, and no
// later Node gets a part of its range either.
func TestRoutesKeepARangeForANodeWithoutAnAddress(t *testing.T) {
	nodes := []Node{
		born(1, Node{Name: "v6-addressed", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"fd00::11"}}),
		born(2, Node{Name: "unaddressed", PodCIDRs: []string{"10.245.2.0/24"}}),
		born(8, Node{Name: "a", PodCIDRs: []string{"10.245.1.128/25"}, InternalIPs: []string{"192.168.1.66"}}),
		born(9, Node{Name: "b", PodCIDRs: []string{"10.245.2.0/24"}, InternalIPs: []string{"192.168.1.67"}}),
	}
	got, dropped := Routes(nodes, nil, testCluster("self"))
	if len(got) != 0 {
		t.Errorf("Routes = %v, want none: the ranges are other nodes', which have no address to be reached at", got)
	}
	if len(dropped) != 2 || dropped[0].Node != "a" || !strings.Contains(dropped[0].Reason, "the pod range of node v6-addressed") ||
		dropped[1].Node != "b" || !strings.Contains(dropped[1].Reason, "the pod range of node unaddressed") {
		t.Errorf("dropped = %v, want a and b, each for the node whose range it claimed", dropped)
	}
}

// TestRoutesCheckTheNodesRoutedToAgainstEveryNode: a Linux node routes to
// Windows workers only, and a Node that says it is one must not take a part
// of a Linux node's range with it.
func TestRoutesCheckTheNodesRoutedToAgainstEveryNode(t *testing.T) {
	nodes := []Node{
		born(0, Node{Name: "linux1", PodCIDRs: []string{"10.245.0.0/24"}, InternalIPs: []string{"192.168.1.10"}}),
		born(1, Node{Name: "linux2", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"192.168.1.11"}}),
		born(2, Node{Name: "win1", PodCIDRs: []string{"10.245.3.0/24"}, InternalIPs: []string{"192.168.1.31"}}),
		born(9, Node{Name: "a", PodCIDRs: []string{"10.245.1.128/25"}, InternalIPs: []string{"192.168.1.66"}}),
	}
	got, dropped := Routes(nodes, map[string]bool{"win1": true, "a": true}, testCluster("linux1"))
	if want := []Route{rt("10.245.3.0/24", "192.168.1.31")}; !slices.Equal(got, want) {
		t.Errorf("Routes = %v, want %v: a route to the Windows worker and to no Linux node", got, want)
	}
	if len(dropped) != 1 || dropped[0].Node != "a" || !strings.Contains(dropped[0].Reason, "the pod range of node linux2") {
		t.Errorf("dropped = %v, want node a for a range inside linux2's", dropped)
	}
}

func TestFromNodeReadsTheRangesAndInternalAddresses(t *testing.T) {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "win1", CreationTimestamp: metav1.Date(2025, 1, 1, 0, 3, 0, 0, time.UTC)},
		Spec:       corev1.NodeSpec{PodCIDR: "10.245.3.0/24"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeHostName, Address: "win1"},
			{Type: corev1.NodeExternalIP, Address: "203.0.113.9"},
			{Type: corev1.NodeInternalIP, Address: "192.168.1.31"},
		}},
	}
	got := FromNode(n)
	if got.Name != "win1" || !got.Created.Equal(born(3, Node{}).Created) || !slices.Equal(got.PodCIDRs, []string{"10.245.3.0/24"}) || !slices.Equal(got.InternalIPs, []string{"192.168.1.31"}) {
		t.Errorf("FromNode = %+v", got)
	}
	n.Spec.PodCIDRs = []string{"10.245.3.0/24", "fd00:245:3::/64"}
	if got := FromNode(n); len(got.PodCIDRs) != 2 {
		t.Errorf("FromNode did not prefer spec.podCIDRs: %+v", got)
	}
}

// fakeTable is a routing table that holds routes of its owner's and routes of
// someone else's, and records what was done to it.
type fakeTable struct {
	owned, foreign []Route
	ops            []string
	listErr        error
	failAdd        map[Route]error
	lists          int
}

func (f *fakeTable) Owned() ([]Route, error) {
	f.lists++
	return slices.Clone(f.owned), f.listErr
}

func (f *fakeTable) Add(r Route) error {
	if err := f.failAdd[r]; err != nil {
		return err
	}
	for _, o := range f.foreign {
		if o.Dst == r.Dst {
			return errors.New("File exists")
		}
	}
	f.owned = append(f.owned, r)
	f.ops = append(f.ops, "add "+r.String())
	return nil
}

func (f *fakeTable) Delete(r Route) error {
	if !slices.Contains(f.owned, r) {
		return errors.New("no such route")
	}
	f.owned = slices.DeleteFunc(f.owned, func(o Route) bool { return o == r })
	f.ops = append(f.ops, "del "+r.String())
	return nil
}

func TestSyncAddsUpdatesAndDeletes(t *testing.T) {
	keep := rt("10.245.2.0/24", "192.168.1.12")
	moved := rt("10.245.3.0/24", "192.168.1.13")
	gone := rt("10.245.4.0/24", "192.168.1.14")
	foreign := rt("10.99.0.0/16", "192.168.1.1")
	table := &fakeTable{owned: []Route{keep, moved, gone}, foreign: []Route{foreign}}

	want := []Route{keep, rt("10.245.3.0/24", "192.168.1.33"), rt("10.245.5.0/24", "192.168.1.15")}
	removed, added, err := Sync(table, want)
	if err != nil {
		t.Fatal(err)
	}
	wantOps := []string{
		"del 10.245.3.0/24 via 192.168.1.13",
		"del 10.245.4.0/24 via 192.168.1.14",
		"add 10.245.3.0/24 via 192.168.1.33",
		"add 10.245.5.0/24 via 192.168.1.15",
	}
	if !slices.Equal(table.ops, wantOps) {
		t.Errorf("Sync did %q, want %q", table.ops, wantOps)
	}
	if len(removed) != 2 || len(added) != 2 {
		t.Errorf("Sync reported %d removed and %d added, want 2 and 2", len(removed), len(added))
	}
	if !slices.Equal(table.foreign, []Route{foreign}) {
		t.Errorf("Sync touched a route it does not own: %v", table.foreign)
	}

	table.ops = nil
	if _, _, err := Sync(table, want); err != nil || len(table.ops) != 0 {
		t.Errorf("a second Sync did %q (err %v), want nothing", table.ops, err)
	}
}

func TestSyncLeavesAForeignRouteInTheWayAndAddsTheRest(t *testing.T) {
	foreign := rt("10.245.3.0/24", "192.168.1.99")
	table := &fakeTable{foreign: []Route{foreign}}
	blocked, fine := rt("10.245.3.0/24", "192.168.1.33"), rt("10.245.4.0/24", "192.168.1.42")
	_, added, err := Sync(table, []Route{blocked, fine})
	if err == nil || !strings.Contains(err.Error(), "10.245.3.0/24 via 192.168.1.33") {
		t.Errorf("Sync err = %v, want it to name the route it could not add", err)
	}
	if !slices.Equal(added, []Route{fine}) || !slices.Equal(table.foreign, []Route{foreign}) {
		t.Errorf("added %v with foreign routes %v, want the other route added and the foreign one kept", added, table.foreign)
	}
}

// clock is a time a test moves.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type fakeSource struct {
	// nodes are the nodes that match the reconciler's selector, and all the
	// cluster's, when it has others.
	nodes, all []Node
	nodesErr   error
	enabled    bool
	enabledErr error
	selectors  []string
	asked      int
}

func (f *fakeSource) Nodes(_ context.Context, selector string) ([]Node, error) {
	f.selectors = append(f.selectors, selector)
	if selector == "" && f.all != nil {
		return f.all, f.nodesErr
	}
	return f.nodes, f.nodesErr
}

func (f *fakeSource) Enabled(context.Context) (bool, error) {
	f.asked++
	return f.enabled, f.enabledErr
}

func windowsNode(name, cidr, ip string) Node {
	return born(5, Node{Name: name, PodCIDRs: []string{cidr}, InternalIPs: []string{ip}})
}

func TestReconcilerDoesNothingOnAClusterWithNoNodeToRouteTo(t *testing.T) {
	src, table := &fakeSource{enabled: true}, &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster("linux1"), Selector: "kubernetes.io/os=windows", Source: src, Table: table, Out: &out}
	for range 5 {
		r.report(r.pass(t.Context()))
	}
	if table.lists != 1 {
		t.Errorf("the table was read %d times over five passes, want once, to clear what an earlier run left", table.lists)
	}
	if src.asked != 0 {
		t.Errorf("the cluster setting was read %d times with no node to route to, want never", src.asked)
	}
	if len(table.ops) != 0 || out.Len() != 0 {
		t.Errorf("an idle reconciler did %q and printed %q", table.ops, out.String())
	}
	if !slices.Equal(src.selectors, slices.Repeat([]string{"kubernetes.io/os=windows"}, 5)) {
		t.Errorf("Nodes was asked for %q, want the selector each pass", src.selectors)
	}
}

func TestReconcilerFollowsNodesComingChangingAndGoing(t *testing.T) {
	src, table := &fakeSource{enabled: true}, &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster("linux1"), Source: src, Table: table, Out: &out}
	step := func(nodes ...Node) {
		t.Helper()
		src.nodes = nodes
		if err := r.pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	step()
	step(windowsNode("win1", "10.245.3.0/24", "192.168.1.31"), windowsNode("linux1", "10.245.0.0/24", "192.168.1.10"))
	if want := []Route{rt("10.245.3.0/24", "192.168.1.31")}; !slices.Equal(table.owned, want) {
		t.Fatalf("after a node joined the table owns %v, want %v", table.owned, want)
	}
	step(windowsNode("win1", "10.245.3.0/24", "192.168.1.77"))
	if want := []Route{rt("10.245.3.0/24", "192.168.1.77")}; !slices.Equal(table.owned, want) {
		t.Fatalf("after its address changed the table owns %v, want %v", table.owned, want)
	}
	step()
	if len(table.owned) != 0 {
		t.Fatalf("after the node was deleted the table still owns %v", table.owned)
	}
	lists := table.lists
	step()
	if table.lists != lists {
		t.Error("a pass with nothing to route to read the table again after it was cleared")
	}
	for _, want := range []string{"added 10.245.3.0/24 via 192.168.1.31", "removed 10.245.3.0/24 via 192.168.1.31",
		"added 10.245.3.0/24 via 192.168.1.77", "removed 10.245.3.0/24 via 192.168.1.77"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, out.String())
		}
	}
}

func TestReconcilerRemovesItsRoutesWhenTheClusterTurnsThemOff(t *testing.T) {
	src := &fakeSource{enabled: true, nodes: []Node{windowsNode("win1", "10.245.3.0/24", "192.168.1.31")}}
	table := &fakeTable{foreign: []Route{rt("10.99.0.0/16", "192.168.1.1")}}
	r := &Reconciler{Cluster: testCluster(""), Source: src, Table: table, Out: &bytes.Buffer{}}
	if err := r.pass(t.Context()); err != nil || len(table.owned) != 1 {
		t.Fatalf("pass: err %v, owned %v", err, table.owned)
	}
	src.enabled = false
	if err := r.pass(t.Context()); err != nil || len(table.owned) != 0 {
		t.Fatalf("with the routes off: err %v, owned %v, want none", err, table.owned)
	}
	if len(table.foreign) != 1 {
		t.Error("turning the routes off removed a route stratum did not add")
	}
}

func TestReconcilerChangesNothingWhenItCannotReadTheCluster(t *testing.T) {
	route := rt("10.245.3.0/24", "192.168.1.31")
	for name, src := range map[string]*fakeSource{
		"the nodes":   {nodesErr: errors.New("connection refused")},
		"the setting": {enabledErr: errors.New("forbidden"), nodes: []Node{windowsNode("win2", "10.245.4.0/24", "192.168.1.42")}},
	} {
		table := &fakeTable{owned: []Route{route}}
		var out bytes.Buffer
		r := &Reconciler{Cluster: testCluster(""), Source: src, Table: table, Out: &out}
		r.report(r.pass(t.Context()))
		r.report(r.pass(t.Context()))
		if len(table.ops) != 0 || !slices.Equal(table.owned, []Route{route}) {
			t.Errorf("%s unreadable: the reconciler did %q", name, table.ops)
		}
		if got := strings.Count(out.String(), "WARN"); got != 1 {
			t.Errorf("%s unreadable: %d warnings over two passes, want one:\n%s", name, got, out.String())
		}
		src.nodesErr, src.enabledErr, src.enabled = nil, nil, true
		r.report(r.pass(t.Context()))
		if !strings.Contains(out.String(), "reconciled again") {
			t.Errorf("%s readable again: the log does not say so:\n%s", name, out.String())
		}
	}
}

func TestReconcilerWaitsQuietlyForTheKubeletCredential(t *testing.T) {
	src := KubeconfigSource(filepath.Join(t.TempDir(), "kubelet.kubeconfig"))
	if _, err := src.Nodes(t.Context(), ""); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("Nodes without a kubeconfig: %v, want ErrNoCredential", err)
	}
	table := &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster(""), Source: src, Table: table, Out: &out}
	r.report(r.pass(t.Context()))
	if out.Len() != 0 || table.lists != 0 {
		t.Errorf("before the kubelet bootstrapped the reconciler printed %q and read the table %d times", out.String(), table.lists)
	}
}

func TestParseIPRoutes(t *testing.T) {
	out := `10.245.3.0/24 via 192.168.1.31 dev eth0
10.245.4.0/24 via 192.168.1.42 dev eth0 proto 173 metric 20
10.245.9.9 via 192.168.1.50 dev eth0
192.168.1.0/24 dev eth0 scope link
default via 192.168.1.1 dev eth0

unreachable 10.1.0.0/16
`
	want := []Route{rt("10.245.3.0/24", "192.168.1.31"), rt("10.245.4.0/24", "192.168.1.42"), rt("10.245.9.9/32", "192.168.1.50")}
	if got := parseIPRoutes(out); !slices.Equal(got, want) {
		t.Errorf("parseIPRoutes = %v, want %v", got, want)
	}
}

// ipRoute is a route in a fake kernel's table: the protocol that added it,
// and its metric, which is no part of what stratum adds.
type ipRoute struct {
	dst, via, proto string
	metric          int
}

func (r ipRoute) String() string {
	line := r.dst + " via " + r.via + " dev eth0 proto " + r.proto
	if r.metric != 0 {
		line += fmt.Sprintf(" metric %d", r.metric)
	}
	return line
}

// fakeIP answers ip as a kernel would for the routes it is given: routes to
// one range stand side by side when their metrics differ.
type fakeIP struct {
	routes []ipRoute
	calls  []string
}

func (f *fakeIP) run(args ...string) (string, error) {
	line := strings.Join(args, " ")
	f.calls = append(f.calls, line)
	show := func(keep func(ipRoute) bool) (string, error) {
		var b strings.Builder
		for _, r := range f.routes {
			if keep(r) {
				b.WriteString(r.String() + "\n")
			}
		}
		return b.String(), nil
	}
	proto := args[len(args)-1]
	switch {
	case args[2] == "show" && args[3] == "proto":
		return show(func(r ipRoute) bool { return r.proto == proto })
	case args[2] == "show" && args[3] == "exact":
		return show(func(r ipRoute) bool { return r.dst == args[4] })
	case args[2] == "add":
		for _, r := range f.routes {
			if r.dst == args[3] && r.metric == 0 {
				return "", errors.New("ip " + line + ": exit status 2: RTNETLINK answers: File exists")
			}
		}
		f.routes = append(f.routes, ipRoute{dst: args[3], via: args[5], proto: proto})
		return "", nil
	case args[2] == "del":
		i := slices.IndexFunc(f.routes, func(r ipRoute) bool { return r.dst == args[3] && r.via == args[5] && r.proto == proto })
		if i < 0 {
			return "", errors.New("ip " + line + ": exit status 2: RTNETLINK answers: No such process")
		}
		f.routes = slices.Delete(f.routes, i, i+1)
		return "", nil
	}
	return "", errors.New("unexpected ip " + line)
}

func TestIPTableOwnsOnlyTheRoutesOfItsProtocol(t *testing.T) {
	static := ipRoute{dst: "10.245.6.0/24", via: "192.168.1.99", proto: "static"}
	bgp := ipRoute{dst: "10.50.0.0/16", via: "192.168.1.1", proto: "bgp"}
	ip := &fakeIP{routes: []ipRoute{
		{dst: "10.245.3.0/24", via: "192.168.1.13", proto: "173"},
		{dst: "10.245.4.0/24", via: "192.168.1.14", proto: "173"},
		static, bgp,
	}}
	table := ipTable{run: ip.run}
	want := []Route{rt("10.245.3.0/24", "192.168.1.33"), rt("10.245.5.0/24", "192.168.1.15"), rt("10.245.6.0/24", "192.168.1.16")}
	_, _, err := Sync(table, want)
	if err == nil || !strings.Contains(err.Error(), "a route to 10.245.6.0/24 that stratum did not add is in the way") ||
		!strings.Contains(err.Error(), "spec.network.windowsNodeRoutes: false") {
		t.Errorf("Sync err = %v, want the foreign route to 10.245.6.0/24 reported with the setting that turns the routes off", err)
	}
	wantRoutes := []ipRoute{
		static, bgp,
		{dst: "10.245.3.0/24", via: "192.168.1.33", proto: "173"},
		{dst: "10.245.5.0/24", via: "192.168.1.15", proto: "173"},
	}
	if !slices.Equal(ip.routes, wantRoutes) {
		t.Errorf("the table holds %v, want %v", ip.routes, wantRoutes)
	}
	wantCalls := []string{
		"-4 route show proto 173",
		"-4 route del 10.245.3.0/24 via 192.168.1.13 proto 173",
		"-4 route del 10.245.4.0/24 via 192.168.1.14 proto 173",
		"-4 route show exact 10.245.3.0/24",
		"-4 route add 10.245.3.0/24 via 192.168.1.33 proto 173",
		"-4 route show exact 10.245.5.0/24",
		"-4 route add 10.245.5.0/24 via 192.168.1.15 proto 173",
		"-4 route show exact 10.245.6.0/24",
	}
	if !slices.Equal(ip.calls, wantCalls) {
		t.Errorf("ip was run as\n%s\nwant\n%s", strings.Join(ip.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
}

// TestIPTableAddsNoRouteBesideSomeoneElsesAtAnotherMetric: the kernel would
// take stratum's route beside a routing daemon's at a higher metric, and send
// the range's traffic stratum's way.
func TestIPTableAddsNoRouteBesideSomeoneElsesAtAnotherMetric(t *testing.T) {
	theirs := ipRoute{dst: "10.245.3.0/24", via: "192.168.1.99", proto: "bird", metric: 100}
	ip := &fakeIP{routes: []ipRoute{theirs}}
	if _, err := ip.run(ipRouteAddArgs(rt("10.245.3.0/24", "192.168.1.31"))...); err != nil {
		t.Fatalf("the fake kernel refused a route at another metric, which a kernel takes: %v", err)
	}
	ip = &fakeIP{routes: []ipRoute{theirs}}
	blocked, fine := rt("10.245.3.0/24", "192.168.1.31"), rt("10.245.4.0/24", "192.168.1.42")
	_, added, err := Sync(ipTable{run: ip.run}, []Route{blocked, fine})
	if err == nil || !strings.Contains(err.Error(), "a route to 10.245.3.0/24 that stratum did not add is in the way") ||
		!strings.Contains(err.Error(), "10.245.3.0/24 via 192.168.1.99 dev eth0 proto bird metric 100") ||
		!strings.Contains(err.Error(), "spec.network.windowsNodeRoutes: false") {
		t.Errorf("Sync err = %v, want it to name the range, the route in the way and the setting that turns the routes off", err)
	}
	if !slices.Equal(added, []Route{fine}) {
		t.Errorf("added %v, want only %v", added, fine)
	}
	if want := []ipRoute{theirs, {dst: "10.245.4.0/24", via: "192.168.1.42", proto: "173"}}; !slices.Equal(ip.routes, want) {
		t.Errorf("the table holds %v, want %v", ip.routes, want)
	}
	if _, added, err := Sync(ipTable{run: ip.run}, []Route{fine}); err != nil || len(added) != 0 {
		t.Errorf("a second Sync added %v (err %v), want nothing: stratum's own route is not in its own way", added, err)
	}
}

// fakeHost is a routing table that keeps a route per interface, as a Windows
// host's does.
type fakeHost struct {
	routes  []hostRoute
	nodeIf  uint64
	ops     []string
	failAdd error
}

func (f *fakeHost) list() ([]hostRoute, error)     { return slices.Clone(f.routes), nil }
func (f *fakeHost) nodeInterface() (uint64, error) { return f.nodeIf, nil }

func (f *fakeHost) create(r hostRoute) error {
	if f.failAdd != nil {
		return f.failAdd
	}
	if slices.Contains(f.routes, r) {
		return errRouteExists
	}
	f.routes = append(f.routes, r)
	f.ops = append(f.ops, fmt.Sprintf("add %s on %d", r.Route, r.Interface))
	return nil
}

func (f *fakeHost) remove(r hostRoute) error {
	f.routes = slices.DeleteFunc(f.routes, func(o hostRoute) bool { return o == r })
	f.ops = append(f.ops, fmt.Sprintf("del %s on %d", r.Route, r.Interface))
	return nil
}

func on(r Route, iface uint64) hostRoute { return hostRoute{Route: r, Interface: iface} }

func recorded(t *testing.T, host *fakeHost) (recordedTable, func() []hostRoute) {
	t.Helper()
	table := recordedTable{owned: ownedFile{path: filepath.Join(t.TempDir(), "node-routes.json")}, host: host}
	return table, func() []hostRoute {
		t.Helper()
		got, err := table.owned.load()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
}

func TestRecordedTableAddsAndRemovesOnlyItsOwnRoutes(t *testing.T) {
	a, b := rt("10.245.2.0/24", "192.168.1.12"), rt("10.245.3.0/24", "192.168.1.13")
	foreign := on(rt("10.99.0.0/16", "192.168.1.1"), 7)
	host := &fakeHost{nodeIf: 7, routes: []hostRoute{foreign}}
	table, record := recorded(t, host)

	if _, added, err := Sync(table, []Route{a, b}); err != nil || len(added) != 2 {
		t.Fatalf("Sync added %v, %v", added, err)
	}
	if want := []hostRoute{on(a, 7), on(b, 7)}; !slices.Equal(record(), want) {
		t.Fatalf("the record holds %v, want each route with the interface it was created on: %v", record(), want)
	}
	if got, err := table.Owned(); err != nil || !slices.Equal(got, []Route{a, b}) {
		t.Fatalf("Owned = %v, %v", got, err)
	}
	if removed, _, err := Sync(table, []Route{b}); err != nil || !slices.Equal(removed, []Route{a}) {
		t.Fatalf("Sync removed %v, %v", removed, err)
	}
	if want := []hostRoute{foreign, on(b, 7)}; !slices.Equal(host.routes, want) {
		t.Errorf("the table holds %v, want %v", host.routes, want)
	}
	if want := []hostRoute{on(b, 7)}; !slices.Equal(record(), want) {
		t.Errorf("the record holds %v, want %v", record(), want)
	}
}

// TestRecordedTableRefusesARouteItDidNotAdd: a route that is already in the
// table when stratum comes to add it is someone else's, and is neither
// recorded nor, later, removed.
func TestRecordedTableRefusesARouteItDidNotAdd(t *testing.T) {
	want := rt("10.245.3.0/24", "192.168.1.31")
	for name, foreign := range map[string]hostRoute{
		"the same route":             on(want, 7),
		"one through another node":   on(rt("10.245.3.0/24", "192.168.1.99"), 7),
		"one on another interface":   on(want, 9),
		"one that needs no next hop": on(rt("10.245.3.0/24", "0.0.0.0"), 9),
	} {
		host := &fakeHost{nodeIf: 7, routes: []hostRoute{foreign}}
		table, record := recorded(t, host)
		_, added, err := Sync(table, []Route{want})
		if err == nil || !strings.Contains(err.Error(), foreign.Route.String()+" that stratum did not add is in the way") ||
			!strings.Contains(err.Error(), "spec.network.windowsNodeRoutes: false") {
			t.Errorf("%s: Sync err = %v, want it to name the route in the way and the setting that turns the routes off", name, err)
		}
		if len(added) != 0 || len(host.ops) != 0 || len(record()) != 0 {
			t.Errorf("%s: added %v, did %q and recorded %v, want nothing", name, added, host.ops, record())
		}
		if _, _, err := Sync(table, nil); err != nil || !slices.Equal(host.routes, []hostRoute{foreign}) {
			t.Errorf("%s: with nothing wanted the table holds %v (err %v), want the foreign route kept", name, host.routes, err)
		}
	}

	host := &fakeHost{nodeIf: 7, failAdd: errRouteExists}
	table, record := recorded(t, host)
	if _, _, err := Sync(table, []Route{want}); err == nil || !strings.Contains(err.Error(), "that stratum did not add is in the way") || len(record()) != 0 {
		t.Errorf("a route that appeared as it was added: err %v with %v recorded, want it refused and not recorded", err, record())
	}
}

// TestRecordedTableKeepsARouteItsRecordLists: a start that stopped after the
// route was created finds it in the table and in the record, and it is still
// stratum's.
func TestRecordedTableKeepsARouteItsRecordLists(t *testing.T) {
	want := rt("10.245.3.0/24", "192.168.1.31")
	host := &fakeHost{nodeIf: 7, routes: []hostRoute{on(want, 7)}}
	table, record := recorded(t, host)
	if err := table.owned.save([]hostRoute{on(want, 7)}); err != nil {
		t.Fatal(err)
	}
	if err := table.Add(want); err != nil {
		t.Fatalf("Add of a recorded route that is in the table: %v", err)
	}
	if len(host.ops) != 0 || !slices.Equal(record(), []hostRoute{on(want, 7)}) {
		t.Errorf("Add did %q and left the record %v", host.ops, record())
	}
	if removed, _, err := Sync(table, nil); err != nil || !slices.Equal(removed, []Route{want}) || len(host.routes) != 0 {
		t.Errorf("Sync removed %v (err %v) and left %v, want the route removed as stratum's", removed, err, host.routes)
	}
}

// TestRecordedTableRemovesOnlyTheRouteOnItsInterface: the same route on
// another adapter is not the one stratum added.
func TestRecordedTableRemovesOnlyTheRouteOnItsInterface(t *testing.T) {
	r := rt("10.245.3.0/24", "192.168.1.31")
	host := &fakeHost{nodeIf: 7}
	table, _ := recorded(t, host)
	if _, _, err := Sync(table, []Route{r}); err != nil {
		t.Fatal(err)
	}
	host.routes = append(host.routes, on(r, 9))
	// The node IP has moved to another adapter since: the record still says
	// where the route is.
	host.nodeIf = 11
	if removed, _, err := Sync(table, nil); err != nil || !slices.Equal(removed, []Route{r}) {
		t.Fatalf("Sync removed %v, %v", removed, err)
	}
	if want := []hostRoute{on(r, 9)}; !slices.Equal(host.routes, want) {
		t.Errorf("the table holds %v, want the route on the other interface kept: %v", host.routes, want)
	}
}

// TestRecordedTableMovesARouteWithTheNodeIP: creating the pod network moves
// the node IP to another adapter, and a route left on the old one no longer
// reaches the node it leads to. It stays wanted throughout, and is moved.
func TestRecordedTableMovesARouteWithTheNodeIP(t *testing.T) {
	r, other := rt("10.245.3.0/24", "192.168.1.31"), rt("10.245.4.0/24", "192.168.1.42")
	foreign := on(rt("10.99.0.0/16", "192.168.1.1"), 7)
	host := &fakeHost{nodeIf: 7, routes: []hostRoute{foreign}}
	table, record := recorded(t, host)
	if _, _, err := Sync(table, []Route{r, other}); err != nil {
		t.Fatal(err)
	}
	host.nodeIf, host.ops = 11, nil
	removed, added, err := Sync(table, []Route{r, other})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []Route{r, other}) || !slices.Equal(added, []Route{r, other}) {
		t.Errorf("Sync reported %v removed and %v added, want both routes as moved", removed, added)
	}
	wantOps := []string{
		"add 10.245.3.0/24 via 192.168.1.31 on 11", "del 10.245.3.0/24 via 192.168.1.31 on 7",
		"add 10.245.4.0/24 via 192.168.1.42 on 11", "del 10.245.4.0/24 via 192.168.1.42 on 7",
	}
	if !slices.Equal(host.ops, wantOps) {
		t.Errorf("the table was changed as %q, want %q: each route on the new interface before it leaves the old", host.ops, wantOps)
	}
	if want := []hostRoute{foreign, on(r, 11), on(other, 11)}; !slices.Equal(host.routes, want) {
		t.Errorf("the table holds %v, want %v", host.routes, want)
	}
	if want := []hostRoute{on(r, 11), on(other, 11)}; !slices.Equal(record(), want) {
		t.Errorf("the record holds %v, want %v", record(), want)
	}
	host.ops = nil
	if removed, added, err := Sync(table, []Route{r, other}); err != nil || len(removed)+len(added)+len(host.ops) != 0 {
		t.Errorf("a second Sync did %q (err %v), want nothing", host.ops, err)
	}
}

// TestRecordedTableFollowsARouteWindowsMoved: creating or removing the pod
// network moves the node IP to another adapter, and Windows moves the host's
// routes with it. The route is still the one stratum added, so it is not
// taken for someone else's, and it is removed when it is no longer wanted.
func TestRecordedTableFollowsARouteWindowsMoved(t *testing.T) {
	r, other := rt("10.245.3.0/24", "192.168.1.31"), rt("10.245.4.0/24", "192.168.1.42")
	host := &fakeHost{nodeIf: 7}
	table, record := recorded(t, host)
	if _, _, err := Sync(table, []Route{r, other}); err != nil {
		t.Fatal(err)
	}
	host.nodeIf, host.routes, host.ops = 11, []hostRoute{on(r, 11), on(other, 11)}, nil
	if got, err := table.Owned(); err != nil || !slices.Equal(got, []Route{r, other}) {
		t.Fatalf("Owned = %v, %v; want both routes, on the interface they were moved to", got, err)
	}
	if want := []hostRoute{on(r, 11), on(other, 11)}; !slices.Equal(record(), want) {
		t.Errorf("the record holds %v, want %v", record(), want)
	}
	if removed, added, err := Sync(table, []Route{r, other}); err != nil || len(removed)+len(added)+len(host.ops) != 0 {
		t.Errorf("Sync did %q (err %v), want nothing: the routes are where they belong", host.ops, err)
	}
	if removed, _, err := Sync(table, nil); err != nil || !slices.Equal(removed, []Route{r, other}) || len(host.routes) != 0 {
		t.Errorf("Sync removed %v (err %v) and left %v, want both routes gone", removed, err, host.routes)
	}
}

// TestRecordedTableDoesNotFollowARouteToAnotherAdapter: the same route on an
// adapter that does not carry the node IP is not the one stratum added.
func TestRecordedTableDoesNotFollowARouteToAnotherAdapter(t *testing.T) {
	r := rt("10.245.3.0/24", "192.168.1.31")
	host := &fakeHost{nodeIf: 7}
	table, record := recorded(t, host)
	if _, _, err := Sync(table, []Route{r}); err != nil {
		t.Fatal(err)
	}
	host.routes = []hostRoute{on(r, 9)}
	if got, err := table.Owned(); err != nil || len(got) != 0 {
		t.Fatalf("Owned = %v, %v; want none", got, err)
	}
	if len(record()) != 0 {
		t.Errorf("the record holds %v, want it empty", record())
	}
}

// TestRecordedTableReadsARecordWithoutInterfaces: a record written before
// the interface was kept names routes on the interface that carries the node
// IP.
func TestRecordedTableReadsARecordWithoutInterfaces(t *testing.T) {
	a, b := rt("10.245.2.0/24", "192.168.1.12"), rt("10.245.3.0/24", "192.168.1.13")
	host := &fakeHost{nodeIf: 7, routes: []hostRoute{on(a, 7), on(b, 7), on(a, 9)}}
	table, record := recorded(t, host)
	old := `[{"dst":"10.245.2.0/24","via":"192.168.1.12"},{"dst":"10.245.3.0/24","via":"192.168.1.13"}]` + "\n"
	if err := os.WriteFile(table.owned.path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := table.Owned(); err != nil || !slices.Equal(got, []Route{a, b}) {
		t.Fatalf("Owned = %v, %v; want both recorded routes", got, err)
	}
	if removed, _, err := Sync(table, []Route{b}); err != nil || !slices.Equal(removed, []Route{a}) {
		t.Fatalf("Sync removed %v, %v", removed, err)
	}
	if want := []hostRoute{on(b, 7), on(a, 9)}; !slices.Equal(host.routes, want) {
		t.Errorf("the table holds %v, want %v: only the route on the node IP's interface removed", host.routes, want)
	}
	if got := record(); len(got) != 1 || got[0].Route != b {
		t.Errorf("the record holds %v, want only %v", got, b)
	}
}

// TestRecordedTableForgetsARouteThatIsGone: a recorded route someone removed
// is forgotten, so the same route added later by someone else is theirs.
func TestRecordedTableForgetsARouteThatIsGone(t *testing.T) {
	r := rt("10.245.3.0/24", "192.168.1.31")
	host := &fakeHost{nodeIf: 7}
	table, record := recorded(t, host)
	if _, _, err := Sync(table, []Route{r}); err != nil {
		t.Fatal(err)
	}
	host.routes = nil
	if _, _, err := Sync(table, nil); err != nil {
		t.Fatal(err)
	}
	if len(record()) != 0 {
		t.Fatalf("the record still holds %v after the route left the table and was no longer wanted", record())
	}
	host.routes, host.ops = []hostRoute{on(r, 7)}, nil
	if got, err := table.Owned(); err != nil || len(got) != 0 {
		t.Errorf("Owned = %v, %v; want a route someone else added since not to be stratum's", got, err)
	}
	if _, _, err := Sync(table, nil); err != nil || len(host.ops) != 0 || len(host.routes) != 1 {
		t.Errorf("Sync did %q and left %v, want the foreign route untouched", host.ops, host.routes)
	}
}

// TestReconcilerWarnsOnceOfANodeItRefuses: a node whose route is refused is
// named once, and again only when the reason changes or it comes back.
func TestReconcilerWarnsOnceOfANodeItRefuses(t *testing.T) {
	good := windowsNode("win1", "10.245.3.0/24", "192.168.1.31")
	rogue := func(cidr string) Node { return born(9, windowsNode("rogue", cidr, "192.168.1.66")) }
	src, table := &fakeSource{enabled: true, nodes: []Node{good, rogue("0.0.0.0/0")}}, &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster("linux1"), Source: src, Table: table, Out: &out}
	pass := func() {
		t.Helper()
		r.report(r.pass(t.Context()))
	}
	pass()
	pass()
	if got := strings.Count(out.String(), "WARN: node routes: no route to node rogue: its pod range 0.0.0.0/0 is not a part of"); got != 1 {
		t.Errorf("%d warnings over two passes, want one:\n%s", got, out.String())
	}
	if want := []Route{rt("10.245.3.0/24", "192.168.1.31")}; !slices.Equal(table.owned, want) {
		t.Errorf("the table owns %v, want only %v", table.owned, want)
	}
	src.nodes[1] = rogue("10.245.3.0/25")
	pass()
	pass()
	if got := strings.Count(out.String(), "no route to node rogue: its pod range 10.245.3.0/25 overlaps"); got != 1 {
		t.Errorf("%d warnings of the changed reason, want one:\n%s", got, out.String())
	}
	src.nodes = []Node{good}
	pass()
	src.nodes = []Node{good, rogue("10.245.3.0/25")}
	pass()
	if got := strings.Count(out.String(), "no route to node rogue"); got != 3 {
		t.Errorf("%d warnings in all, want a third when the node came back:\n%s", got, out.String())
	}
}

// TestReconcilerReadsEveryNodeOnceThereIsOneToRouteTo: the nodes a Linux
// node routes to are checked against the rest, which it reads only then.
func TestReconcilerReadsEveryNodeOnceThereIsOneToRouteTo(t *testing.T) {
	linux2 := born(1, Node{Name: "linux2", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"192.168.1.11"}})
	win1 := windowsNode("win1", "10.245.3.0/24", "192.168.1.31")
	rogue := born(9, windowsNode("a", "10.245.1.128/25", "192.168.1.66"))
	src, table := &fakeSource{enabled: true}, &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster("linux1"), Selector: "kubernetes.io/os=windows", Source: src, Table: table, Out: &out}
	if err := r.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"kubernetes.io/os=windows"}; !slices.Equal(src.selectors, want) {
		t.Fatalf("with no Windows worker the Nodes were listed as %q, want only the selected ones", src.selectors)
	}
	src.nodes, src.all = []Node{win1, rogue}, []Node{linux2, win1, rogue}
	if err := r.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []Route{rt("10.245.3.0/24", "192.168.1.31")}; !slices.Equal(table.owned, want) {
		t.Errorf("the table owns %v, want %v", table.owned, want)
	}
	if !strings.Contains(out.String(), "no route to node a: its pod range 10.245.1.128/25 overlaps 10.245.1.0/24, the pod range of node linux2") {
		t.Errorf("the log does not name the node that claimed a part of a Linux node's range:\n%s", out.String())
	}
}

// TestReconcilerReadsEveryNodeAgainOnlyWhenTheNodesItRoutesToChange: the
// whole list is the costly read, and nothing it is for changes while the
// picked Nodes stand, so it is read again at the idle interval only.
func TestReconcilerReadsEveryNodeAgainOnlyWhenTheNodesItRoutesToChange(t *testing.T) {
	linux2 := born(1, Node{Name: "linux2", PodCIDRs: []string{"10.245.1.0/24"}, InternalIPs: []string{"192.168.1.11"}})
	win1 := windowsNode("win1", "10.245.3.0/24", "192.168.1.31")
	win2 := windowsNode("win2", "10.245.4.0/24", "192.168.1.42")
	src := &fakeSource{enabled: true, nodes: []Node{win1}, all: []Node{linux2, win1}}
	now := &clock{t: time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)}
	r := &Reconciler{Cluster: testCluster("linux1"), Selector: "kubernetes.io/os=windows", Source: src, Table: &fakeTable{}, Out: &bytes.Buffer{},
		Interval: 20 * time.Second, IdleInterval: 2 * time.Minute, now: now.now}
	whole := func() int {
		return len(slices.DeleteFunc(slices.Clone(src.selectors), func(s string) bool { return s != "" }))
	}
	pass := func(wantWhole int, when string) {
		t.Helper()
		if err := r.pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := whole(); got != wantWhole {
			t.Errorf("%s: every Node was read %d times in all, want %d", when, got, wantWhole)
		}
	}
	pass(1, "the first pass with a Windows worker")
	now.t = now.t.Add(20 * time.Second)
	pass(1, "a pass with the same Windows worker")
	now.t = now.t.Add(20 * time.Second)
	src.nodes = []Node{win1, win2}
	src.all = []Node{linux2, win1, win2}
	pass(2, "a pass with a second Windows worker")
	now.t = now.t.Add(20 * time.Second)
	moved := win2
	moved.InternalIPs = []string{"192.168.1.43"}
	src.nodes, src.all = []Node{moved, win1}, []Node{linux2, win1, moved}
	pass(3, "a pass after a worker's address changed")
	now.t = now.t.Add(20 * time.Second)
	pass(3, "a pass with the same workers in another order")
	now.t = now.t.Add(2 * time.Minute)
	pass(4, "a pass once the idle interval has gone by")
	src.nodesErr = nil
	if got := len(src.selectors) - whole(); got != 6 {
		t.Errorf("the picked Nodes were read %d times over six passes, want each pass", got)
	}
}

// TestReconcilerTellsAWrongRecordOfThePodRangeFromWrongNodes: a worker that
// joined a cluster of another pod range without --pod-cidr would refuse every
// route and name every Windows worker for it. Its own Node's range shows the
// record is what is wrong.
func TestReconcilerTellsAWrongRecordOfThePodRangeFromWrongNodes(t *testing.T) {
	self := born(0, Node{Name: "linux1", PodCIDRs: []string{"10.50.0.0/24"}, InternalIPs: []string{"192.168.1.10"}})
	win1, win2 := windowsNode("win1", "10.50.3.0/24", "192.168.1.31"), windowsNode("win2", "10.50.4.0/24", "192.168.1.42")
	kept := rt("10.50.9.0/24", "192.168.1.99")
	for name, selector := range map[string]string{"a Linux node": "kubernetes.io/os=windows", "a Windows node": ""} {
		src := &fakeSource{enabled: true, nodes: []Node{win1, win2}, all: []Node{self, win1, win2}}
		if selector == "" {
			src.nodes = src.all
		}
		table := &fakeTable{owned: []Route{kept}}
		var out bytes.Buffer
		r := &Reconciler{Cluster: testCluster("linux1"), Selector: selector, Source: src, Table: table, Out: &out}
		err := r.pass(t.Context())
		if !errors.Is(err, ErrPodRangeRecord) {
			t.Fatalf("%s: pass = %v, want ErrPodRangeRecord", name, err)
		}
		r.report(err)
		r.report(r.pass(t.Context()))
		if got := strings.Count(out.String(), "WARN"); got != 1 {
			t.Errorf("%s: %d warnings over two passes, want one:\n%s", name, got, out.String())
		}
		for _, want := range []string{"10.50.0.0/24", "10.245.0.0/16", "stratum up --worker --pod-cidr"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the warning does not say %q:\n%s", name, want, out.String())
			}
		}
		if strings.Contains(out.String(), "no route to node") {
			t.Errorf("%s: the Windows workers were blamed for this node's record:\n%s", name, out.String())
		}
		if len(table.ops) != 0 || !slices.Equal(table.owned, []Route{kept}) {
			t.Errorf("%s: the reconciler did %q", name, table.ops)
		}
	}
}

// TestReconcilerSaysTheGrantComesWithTheOperator: a cluster without the
// operator has no grant for the setting, and a bare "forbidden" does not say
// so.
func TestReconcilerSaysTheGrantComesWithTheOperator(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "stratum-node-routes", errors.New("no grant"))
	src := &fakeSource{enabledErr: forbidden, nodes: []Node{windowsNode("win1", "10.245.3.0/24", "192.168.1.31")}}
	table := &fakeTable{}
	err := (&Reconciler{Cluster: testCluster(""), Source: src, Table: table, Out: &bytes.Buffer{}}).pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "spec.operator") || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("pass = %v, want the forbidden read explained by the operator being off", err)
	}
	if len(table.ops) != 0 {
		t.Errorf("the reconciler did %q without the setting", table.ops)
	}
}

// TestReconcilerPollsSeldomWithNothingToRouteTo: every Linux node of a
// cluster without a Windows worker would otherwise list the Nodes at the
// short interval for ever.
func TestReconcilerPollsSeldomWithNothingToRouteTo(t *testing.T) {
	src, table := &fakeSource{enabled: true}, &fakeTable{}
	r := &Reconciler{Cluster: testCluster("linux1"), Source: src, Table: table, Out: &bytes.Buffer{},
		Interval: 20 * time.Second, IdleInterval: 2 * time.Minute}
	if got := r.wait(); got != 20*time.Second {
		t.Errorf("before the first pass settled the wait is %v, want the short interval", got)
	}
	if err := r.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	spread := map[time.Duration]bool{}
	for range 50 {
		got := r.wait()
		if got < 2*time.Minute || got > 2*time.Minute+24*time.Second {
			t.Fatalf("with nothing to route to the wait is %v, want two minutes and up to a fifth more", got)
		}
		spread[got] = true
	}
	if len(spread) < 2 {
		t.Error("the idle wait has no jitter: every node would list the Nodes at once")
	}
	src.nodes = []Node{windowsNode("win1", "10.245.3.0/24", "192.168.1.31")}
	src.enabledErr = errors.New("connection refused")
	_ = r.pass(t.Context())
	if got := r.wait(); got != 20*time.Second {
		t.Errorf("with a node to route to and a pass that failed the wait is %v, want the short interval", got)
	}
	src.enabledErr = nil
	if err := r.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := r.wait(); got != 20*time.Second {
		t.Errorf("with a route kept the wait is %v, want the short interval", got)
	}
	src.enabled = false
	if err := r.pass(t.Context()); err != nil || len(table.owned) != 0 {
		t.Fatalf("with the routes off: err %v, owned %v", err, table.owned)
	}
	if got := r.wait(); got != 20*time.Second {
		t.Errorf("with the routes off and a node they would lead to the wait is %v, want the short interval: the setting is followed promptly", got)
	}
}

// TestReconcilerSettlesOnAHostWithoutTheRouteTool: a Linux node without
// iproute2 has no route of stratum's, and with no Windows worker has nothing
// to warn of.
func TestReconcilerSettlesOnAHostWithoutTheRouteTool(t *testing.T) {
	noTool := fmt.Errorf("ip -4 route show proto 173: %w", errNoRouteTool)
	src, table := &fakeSource{enabled: true}, &fakeTable{listErr: noTool}
	var out bytes.Buffer
	r := &Reconciler{Cluster: testCluster("linux1"), Source: src, Table: table, Out: &out, Interval: time.Second, IdleInterval: time.Minute}
	r.report(r.pass(t.Context()))
	r.report(r.pass(t.Context()))
	if out.Len() != 0 || table.lists != 1 || r.wait() < time.Minute {
		t.Errorf("without the tool and with nothing to route to: printed %q, read the table %d times, next wait %v; want silence, one read and the idle wait",
			out.String(), table.lists, r.wait())
	}
	src.nodes = []Node{windowsNode("win1", "10.245.3.0/24", "192.168.1.31")}
	r.report(r.pass(t.Context()))
	if !strings.Contains(out.String(), "WARN") {
		t.Errorf("with a node to route to the missing tool was not reported:\n%s", out.String())
	}
}

func TestReportSaysNothingOfAPassTheRunsEndCutShort(t *testing.T) {
	var out bytes.Buffer
	r := &Reconciler{Out: &out}
	r.report(errors.New("connection refused"))
	out.Reset()
	r.report(fmt.Errorf("list the cluster's nodes: %w", context.Canceled))
	if out.Len() != 0 {
		t.Errorf("a cancelled pass printed %q", out.String())
	}
	r.report(nil)
	if !strings.Contains(out.String(), "reconciled again") {
		t.Errorf("the pass after it did not report the recovery:\n%s", out.String())
	}
}
