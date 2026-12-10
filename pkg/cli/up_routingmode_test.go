package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

// TestWorkerJoinLineCarriesNativeRouting: `token create` prints
// --routing-mode on a cluster that routes natively, which is how a Windows
// worker knows it may join, and prints nothing more on a tunnel-mode cluster.
func TestWorkerJoinLineCarriesNativeRouting(t *testing.T) {
	oldNet, oldCilium := version.NetConfigPath, version.CiliumSettingsPath
	version.NetConfigPath = filepath.Join(t.TempDir(), "netconfig")
	version.CiliumSettingsPath = filepath.Join(t.TempDir(), "cilium.json")
	t.Cleanup(func() { version.NetConfigPath, version.CiliumSettingsPath = oldNet, oldCilium })

	if got, err := workerJoinExtra(); err != nil || got != "" {
		t.Errorf("a tunnel-mode cluster: extra = %q, %v; want none", got, err)
	}
	native := addons.CiliumSettings{NativeRouting: true, IPv4NativeRoutingCIDR: "10.245.0.0/16"}
	if err := os.WriteFile(version.CiliumSettingsPath, native.Encode(), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := workerJoinExtra(); err != nil || got != " --routing-mode 'native'" {
		t.Errorf("a native-routing cluster: extra = %q, %v", got, err)
	}
}

// TestRunUpRefusesAWindowsJoinToATunnelClusterBeforeItStages: the refusal
// comes before the payload is staged, names the setting to change, and does
// not reach a Linux worker.
func TestRunUpRefusesAWindowsJoinToATunnelClusterBeforeItStages(t *testing.T) {
	join := runUpOptions{server: "https://10.50.0.3:6443", token: "abcdef.0123456789abcdef", caHash: "sha256:aa", nodeIP: "10.80.0.4"}
	oldOS := hostOS
	t.Cleanup(func() { hostOS = oldOS })

	hostOS = "windows"
	for _, mode := range []string{"", "tunnel"} {
		o := join
		o.routingMode = mode
		stages, err := runUpWorkerJoinReal(t, o)
		if err == nil || !strings.Contains(err.Error(), "spec.network.cilium.routingMode: native") ||
			!strings.Contains(err.Error(), "Nothing on this host was changed") {
			t.Errorf("a Windows join with --routing-mode %q returned %v", mode, err)
		}
		if n := stages(); n != 0 {
			t.Errorf("the refused join staged the payload %d time(s)", n)
		}
	}
	o := join
	o.routingMode = "native"
	if stages, err := runUpWorkerJoinReal(t, o); err != nil || stages() != 1 {
		t.Errorf("a Windows join to a native-routing cluster: %v, staged %d time(s)", err, stages())
	}

	hostOS = "linux"
	for _, mode := range []string{"", "tunnel", "native"} {
		o := join
		o.routingMode = mode
		if stages, err := runUpWorkerJoinReal(t, o); err != nil || stages() != 1 {
			t.Errorf("a Linux join with --routing-mode %q: %v, staged %d time(s)", mode, err, stages())
		}
	}
	o = join
	o.routingMode = "geneve"
	if _, err := runUpWorkerJoinReal(t, o); err == nil || !strings.Contains(err.Error(), `--routing-mode "geneve" is not tunnel or native`) {
		t.Errorf("an unknown routing mode returned %v", err)
	}
}

// TestUpRefusesRoutingModeWithoutWorker: like the other flags that describe
// the cluster to a worker, a control plane does not read it.
func TestUpRefusesRoutingModeWithoutWorker(t *testing.T) {
	err := upFlagConflict(runUpOptions{routingMode: "native"})
	if err == nil || !strings.Contains(err.Error(), `--routing-mode "native" (spec.network.cilium.routingMode)`) {
		t.Errorf("upFlagConflict = %v, want --routing-mode refused without --worker, naming the config field", err)
	}
	if err := upFlagConflict(runUpOptions{worker: true, server: "https://10.50.0.3:6443", routingMode: "native"}); err != nil {
		t.Errorf("a worker join with --routing-mode was refused: %v", err)
	}
}
