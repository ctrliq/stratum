//go:build windows

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/runtime"
	"github.com/ctrliq/stratum/internal/supervisor"
	"github.com/ctrliq/stratum/internal/version"
	"github.com/ctrliq/stratum/internal/winnet"
)

// containerdServing reports whether containerd serves its named pipe. A pipe
// whose every instance is taken by a client exists, and says so with
// ERROR_PIPE_BUSY.
func containerdServing(pipe string) bool {
	_, err := os.Stat(pipe)
	return err == nil || errors.Is(err, windows.ERROR_PIPE_BUSY)
}

// importNodeImages does nothing: the payload carries Linux images only, and a
// Windows node pulls what it runs.
func importNodeImages(context.Context) error { return nil }

// addWorkerHostTasks starts the tasks that give a Windows worker its pod
// network and keep its routes to the other nodes' pods.
func addWorkerHostTasks(tasks *runGroup, st *NodeState) {
	tasks.add("pod network", podNetworkTask(st))
	tasks.add(nodeRoutesTask, nodeRoutesLoop(st))
}

// podNetworkTask builds the node's pod network and then idles: the network
// outlives the task, and a run group starts a task that returns again.
func podNetworkTask(st *NodeState) func(context.Context) {
	return func(ctx context.Context) {
		s, err := podNetworkSettings(st)
		if err == nil {
			err = winnet.Run(ctx, s, os.Stdout)
		}
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "stratum: WARN: pod network: %v; the node stays NotReady until it is built\n", err)
			}
			return
		}
		<-ctx.Done()
	}
}

// podNetworkSettings is what st says of the node's pod network. A worker
// records the cluster's ranges only when its join line gave them, and runs on
// the defaults otherwise.
func podNetworkSettings(st *NodeState) (winnet.Settings, error) {
	nodeIP, err := netip.ParseAddr(st.NodeIP)
	if err != nil {
		return winnet.Settings{}, fmt.Errorf("this node's saved node IP %q: %w", st.NodeIP, err)
	}
	dns, err := runtime.ClusterDNSIP(st)
	if err != nil {
		return winnet.Settings{}, err
	}
	netc, err := netcfg.WithDefaults(netcfg.IPv4Of(st.PodCIDR), netcfg.IPv4Of(st.ServiceCIDR))
	if err != nil {
		return winnet.Settings{}, fmt.Errorf("this node's saved pod and service ranges: %w", err)
	}
	return winnet.Settings{
		NodeName:       st.NodeName(),
		NodeIP:         nodeIP,
		ClusterPodCIDR: netc.PodCIDR,
		ServiceCIDR:    netc.ServiceCIDR,
		DNSIP:          dns,
		ClusterDomain:  st.Domain(),
		ConfPath:       filepath.Join(version.WindowsCNIConfDir(), winnet.CNIConfFile),
	}, nil
}

// prepareWorkerHost writes what a Windows worker's own processes read before
// they start: kube-proxy's configuration.
func prepareWorkerHost(st *NodeState) error {
	if err := runtime.WriteWindowsKubeProxyConfig(st, winnet.NetworkName); err != nil {
		return fmt.Errorf("write kube-proxy.conf: %w", err)
	}
	return nil
}

// workerProcesses is what a Windows worker runs beside containerd and the
// kubelet: kube-proxy, as a host process. Linux nodes get Services from
// Cilium, which does not run on Windows. It starts once the pod network
// stands, since its proxier looks the network up by name.
func workerProcesses(*NodeState) []supervisor.Process {
	return []supervisor.Process{{
		Name:    "kube-proxy",
		Path:    version.BinPath("kube-proxy"),
		Args:    []string{"--config=" + runtime.KubeProxyConfigPath()},
		WaitFor: winnet.WaitReady,
	}}
}

// DefaultConfigPath is the declarative config file `stratum up` reads.
const DefaultConfigPath = `C:\ProgramData\stratum\etc\config.yaml`
