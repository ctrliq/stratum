//go:build windows

package uninstall

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ctrliq/stratum/internal/comps"
	"github.com/ctrliq/stratum/internal/etcddata"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/nodelock"
	"github.com/ctrliq/stratum/internal/noderoutes"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/version"
	"github.com/ctrliq/stratum/internal/winnet"
)

// RunWindows removes a Windows worker from this host, writing its preview,
// progress and warnings to w. Without o.Force it only prints what would be
// removed.
func RunWindows(w io.Writer, o Options) error {
	fx := &winEffects{
		elevated:            host.Elevated,
		acquireNodeLock:     ifInstalled(func() (func(), error) { return nodelock.Acquire("uninstall") }),
		acquireEtcdDataLock: ifInstalled(func() (func(), error) { return etcddata.Lock(version.EtcdDataDir) }),
		service:             host.QueryService,
		supervisorRunning:   comps.SupervisorRunning,
		supervisorStatus:    comps.Status,
		stopSupervised:      comps.Stop,
		startSupervised:     comps.EnableNow,
		ctrRun:              runCtr,
		stopService:         host.StopService,
		removeService:       host.RemoveService,
		removeFirewallRules: host.RemoveFirewallRules,
		removeNetwork:       winnet.Remove,
		removeNodeRoutes: func() error {
			// A record written before routes carried their interface is read
			// against the one that holds the node IP.
			nodeIP := ""
			if st, err := nodestate.LoadState(); err == nil {
				nodeIP = st.NodeIP
			}
			return removeNodeRoutes(w, noderoutes.HostTable(nodeIP))
		},
		nodeMarker:        kubeletNodeMarker,
		loadNodeState:     nodestate.LoadState,
		removeAll:         os.RemoveAll,
		firewallRuleNames: host.WindowsFirewallRuleNames(),
		networkName:       winnet.NetworkName,
	}
	return runWindowsUninstall(w, o.Force, fx)
}

// ifInstalled takes a lock only on a host that still has the directory the
// node's roots and lock files share. Without it nothing can hold the lock,
// and taking it would create the directory again on a host an earlier run
// already cleared.
func ifInstalled(lock func() (func(), error)) func() (func(), error) {
	return func() (func(), error) {
		if _, err := os.Stat(filepath.Dir(version.DataDir)); errors.Is(err, fs.ErrNotExist) {
			return func() {}, nil
		}
		return lock()
	}
}
