package noderoutes

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func rt(dst, via string) Route {
	return Route{Dst: netip.MustParsePrefix(dst), Via: netip.MustParseAddr(via)}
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
	if got := Routes(nodes, "self"); !slices.Equal(got, want) {
		t.Errorf("Routes = %v, want %v", got, want)
	}
}

func TestRoutesGiveASharedRangeToTheFirstNodeByName(t *testing.T) {
	nodes := []Node{
		{Name: "b", PodCIDRs: []string{"10.245.2.0/24"}, InternalIPs: []string{"192.168.1.2"}},
		{Name: "a", PodCIDRs: []string{"10.245.2.0/24"}, InternalIPs: []string{"192.168.1.1"}},
	}
	want := []Route{rt("10.245.2.0/24", "192.168.1.1")}
	if got := Routes(nodes, ""); !slices.Equal(got, want) {
		t.Errorf("Routes = %v, want %v", got, want)
	}
}

func TestFromNodeReadsTheRangesAndInternalAddresses(t *testing.T) {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "win1"},
		Spec:       corev1.NodeSpec{PodCIDR: "10.245.3.0/24"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeHostName, Address: "win1"},
			{Type: corev1.NodeExternalIP, Address: "203.0.113.9"},
			{Type: corev1.NodeInternalIP, Address: "192.168.1.31"},
		}},
	}
	got := FromNode(n)
	if got.Name != "win1" || !slices.Equal(got.PodCIDRs, []string{"10.245.3.0/24"}) || !slices.Equal(got.InternalIPs, []string{"192.168.1.31"}) {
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

type fakeSource struct {
	nodes      []Node
	nodesErr   error
	enabled    bool
	enabledErr error
	selectors  []string
	asked      int
}

func (f *fakeSource) Nodes(_ context.Context, selector string) ([]Node, error) {
	f.selectors = append(f.selectors, selector)
	return f.nodes, f.nodesErr
}

func (f *fakeSource) Enabled(context.Context) (bool, error) {
	f.asked++
	return f.enabled, f.enabledErr
}

func windowsNode(name, cidr, ip string) Node {
	return Node{Name: name, PodCIDRs: []string{cidr}, InternalIPs: []string{ip}}
}

func TestReconcilerDoesNothingOnAClusterWithNoNodeToRouteTo(t *testing.T) {
	src, table := &fakeSource{enabled: true}, &fakeTable{}
	var out bytes.Buffer
	r := &Reconciler{Self: "linux1", Selector: "kubernetes.io/os=windows", Source: src, Table: table, Out: &out}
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
	r := &Reconciler{Self: "linux1", Source: src, Table: table, Out: &out}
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
	r := &Reconciler{Source: src, Table: table, Out: &bytes.Buffer{}}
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
		r := &Reconciler{Source: src, Table: table, Out: &out}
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
	r := &Reconciler{Source: src, Table: table, Out: &out}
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

// fakeIP answers ip as a kernel would for the routes it is given, each with
// the protocol that added it.
type fakeIP struct {
	routes map[string]string
	calls  []string
}

func (f *fakeIP) run(args ...string) (string, error) {
	line := strings.Join(args, " ")
	f.calls = append(f.calls, line)
	proto := args[len(args)-1]
	switch args[2] {
	case "show":
		var b strings.Builder
		for _, r := range slices.Sorted(func(yield func(string) bool) {
			for r, p := range f.routes {
				if p == proto && !yield(r) {
					return
				}
			}
		}) {
			b.WriteString(r + " dev eth0\n")
		}
		return b.String(), nil
	case "add":
		for r := range f.routes {
			if strings.HasPrefix(r, args[3]+" ") {
				return "", errors.New("ip " + line + ": exit status 2: RTNETLINK answers: File exists")
			}
		}
		f.routes[args[3]+" via "+args[5]] = proto
		return "", nil
	case "del":
		key := args[3] + " via " + args[5]
		if f.routes[key] != proto {
			return "", errors.New("ip " + line + ": exit status 2: RTNETLINK answers: No such process")
		}
		delete(f.routes, key)
		return "", nil
	}
	return "", errors.New("unexpected ip " + line)
}

func TestIPTableOwnsOnlyTheRoutesOfItsProtocol(t *testing.T) {
	ip := &fakeIP{routes: map[string]string{
		"10.245.3.0/24 via 192.168.1.13": "173",
		"10.245.4.0/24 via 192.168.1.14": "173",
		"10.245.6.0/24 via 192.168.1.99": "static",
		"10.50.0.0/16 via 192.168.1.1":   "bgp",
	}}
	table := ipTable{run: ip.run}
	want := []Route{rt("10.245.3.0/24", "192.168.1.33"), rt("10.245.5.0/24", "192.168.1.15"), rt("10.245.6.0/24", "192.168.1.16")}
	_, _, err := Sync(table, want)
	if err == nil || !strings.Contains(err.Error(), "that stratum did not add is in the way") ||
		!strings.Contains(err.Error(), "spec.network.windowsNodeRoutes: false") {
		t.Errorf("Sync err = %v, want the foreign route to 10.245.6.0/24 reported with the setting that turns the routes off", err)
	}
	wantRoutes := map[string]string{
		"10.245.3.0/24 via 192.168.1.33": "173",
		"10.245.5.0/24 via 192.168.1.15": "173",
		"10.245.6.0/24 via 192.168.1.99": "static",
		"10.50.0.0/16 via 192.168.1.1":   "bgp",
	}
	if len(ip.routes) != len(wantRoutes) {
		t.Fatalf("the table holds %v, want %v", ip.routes, wantRoutes)
	}
	for r, p := range wantRoutes {
		if ip.routes[r] != p {
			t.Errorf("route %q has protocol %q, want %q", r, ip.routes[r], p)
		}
	}
	wantCalls := []string{
		"-4 route show proto 173",
		"-4 route del 10.245.3.0/24 via 192.168.1.13 proto 173",
		"-4 route del 10.245.4.0/24 via 192.168.1.14 proto 173",
		"-4 route add 10.245.3.0/24 via 192.168.1.33 proto 173",
		"-4 route add 10.245.5.0/24 via 192.168.1.15 proto 173",
		"-4 route add 10.245.6.0/24 via 192.168.1.16 proto 173",
	}
	if !slices.Equal(ip.calls, wantCalls) {
		t.Errorf("ip was run as\n%s\nwant\n%s", strings.Join(ip.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
}

func TestOwnedFileRecordsForgetsAndIntersects(t *testing.T) {
	f := ownedFile{path: filepath.Join(t.TempDir(), "node-routes.json")}
	a, b := rt("10.245.2.0/24", "192.168.1.12"), rt("10.245.3.0/24", "192.168.1.13")
	if got, err := f.load(); err != nil || got != nil {
		t.Fatalf("a missing record loads as %v, %v", got, err)
	}
	for _, r := range []Route{a, b, a} {
		if err := f.record(r); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := f.load(); !slices.Equal(got, []Route{a, b}) {
		t.Fatalf("recorded %v, want %v", got, []Route{a, b})
	}
	table := []Route{b, rt("0.0.0.0/0", "192.168.1.1"), rt("10.245.2.0/24", "192.168.1.99")}
	if got, err := f.present(table); err != nil || !slices.Equal(got, []Route{b}) {
		t.Errorf("present = %v, %v; want only the recorded route the table still holds", got, err)
	}
	if err := f.forget(a); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.load(); !slices.Equal(got, []Route{b}) {
		t.Errorf("after forgetting one the record holds %v", got)
	}
}
