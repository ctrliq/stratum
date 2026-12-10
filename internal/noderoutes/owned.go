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

// ownedFile records the routes this package added on a host whose routing
// table has nowhere to mark them: Windows keeps no protocol number of the
// caller's choosing with a route. A route is recorded before it is added and
// forgotten after it is removed, so a stop in between leaves a record without
// a route, never a route without a record.
type ownedFile struct {
	path string
}

func (f ownedFile) load() ([]Route, error) {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var routes []Route
	if err := json.Unmarshal(b, &routes); err != nil {
		return nil, fmt.Errorf("%s: %w", f.path, err)
	}
	return routes, nil
}

func (f ownedFile) save(routes []Route) error {
	b, err := json.Marshal(routes)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(f.path, append(b, '\n'), 0o600)
}

// record adds r to the file, and forget takes it out.
func (f ownedFile) record(r Route) error {
	routes, err := f.load()
	if err != nil || slices.Contains(routes, r) {
		return err
	}
	return f.save(append(routes, r))
}

func (f ownedFile) forget(r Route) error {
	routes, err := f.load()
	if err != nil || !slices.Contains(routes, r) {
		return err
	}
	return f.save(slices.DeleteFunc(routes, func(o Route) bool { return o == r }))
}

// present is the recorded routes that are also in table, the host's routes.
func (f ownedFile) present(table []Route) ([]Route, error) {
	routes, err := f.load()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(routes, func(r Route) bool { return !slices.Contains(table, r) }), nil
}
