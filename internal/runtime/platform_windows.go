//go:build windows

package runtime

import (
	"io"

	"github.com/ctrliq/stratum/internal/nodestate"
)

func ensureConfigWithWriter(io.Writer) (bool, error) { return ensureWindowsConfig() }

func writeKubeletConfig(st *nodestate.NodeState) error { return writeWindowsKubeletConfig(st) }

// WriteCoreDNSUpstream does nothing: CoreDNS runs on Linux nodes only.
func WriteCoreDNSUpstream(*nodestate.NodeState) error { return nil }
