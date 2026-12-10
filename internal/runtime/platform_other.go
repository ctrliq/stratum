//go:build !windows

package runtime

import (
	"io"

	"github.com/ctrliq/stratum/internal/nodestate"
)

func ensureConfigWithWriter(w io.Writer) (bool, error) { return ensureLinuxConfig(w) }

func writeKubeletConfig(st *nodestate.NodeState) error { return writeLinuxKubeletConfig(st) }

// WriteCoreDNSUpstream writes or removes the file this node's CoreDNS pods
// forward through.
func WriteCoreDNSUpstream(st *nodestate.NodeState) error { return writeLinuxCoreDNSUpstream(st) }
