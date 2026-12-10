package uninstall

import (
	"bytes"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/noderoutes"
	"github.com/ctrliq/stratum/internal/version"
)

// routeTable is a host routing table that holds routes stratum added and
// routes it did not.
type routeTable struct {
	owned   []noderoutes.Route
	deleted []noderoutes.Route
	failDel error
}

func (t *routeTable) Owned() ([]noderoutes.Route, error) { return slices.Clone(t.owned), nil }
func (t *routeTable) Add(noderoutes.Route) error         { return errors.New("uninstall adds no route") }
func (t *routeTable) Delete(r noderoutes.Route) error {
	if t.failDel != nil {
		return t.failDel
	}
	t.owned = slices.DeleteFunc(t.owned, func(o noderoutes.Route) bool { return o == r })
	t.deleted = append(t.deleted, r)
	return nil
}

func windowsNodeRoute() noderoutes.Route {
	return noderoutes.Route{Dst: netip.MustParsePrefix("10.244.7.0/24"), Via: netip.MustParseAddr("192.0.2.17")}
}

func TestRunRemovesTheNodeRoutesOnceTheNodeHasStopped(t *testing.T) {
	events, fx := runNode(t, "controller")
	table := &routeTable{owned: []noderoutes.Route{windowsNodeRoute()}}
	var out bytes.Buffer
	fx.removeNodeRoutes = func() error {
		*events = append(*events, "remove node routes")
		return removeNodeRoutes(&out, table)
	}
	fx.removeAll = func(path string) error {
		*events = append(*events, "remove "+path)
		return nil
	}
	if err := runUninstall(io.Discard, true, fx); err != nil {
		t.Fatal(err)
	}
	if len(table.owned) != 0 || !slices.Equal(table.deleted, []noderoutes.Route{windowsNodeRoute()}) {
		t.Errorf("the table holds %v after deleting %v; want the route stratum added gone", table.owned, table.deleted)
	}
	if !strings.Contains(out.String(), "10.244.7.0/24 via 192.0.2.17") {
		t.Errorf("the output does not name the route removed: %q", out.String())
	}
	routes := slices.Index(*events, "remove node routes")
	stopped := slices.Index(*events, "teardown datapath")
	state := slices.Index(*events, "remove "+version.DataDir)
	if routes < 0 || stopped < 0 || state < 0 || routes < stopped || routes > state {
		t.Errorf("events = %q; want the routes removed after the node has stopped and before its state", *events)
	}
}

func TestRunReportsANodeRouteItCouldNotRemoveAndStillRemovesTheState(t *testing.T) {
	_, fx := runNode(t, "controller")
	table := &routeTable{owned: []noderoutes.Route{windowsNodeRoute()}, failDel: errors.New("RTNETLINK answers: Operation not permitted")}
	fx.removeNodeRoutes = func() error { return removeNodeRoutes(io.Discard, table) }
	var removed []string
	fx.removeAll = func(path string) error {
		removed = append(removed, path)
		return nil
	}
	err := runUninstall(io.Discard, true, fx)
	if err == nil || !strings.Contains(err.Error(), "host routes") || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("Run = %v, want the route failure reported", err)
	}
	if !slices.Contains(removed, version.DataDir) {
		t.Errorf("removed %q; a route that stayed must not keep the node's state", removed)
	}
}

func TestRunStopsOnAnUnsetNodeRouteEffectBeforeRemovingAnything(t *testing.T) {
	_, fx := runNode(t, "controller")
	fx.removeNodeRoutes = nil
	fx.removeAll = func(path string) error {
		t.Errorf("removed %s with the node-route effect unset", path)
		return nil
	}
	if err := runUninstall(io.Discard, true, fx); !errors.Is(err, errUnsetEffect) {
		t.Fatalf("Run = %v, want the unset-effect sentinel", err)
	}
}
