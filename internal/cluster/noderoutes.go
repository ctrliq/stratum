package cluster

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/noderoutes"
	"github.com/ctrliq/stratum/internal/runtime"
	"github.com/ctrliq/stratum/internal/version"
)

// nodeRoutesTask names the task that keeps this node's host routes for
// Windows workers' pod ranges.
const nodeRoutesTask = "node routes"

// nodeRoutesInterval is how often a node reads the cluster's Nodes for its
// routes while it has a node to route to. nodeRoutesIdleInterval is how often
// it looks for one while it has none, which is every node of a cluster
// without a Windows worker: the first Windows worker's pods wait that long,
// at most, for the other nodes' routes.
const (
	nodeRoutesInterval     = 20 * time.Second
	nodeRoutesIdleInterval = 2 * time.Minute
)

// nodeRoutesLoop reconciles this node's routes until the run ends. It reads
// the cluster with the kubelet's credential, which every node has: a control
// plane needs no more for it than a worker.
func nodeRoutesLoop(st *NodeState) func(context.Context) {
	return func(ctx context.Context) {
		c, err := nodeRoutesCluster(st)
		if err != nil {
			// Nothing here changes while the node runs, and without it no
			// route can be checked: the task idles, as one that returned
			// would only be started again.
			fmt.Fprintf(os.Stderr, "stratum: WARN: node routes: %v; this node keeps no routes to Windows workers' pods\n", err)
			<-ctx.Done()
			return
		}
		(&noderoutes.Reconciler{
			Cluster:      c,
			Selector:     noderoutes.HostSelector,
			Source:       noderoutes.KubeconfigSource(filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig")),
			Table:        noderoutes.HostTable(st.NodeIP),
			Interval:     nodeRoutesInterval,
			IdleInterval: nodeRoutesIdleInterval,
			Out:          os.Stderr,
		}).Run(ctx)
	}
}

// nodeRoutesCluster is what this node's routes are checked against: its name
// and address, and the cluster's IPv4 pod range. A control plane has the
// range on record; a worker has what its join line gave it.
func nodeRoutesCluster(st *NodeState) (noderoutes.Cluster, error) {
	var netc netcfg.Config
	var err error
	if st.Role == "worker" {
		netc, err = runtime.IPv4Network(st)
	} else if netc, err = netcfg.Load(); err != nil {
		err = fmt.Errorf("read this cluster's network config: %w", err)
	}
	if err != nil {
		return noderoutes.Cluster{}, err
	}
	podCIDR, err := netip.ParsePrefix(netcfg.IPv4Of(netc.PodCIDR))
	if err != nil {
		return noderoutes.Cluster{}, fmt.Errorf("the cluster's pod range %q: %w", netc.PodCIDR, err)
	}
	nodeIP, err := netip.ParseAddr(st.NodeIP)
	if err != nil {
		return noderoutes.Cluster{}, fmt.Errorf("this node's saved node IP %q: %w", st.NodeIP, err)
	}
	return noderoutes.Cluster{PodCIDR: podCIDR.Masked(), Self: st.NodeName(), SelfIP: nodeIP}, nil
}
