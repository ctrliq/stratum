package noderoutes

import (
	"errors"
	"fmt"
)

// RemoveOwned deletes every route this package added to table, for a node
// that is being uninstalled, and returns the ones it deleted. It runs once
// the node has stopped, so that nothing adds them again. A host without the
// tool its routes are changed with was never given any.
func RemoveOwned(table Table) ([]Route, error) {
	owned, err := table.Owned()
	if errors.Is(err, errNoRouteTool) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the routes to other nodes' pods: %w", err)
	}
	var removed []Route
	var failed error
	for _, r := range owned {
		if err := table.Delete(r); err != nil {
			failed = errors.Join(failed, fmt.Errorf("remove the route %s: %w", r, err))
			continue
		}
		removed = append(removed, r)
	}
	return removed, failed
}
