package cluster

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/ctrliq/stratum/internal/noderoutes"
	"github.com/ctrliq/stratum/internal/version"
)

// nodeRoutesTask names the task that keeps this node's host routes for
// Windows workers' pod ranges.
const nodeRoutesTask = "node routes"

// nodeRoutesInterval is how often a node reads the cluster's Nodes for its
// routes. A new Windows worker is NotReady for longer than this while its pod
// network is built, so its pods wait for no route.
const nodeRoutesInterval = 20 * time.Second

// nodeRoutesLoop reconciles this node's routes until the run ends. It reads
// the cluster with the kubelet's credential, which every node has: a control
// plane needs no more for it than a worker.
func nodeRoutesLoop(st *NodeState) func(context.Context) {
	return func(ctx context.Context) {
		(&noderoutes.Reconciler{
			Self:     st.NodeName(),
			Selector: noderoutes.HostSelector,
			Source:   noderoutes.KubeconfigSource(filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig")),
			Table:    noderoutes.HostTable(st.NodeIP),
			Interval: nodeRoutesInterval,
			Out:      os.Stdout,
		}).Run(ctx)
	}
}
