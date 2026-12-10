//go:build linux

package noderoutes

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/ctrliq/stratum/internal/toolenv"
)

// HostSelector picks the nodes a Linux node routes to: the Windows ones. A
// Linux node's pod range is Cilium's to route.
const HostSelector = "kubernetes.io/os=windows"

// HostTable is this host's routing table, changed through iproute2. A Linux
// node needs no address of its own to add a route, so nodeIP is not read.
func HostTable(nodeIP string) Table { return ipTable{run: runIP} }

// runIP runs ip and returns what it printed, with its complaint in the error.
func runIP(args ...string) (string, error) {
	out, err := toolenv.Cmd(toolenv.Path, "ip", args...).Output()
	var failed *exec.ExitError
	if errors.As(err, &failed) {
		return string(out), fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(failed.Stderr)))
	}
	if errors.Is(err, exec.ErrNotFound) {
		return string(out), fmt.Errorf("ip %s: %w: %w", strings.Join(args, " "), errNoRouteTool, err)
	}
	if err != nil {
		return string(out), fmt.Errorf("ip %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}
