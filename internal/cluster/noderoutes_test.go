package cluster

import (
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/version"
)

// TestNodeRoutesClusterIsTheIPv4PodRangeTheNodeKnows: a control plane checks
// routes against the range the cluster recorded, and a worker against the one
// its join line gave it, the default without one.
func TestNodeRoutesClusterIsTheIPv4PodRangeTheNodeKnows(t *testing.T) {
	old := version.NetConfigPath
	version.NetConfigPath = filepath.Join(t.TempDir(), "netconfig")
	t.Cleanup(func() { version.NetConfigPath = old })
	if err := netcfg.Save("10.50.0.0/16,fd00:50::/56", "10.60.0.0/16,fd00:60::/112", ""); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		st   *NodeState
		want string
	}{
		"a control plane":                {&NodeState{Role: "controller", Hostname: "cp1", NodeIP: "192.168.1.10"}, "10.50.0.0/16"},
		"a worker told the range":        {&NodeState{Role: "worker", Hostname: "w1", NodeIP: "192.168.1.10", PodCIDR: "10.70.0.0/16,fd00:70::/56"}, "10.70.0.0/16"},
		"a worker on the default ranges": {&NodeState{Role: "worker", Hostname: "w1", NodeIP: "192.168.1.10"}, netcfg.Default().PodCIDR},
	} {
		c, err := nodeRoutesCluster(tc.st)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.PodCIDR != netip.MustParsePrefix(tc.want) || c.Self != tc.st.NodeName() || c.SelfIP != netip.MustParseAddr("192.168.1.10") {
			t.Errorf("%s: nodeRoutesCluster = %+v, want the pod range %s, the node's name and its address", name, c, tc.want)
		}
	}
	if _, err := nodeRoutesCluster(&NodeState{Role: "worker", Hostname: "w1", NodeIP: "not-an-address"}); err == nil {
		t.Error("a node IP that does not parse was accepted")
	}
}
