package certs

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/ctrliq/stratum/internal/host"
)

// windowsNodeFixture is a worker Node whose kubelet reports Windows.
func windowsNodeFixture(name string) *corev1.Node {
	n := certNodeFixture(name, false)
	n.Status.NodeInfo.OperatingSystem = "windows"
	return n
}

// mixedCluster is this control plane, a second one, a Linux worker and two
// Windows workers.
func mixedCluster(t *testing.T) *fake.Clientset {
	t.Helper()
	objs := append(thisCPNode(t), certNodeFixture("w1", false), windowsNodeFixture("win2"), windowsNodeFixture("win1"))
	return fakeAdminClientset(t, objs...)
}

// refusedUntouched fails unless err is the Windows refusal, naming both
// Windows nodes and the way through, and cs saw no write: no lease taken, no
// Secret staged, no Job created.
func refusedUntouched(t *testing.T, cs *fake.Clientset, err error, command string) {
	t.Helper()
	if !errors.Is(err, ErrWindowsNodes) {
		t.Fatalf("%s on a cluster with Windows nodes = %v, want ErrWindowsNodes", command, err)
	}
	for _, want := range []string{"win1, win2", "nothing has been changed", command, "delete node", "join the Windows nodes back"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is missing %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "w1,") || strings.Contains(err.Error(), "cp2") {
		t.Errorf("the refusal names a Linux node: %v", err)
	}
	for _, a := range cs.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			t.Errorf("the refused run wrote to the cluster: %s %s", v, a.GetResource().Resource)
		}
	}
}

func TestClassifyForCAMarksWindowsNodes(t *testing.T) {
	prep(t)
	nodes, err := classifyForCA(context.Background(), mixedCluster(t))
	if err != nil {
		t.Fatal(err)
	}
	me, _ := host.NodeName()
	want := map[string]bool{me: false, "cp2": false, "w1": false, "win1": true, "win2": true}
	if len(nodes) != len(want) {
		t.Fatalf("classified %d nodes, want %d", len(nodes), len(want))
	}
	for _, n := range nodes {
		if n.Windows != want[n.Name] {
			t.Errorf("%s: Windows = %v, want %v", n.Name, n.Windows, want[n.Name])
		}
	}
}

func TestRefuseWindowsNodesPassesALinuxCluster(t *testing.T) {
	if err := refuseWindowsNodes("stratum certs rotate-ca --cluster", "x", []cnode{{Name: "cp1", IsCP: true}, {Name: "w1"}}); err != nil {
		t.Errorf("a cluster with no Windows node was refused: %v", err)
	}
}

// TestRotateCAClusterRefusesAClusterWithWindowsNodes: every rotation phase
// is a `stratum certs rotate-ca` on each node, which a Windows node does not
// have, so the run refuses before its lease and its first phase instead of
// rotating the CA under the Linux nodes alone.
func TestRotateCAClusterRefusesAClusterWithWindowsNodes(t *testing.T) {
	prep(t)
	cs := mixedCluster(t)
	err := RotateCAClusterContext(context.Background(), io.Discard, CARotateOptions{Quiet: true},
		func() (kubernetes.Interface, error) { return cs, nil })
	refusedUntouched(t, cs, err, "stratum certs rotate-ca --cluster")
}

// TestMigrateKubeletClientCAClusterRefusesAClusterWithWindowsNodes: the
// migration, and its rollback, change what every kubelet trusts, a Windows
// node's included, and cannot run there.
func TestMigrateKubeletClientCAClusterRefusesAClusterWithWindowsNodes(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		prep(t)
		cs := mixedCluster(t)
		err := MigrateKubeletClientCAClusterContext(context.Background(), io.Discard, KubeletCAOptions{Quiet: true, Rollback: rollback},
			func() (kubernetes.Interface, error) { return cs, nil })
		refusedUntouched(t, cs, err, "stratum certs migrate-kubelet-client-ca --cluster")
	}
}

// TestCheckRollbackClusterRefusesAClusterWithWindowsNodes: the check asks no
// node at all when one of them cannot answer.
func TestCheckRollbackClusterRefusesAClusterWithWindowsNodes(t *testing.T) {
	prep(t)
	cs := mixedCluster(t)
	old := runRollbackCheckJob
	t.Cleanup(func() { runRollbackCheckJob = old })
	runRollbackCheckJob = func(_ context.Context, _ io.Writer, _ kubernetes.Interface, n cnode) (int, string, error) {
		t.Errorf("the check ran on %s although the cluster has Windows nodes", n.Name)
		return 0, "", nil
	}
	err := CheckRollbackCluster(context.Background(), io.Discard, func() (kubernetes.Interface, error) { return cs, nil })
	refusedUntouched(t, cs, err, "stratum certs rotate-ca --rollback --check --cluster")
}

// TestEtcdMigrationLeavesWindowsWorkersOut: the etcd-CA migration runs on
// control planes only, so a Windows worker is no part of it and no reason to
// refuse it.
func TestEtcdMigrationLeavesWindowsWorkersOut(t *testing.T) {
	prep(t)
	me, _ := host.NodeName()
	cp := certNodeFixture(me, true)
	cp.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.9"}}
	nodes, err := etcdMigrationNodes(context.Background(), fake.NewSimpleClientset(cp, windowsNodeFixture("win1")), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != me {
		t.Errorf("the migration's nodes = %+v, want this control plane alone", nodes)
	}
}

// TestFinalizePreflightRefusesAWindowsNodeThatJoinedMidRotation: the run
// refuses Windows nodes when it starts, so one seen at finalize joined since
// and ran no phase. The old CA is not dropped under it.
func TestFinalizePreflightRefusesAWindowsNodeThatJoinedMidRotation(t *testing.T) {
	ready := func(n *corev1.Node) *corev1.Node {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		return n
	}
	cs := fake.NewSimpleClientset(ready(certNodeFixture("cp1", true)), ready(windowsNodeFixture("win1")))
	err := FinalizePreflight(context.Background(), io.Discard, cs, []cnode{{Name: "cp1", IsCP: true}})
	if !errors.Is(err, ErrWindowsNodes) {
		t.Fatalf("FinalizePreflight = %v, want ErrWindowsNodes", err)
	}
	for _, want := range []string{"win1", "joined while this rotation was running", "delete node win1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is missing %q: %v", want, err)
		}
	}
}
