package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/ha"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/version"
)

type portCheck struct {
	nodeIP, podCIDR string
	role            host.NodePortRole
}

// recordPortChecks redirects the node's paths into a temp dir, stubs the
// host-touching seams runUp reaches, and records every port check.
func recordPortChecks(t *testing.T) (*[]portCheck, string) {
	t.Helper()
	tmp := t.TempDir()
	for _, sw := range []struct {
		p *string
		v string
	}{
		{&version.DataDir, filepath.Join(tmp, "data")},
		{&version.K8sConfDir, filepath.Join(tmp, "config")},
		{&version.EtcdDataDir, filepath.Join(tmp, "etcd")},
		{&startLockPath, filepath.Join(tmp, "start.lock")},
	} {
		old := *sw.p
		*sw.p = sw.v
		t.Cleanup(func() { *sw.p = old })
	}
	oldInstall, oldRunW, oldRunC, oldPrepW, oldPrepC, oldJoin, oldWarn :=
		installUnit, runWorkerFn, runControllerFn, prepareWorkerFn, prepareControllerFn, prepareControlPlaneJoinFn, warnClosedNodePorts
	t.Cleanup(func() {
		installUnit, runWorkerFn, runControllerFn, prepareWorkerFn, prepareControllerFn, prepareControlPlaneJoinFn, warnClosedNodePorts =
			oldInstall, oldRunW, oldRunC, oldPrepW, oldPrepC, oldJoin, oldWarn
	})
	installUnit = func([]string) error { return nil }
	runWorkerFn = func(context.Context, *cluster.NodeState) error { return nil }
	runControllerFn = func(context.Context, *cluster.ClusterConfig, *cluster.NodeState) error { return nil }
	var got []portCheck
	warnClosedNodePorts = func(ip, pod string, role host.NodePortRole) {
		got = append(got, portCheck{ip, pod, role})
	}
	return &got, tmp
}

func recordNetworkManagerChecks(t *testing.T) (*[]string, string) {
	t.Helper()
	_, tmp := recordPortChecks(t)
	old := warnNetworkManagerCarrier
	t.Cleanup(func() { warnNetworkManagerCarrier = old })
	var got []string
	warnNetworkManagerCarrier = func(iface string) { got = append(got, iface) }
	return &got, tmp
}

func TestRunUpChecksNetworkManagerOnARPControlPlanesOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		vip  cluster.VIP
		want []string
	}{
		{"ARP on a set interface", cluster.VIP{Address: "10.0.0.100", Interface: "eth1"}, []string{"eth1"}},
		{"ARP on the default interface", cluster.VIP{Address: "10.0.0.100"}, []string{""}},
		{"BGP", cluster.VIP{Address: "10.0.0.100", BGP: true}, nil},
		{"no VIP", cluster.VIP{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, tmp := recordNetworkManagerChecks(t)
			prepareControllerFn = func(context.Context, *cluster.ClusterConfig, string, *k8sutil.MaintenanceLease, func()) (*cluster.NodeState, error) {
				return &cluster.NodeState{Role: "controller", Hostname: "cp1", NodeIP: "10.0.0.1", PodCIDR: "10.245.0.0/16", VIP: tc.vip}, nil
			}
			if err := runUp(context.Background(), runUpOptions{configPath: writeEmptyConfig(t, tmp)}); err != nil {
				t.Fatalf("runUp() = %v", err)
			}
			if !slices.Equal(*got, tc.want) {
				t.Fatalf("NetworkManager checks %q, want %q", *got, tc.want)
			}
		})
	}
	t.Run("control-plane join", func(t *testing.T) {
		got, tmp := recordNetworkManagerChecks(t)
		prepareControlPlaneJoinFn = func(context.Context, ha.JoinOptions) (*cluster.NodeState, error) {
			return &cluster.NodeState{Role: "controller", Hostname: "cp2", NodeIP: "10.0.0.2", PodCIDR: "10.245.0.0/16",
				VIP: cluster.VIP{Address: "10.0.0.100", Interface: "eth1"}}, nil
		}
		err := runUp(context.Background(), runUpOptions{configPath: writeEmptyConfig(t, tmp), join: "https://10.0.0.11:6443",
			token: "abcdef.0123456789abcdef", caHash: "sha256:" + strings.Repeat("ab", 32), certKey: "k"})
		if err != nil {
			t.Fatalf("runUp(--join) = %v", err)
		}
		if want := []string{"eth1"}; !slices.Equal(*got, want) {
			t.Fatalf("NetworkManager checks %q, want %q", *got, want)
		}
	})
	t.Run("worker", func(t *testing.T) {
		got, _ := recordNetworkManagerChecks(t)
		if err := cluster.SaveState(&cluster.NodeState{Role: "worker", Hostname: "w1", Server: "https://10.0.0.1:6443", NodeIP: "10.0.0.7"}); err != nil {
			t.Fatal(err)
		}
		prepareWorkerFn = func(context.Context, cluster.WorkerOptions) (*cluster.NodeState, error) { return cluster.LoadState() }
		if err := runUp(context.Background(), runUpOptions{worker: true}); err != nil {
			t.Fatalf("runUp(--worker) = %v", err)
		}
		if len(*got) != 0 {
			t.Fatalf("NetworkManager checks %q on a worker, want none", *got)
		}
	})
}

func TestRunUpChecksNodePortsOnEveryStart(t *testing.T) {
	t.Run("worker", func(t *testing.T) {
		got, _ := recordPortChecks(t)
		if err := cluster.SaveState(&cluster.NodeState{Role: "worker", Hostname: "w1", Server: "https://10.0.0.1:6443", NodeIP: "10.0.0.7"}); err != nil {
			t.Fatal(err)
		}
		prepareWorkerFn = func(context.Context, cluster.WorkerOptions) (*cluster.NodeState, error) { return cluster.LoadState() }
		if err := runUp(context.Background(), runUpOptions{worker: true}); err != nil {
			t.Fatalf("runUp(--worker) = %v", err)
		}
		want := []portCheck{{"10.0.0.7", "", host.WorkerPorts}}
		if len(*got) != 1 || (*got)[0] != want[0] {
			t.Fatalf("port checks %v, want %v", *got, want)
		}
	})
	t.Run("control plane", func(t *testing.T) {
		got, tmp := recordPortChecks(t)
		prepareControllerFn = func(context.Context, *cluster.ClusterConfig, string, *k8sutil.MaintenanceLease, func()) (*cluster.NodeState, error) {
			return &cluster.NodeState{Role: "controller", Hostname: "cp1", NodeIP: "10.0.0.1", PodCIDR: "10.245.0.0/16"}, nil
		}
		if err := runUp(context.Background(), runUpOptions{configPath: writeEmptyConfig(t, tmp)}); err != nil {
			t.Fatalf("runUp() = %v", err)
		}
		want := portCheck{"10.0.0.1", "10.245.0.0/16", host.ControlPlanePorts}
		if len(*got) != 1 || (*got)[0] != want {
			t.Fatalf("port checks %v, want [%v]", *got, want)
		}
	})
	t.Run("control-plane join", func(t *testing.T) {
		got, tmp := recordPortChecks(t)
		prepareControlPlaneJoinFn = func(context.Context, ha.JoinOptions) (*cluster.NodeState, error) {
			return &cluster.NodeState{Role: "controller", Hostname: "cp2", NodeIP: "10.0.0.2", PodCIDR: "10.245.0.0/16"}, nil
		}
		err := runUp(context.Background(), runUpOptions{configPath: writeEmptyConfig(t, tmp), join: "https://10.0.0.11:6443",
			token: "abcdef.0123456789abcdef", caHash: "sha256:" + strings.Repeat("ab", 32), certKey: "k"})
		if err != nil {
			t.Fatalf("runUp(--join) = %v", err)
		}
		want := portCheck{"10.0.0.2", "10.245.0.0/16", host.ControlPlanePorts}
		if len(*got) != 1 || (*got)[0] != want {
			t.Fatalf("port checks %v, want [%v]", *got, want)
		}
	})
}
