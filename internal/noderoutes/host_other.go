//go:build !linux && !windows

package noderoutes

import "errors"

// HostSelector picks no node: only Linux and Windows hosts run a node.
const HostSelector = "kubernetes.io/os=none"

// HostTable is a table that cannot be read, so a pass changes nothing.
func HostTable(string) Table { return noTable{} }

type noTable struct{}

var errNoTable = errors.New("host routes are kept on Linux and Windows nodes only")

func (noTable) Owned() ([]Route, error) { return nil, errNoTable }
func (noTable) Add(Route) error         { return errNoTable }
func (noTable) Delete(Route) error      { return errNoTable }
