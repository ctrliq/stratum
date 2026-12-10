package noderoutes

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func testRoute(dst, via string) Route {
	return Route{Dst: netip.MustParsePrefix(dst), Via: netip.MustParseAddr(via)}
}

func TestRemoveOwnedDeletesOnlyTheRoutesStratumAdded(t *testing.T) {
	a, b := testRoute("10.244.3.0/24", "192.0.2.13"), testRoute("10.244.4.0/24", "192.0.2.14")
	foreign := testRoute("10.99.0.0/16", "192.0.2.1")
	table := &fakeTable{owned: []Route{a, b}, foreign: []Route{foreign}}
	removed, err := RemoveOwned(table)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []Route{a, b}) {
		t.Errorf("removed = %v, want both of stratum's routes", removed)
	}
	if len(table.owned) != 0 || !slices.Equal(table.foreign, []Route{foreign}) {
		t.Errorf("left owned=%v foreign=%v; want none of stratum's and the other route untouched", table.owned, table.foreign)
	}
	if again, err := RemoveOwned(table); err != nil || len(again) != 0 {
		t.Errorf("a second removal = %v, %v; want nothing left to do", again, err)
	}
}

func TestRemoveOwnedOnLinuxDeletesByTheProtocolTag(t *testing.T) {
	var ran []string
	table := ipTable{run: func(args ...string) (string, error) {
		ran = append(ran, strings.Join(args, " "))
		if args[2] == "show" {
			return "10.244.3.0/24 via 192.0.2.13 dev eth0\n10.244.4.0/24 via 192.0.2.14 dev eth0\n", nil
		}
		return "", nil
	}}
	removed, err := RemoveOwned(table)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-4 route show proto 173",
		"-4 route del 10.244.3.0/24 via 192.0.2.13 proto 173",
		"-4 route del 10.244.4.0/24 via 192.0.2.14 proto 173",
	}
	if !slices.Equal(ran, want) {
		t.Errorf("ip ran %q, want %q", ran, want)
	}
	if len(removed) != 2 {
		t.Errorf("removed = %v, want two routes", removed)
	}
}

func TestRemoveOwnedOnWindowsDeletesWhatTheRecordListsAndEmptiesIt(t *testing.T) {
	mine, theirs := testRoute("10.244.3.0/24", "192.0.2.13"), testRoute("10.99.0.0/16", "192.0.2.1")
	host := &fakeHost{nodeIf: 7, routes: []hostRoute{on(mine, 7), on(theirs, 7)}}
	table, record := recorded(t, host)
	if err := table.owned.save([]hostRoute{on(mine, 7)}); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveOwned(table)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []Route{mine}) {
		t.Errorf("removed = %v, want the recorded route", removed)
	}
	if !slices.Equal(host.routes, []hostRoute{on(theirs, 7)}) {
		t.Errorf("the table holds %v, want only the route stratum did not add", host.routes)
	}
	if left := record(); len(left) != 0 {
		t.Errorf("the record still lists %v", left)
	}
}

func TestRemoveOwnedWithoutTheRouteToolHasNothingToRemove(t *testing.T) {
	table := &fakeTable{listErr: fmt.Errorf("ip -4 route show proto 173: %w", errNoRouteTool)}
	if removed, err := RemoveOwned(table); err != nil || removed != nil {
		t.Errorf("RemoveOwned = %v, %v; want nothing and no error", removed, err)
	}
}

func TestRemoveOwnedReportsARouteItCouldNotDeleteAndGoesOn(t *testing.T) {
	a, b := testRoute("10.244.3.0/24", "192.0.2.13"), testRoute("10.244.4.0/24", "192.0.2.14")
	table := &failingDelete{fakeTable: fakeTable{owned: []Route{a, b}}, fail: a}
	removed, err := RemoveOwned(table)
	if err == nil || !strings.Contains(err.Error(), a.String()) {
		t.Errorf("err = %v, want it to name the route that stayed", err)
	}
	if !slices.Equal(removed, []Route{b}) {
		t.Errorf("removed = %v, want the other route still removed", removed)
	}
	if _, err := RemoveOwned(&fakeTable{listErr: errors.New("boom")}); err == nil {
		t.Error("a table that cannot be read was taken for an empty one")
	}
}

type failingDelete struct {
	fakeTable
	fail Route
}

func (f *failingDelete) Delete(r Route) error {
	if r == f.fail {
		return errors.New("permission denied")
	}
	return f.fakeTable.Delete(r)
}
