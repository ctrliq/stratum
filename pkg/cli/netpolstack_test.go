package cli

import (
	"testing"

	"github.com/ctrliq/stratum/internal/netpol"
	"github.com/ctrliq/stratum/internal/operator"
	"github.com/ctrliq/stratum/internal/stackpath"
)

// The engine's network-policy stack is one the operator takes beside an
// importer's, and every key the renderer writes is one it accepts from it.
func TestNetworkPolicyStackIsTheEnginesOwn(t *testing.T) {
	s := networkPolicyStack()
	if s.Name != "network-policy" || s.Render == nil || !s.Engine {
		t.Fatalf("networkPolicyStack = %q, Render set %v, Engine %v", s.Name, s.Render != nil, s.Engine)
	}
	if err := operator.CheckClusterStacks([]operator.ClusterStack{s, {Name: "importer", Render: s.Render}}); err != nil {
		t.Fatalf("CheckClusterStacks: %v", err)
	}
	files, hold, err := netpol.Render(netpol.State{CRDsReady: true, SettingsFound: true, DefaultDeny: []string{"tenant-a"},
		Namespaces: map[string]bool{"kube-system": true, "local-path-storage": true, "stratum-dashboard": true, "tenant-a": true}})
	if err != nil || hold || len(files) == 0 {
		t.Fatalf("Render: %d files, hold %v, %v", len(files), hold, err)
	}
	for rel := range files {
		if err := stackpath.CheckEngineIn(s.Name, rel); err != nil {
			t.Errorf("rendered key: %v", err)
		}
	}
}
