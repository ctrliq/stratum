package noderoutes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/ctrliq/stratum/internal/atomicfile"
)

// hostRoute is a route as a host that keeps one per interface holds it.
// Interface identifies the interface the route leaves by, and is never zero
// for a route in the table.
type hostRoute struct {
	Route
	Interface uint64 `json:"interface,omitempty"`
}

// hostRoutes is a routing table that has nowhere to mark a route as this
// package's: Windows keeps no protocol number of the caller's choosing with a
// route.
type hostRoutes interface {
	// list is the table's IPv4 routes.
	list() ([]hostRoute, error)
	// nodeInterface identifies the interface that carries the node IP, which
	// routes to other nodes leave by.
	nodeInterface() (uint64, error)
	// create adds a route, and fails with errRouteExists when the table
	// already holds it.
	create(hostRoute) error
	// remove takes a route out. One that is not there is not an error.
	remove(hostRoute) error
}

var errRouteExists = errors.New("the route already exists")

// ownedFile records the routes this package added on such a host, each with
// the interface it was created on. A route is recorded before it is added and
// forgotten after it is removed, so a stop in between leaves a record without
// a route, never a route without a record.
type ownedFile struct {
	path string
}

func (f ownedFile) load() ([]hostRoute, error) {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var routes []hostRoute
	if err := json.Unmarshal(b, &routes); err != nil {
		return nil, fmt.Errorf("%s: %w", f.path, err)
	}
	return routes, nil
}

func (f ownedFile) save(routes []hostRoute) error {
	b, err := json.Marshal(routes)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(f.path, append(b, '\n'), 0o600)
}

// recordedTable is the Table of a host whose routes are told apart by the
// record of the ones this package added.
type recordedTable struct {
	owned ownedFile
	host  hostRoutes
}

// load reads the record. An entry without an interface was written before
// the interface was recorded, when every route was created on the interface
// that carries the node IP: it is read as on that one.
func (t recordedTable) load() ([]hostRoute, error) {
	routes, err := t.owned.load()
	if err != nil {
		return nil, err
	}
	var nodeIf uint64
	for i := range routes {
		if routes[i].Interface != 0 {
			continue
		}
		if nodeIf == 0 {
			if nodeIf, err = t.host.nodeInterface(); err != nil {
				return nil, err
			}
		}
		routes[i].Interface = nodeIf
	}
	return routes, nil
}

// Owned lists the recorded routes the table still holds, and forgets the
// rest: a route that went without this package removing it is no longer this
// package's, and one like it that appears later is someone else's.
//
// A recorded route that left its interface and is on the one that now
// carries the node IP is still this package's: Windows takes a host's routes
// along when the node IP moves to the adapter of a virtual switch, as it does
// when the pod network is created or removed. The record follows it there.
func (t recordedTable) Owned() ([]Route, error) {
	recorded, err := t.load()
	if err != nil || len(recorded) == 0 {
		return nil, err
	}
	table, err := t.host.list()
	if err != nil {
		return nil, err
	}
	var nodeIf uint64
	present := make([]hostRoute, 0, len(recorded))
	changed := false
	for _, r := range recorded {
		if slices.Contains(table, r) {
			present = append(present, r)
			continue
		}
		changed = true
		if nodeIf == 0 {
			if nodeIf, err = t.host.nodeInterface(); err != nil {
				return nil, err
			}
		}
		moved := hostRoute{Route: r.Route, Interface: nodeIf}
		if slices.Contains(table, moved) && !slices.Contains(recorded, moved) && !slices.Contains(present, moved) {
			present = append(present, moved)
		}
	}
	if changed {
		if err := t.owned.save(present); err != nil {
			return nil, err
		}
	}
	routes := make([]Route, 0, len(present))
	for _, r := range present {
		if !slices.Contains(routes, r.Route) {
			routes = append(routes, r.Route)
		}
	}
	return routes, nil
}

// Add records the route on the interface that carries the node IP, then
// creates it. A route to the range that is already there is someone else's,
// unless the record lists that very route: then a start that stopped between
// the record and the answer created it, and it is kept.
func (t recordedTable) Add(r Route) error {
	nodeIf, err := t.host.nodeInterface()
	if err != nil {
		return err
	}
	recorded, err := t.load()
	if err != nil {
		return err
	}
	table, err := t.host.list()
	if err != nil {
		return err
	}
	want := hostRoute{Route: r, Interface: nodeIf}
	for _, have := range table {
		if have.Dst != r.Dst || slices.Contains(recorded, have) {
			continue
		}
		return inTheWay(have)
	}
	if !slices.Contains(recorded, want) {
		recorded = append(recorded, want)
	}
	// Saved even when nothing was appended: an entry read without its
	// interface is written back with it.
	if err := t.owned.save(recorded); err != nil {
		return err
	}
	if slices.Contains(table, want) {
		return nil
	}
	err = t.host.create(want)
	if err == nil {
		return nil
	}
	if ferr := t.forget(recorded, want); ferr != nil {
		return errors.Join(err, ferr)
	}
	if errors.Is(err, errRouteExists) {
		return inTheWay(want)
	}
	return err
}

// Keep moves a route this package added to the interface that carries the
// node IP, when the address has left the one the route was created on: the
// route still leads to the right node, and no longer by a way that reaches
// it. The new route is there before the old one goes.
func (t recordedTable) Keep(r Route) (bool, error) {
	nodeIf, err := t.host.nodeInterface()
	if err != nil {
		return false, err
	}
	recorded, err := t.load()
	if err != nil {
		return false, err
	}
	stale := slices.DeleteFunc(slices.Clone(recorded), func(o hostRoute) bool { return o.Route != r || o.Interface == nodeIf })
	if len(stale) == 0 {
		return false, nil
	}
	if err := t.Add(r); err != nil {
		return false, err
	}
	if recorded, err = t.load(); err != nil {
		return true, err
	}
	for _, old := range stale {
		if err := t.host.remove(old); err != nil {
			return true, err
		}
		if err := t.forget(recorded, old); err != nil {
			return true, err
		}
		recorded = slices.DeleteFunc(recorded, func(o hostRoute) bool { return o == old })
	}
	return true, nil
}

// Delete removes the route from the interface it was recorded on, and no
// other: a route to the same range through the same node on another
// interface is not this package's.
func (t recordedTable) Delete(r Route) error {
	recorded, err := t.load()
	if err != nil {
		return err
	}
	for _, have := range slices.Clone(recorded) {
		if have.Route != r {
			continue
		}
		if err := t.host.remove(have); err != nil {
			return err
		}
		if err := t.forget(recorded, have); err != nil {
			return err
		}
		recorded = slices.DeleteFunc(recorded, func(o hostRoute) bool { return o == have })
	}
	return nil
}

func (t recordedTable) forget(recorded []hostRoute, r hostRoute) error {
	return t.owned.save(slices.DeleteFunc(slices.Clone(recorded), func(o hostRoute) bool { return o == r }))
}

// inTheWay is the refusal of a route this package did not add, in the words
// the Linux table refuses one with.
func inTheWay(have hostRoute) error {
	return fmt.Errorf("the route %s that stratum did not add is in the way; remove it, or set "+
		"spec.network.windowsNodeRoutes: false if the network routes pod ranges itself", have.Route)
}
