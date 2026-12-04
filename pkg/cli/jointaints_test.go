package cli

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/version"
)

const unverifiedTaint = "stratum.ciq.com/unverified=true:NoSchedule"

// An importer's default taints reach a worker join through the command tree,
// and --no-default-taints keeps them from it.
func TestWithDefaultJoinTaintsReachesTheWorkerJoin(t *testing.T) {
	oldVersion := version.K8sVersion
	version.K8sVersion = "v1.37.1"
	t.Cleanup(func() { version.K8sVersion = oldVersion })
	for name, tc := range map[string]struct {
		opts  []Option
		extra []string
		want  []string
	}{
		"no option":       {},
		"the default":     {opts: []Option{WithDefaultJoinTaints(unverifiedTaint)}, want: []string{unverifiedTaint}},
		"opted out":       {opts: []Option{WithDefaultJoinTaints(unverifiedTaint)}, extra: []string{"--no-default-taints"}},
		"the last option": {opts: []Option{WithDefaultJoinTaints("a:NoSchedule"), WithDefaultJoinTaints(unverifiedTaint)}, want: []string{unverifiedTaint}},
	} {
		t.Run(name, func(t *testing.T) {
			config, call := stubWorkerUp(t, "spec: {}\n", nil)
			root := NewRootCommand(tc.opts...)
			root.SetArgs(append([]string{"up", "--worker", "--config", config, "--server", "https://10.50.0.3:6443",
				"--token", "abcdef.0123456789abcdef", "--discovery-token-ca-cert-hash", "sha256:aa"}, tc.extra...))
			if err := root.Execute(); err != nil {
				t.Fatalf("up = %v", err)
			}
			if !call.called || !reflect.DeepEqual(call.defaultTaints, tc.want) {
				t.Errorf("the join got default taints %v (called %t), want %v", call.defaultTaints, call.called, tc.want)
			}
		})
	}
}

// A restart registers nothing, so it is handed no default taint: one handed
// on would be compared with the taints the worker saved.
func TestWorkerRestartGetsNoDefaultJoinTaints(t *testing.T) {
	saved := &cluster.NodeState{Role: "worker", Hostname: "w1", NodeIP: "10.50.0.4", Server: "https://10.50.0.3:6443"}
	call, err := runUpWorker(t, runUpOptions{defaultJoinTaints: []string{unverifiedTaint}}, "", saved)
	if err != nil {
		t.Fatalf("runUp = %v", err)
	}
	if !call.called || call.defaultTaints != nil || call.node.Taints != nil {
		t.Errorf("restart got default taints %v and taints %v (called %t), want none", call.defaultTaints, call.node.Taints, call.called)
	}
}

// --no-default-taints means something only to a worker join, so a control
// plane and a worker restart refuse it rather than drop it.
func TestUpRefusesNoDefaultTaintsOutsideAWorkerJoin(t *testing.T) {
	for name, o := range map[string]runUpOptions{
		"control plane":      {noDefaultTaints: true},
		"control-plane join": {noDefaultTaints: true, join: "https://10.0.0.11:6443"},
		"worker restart":     {noDefaultTaints: true, worker: true},
	} {
		if err := upFlagConflict(o); err == nil || !strings.Contains(err.Error(), "--no-default-taints is for a --worker join") {
			t.Errorf("%s: upFlagConflict = %v, want --no-default-taints refused", name, err)
		}
	}
	if err := upFlagConflict(runUpOptions{noDefaultTaints: true, worker: true, server: "https://10.50.0.3:6443"}); err != nil {
		t.Errorf("a worker join given --no-default-taints was refused: %v", err)
	}
}

// A default taint no join could register fails every `up`, before the start
// lock is taken, so a build that sets one is caught on its first start.
func TestUpRefusesABadDefaultJoinTaint(t *testing.T) {
	for name, taints := range map[string][]string{
		"no effect":    {"dedicated"},
		"engine-owned": {"stratum.ciq.com/control-plane:NoSchedule"},
		"twice":        {"a=1:NoSchedule", "a=2:NoSchedule"},
	} {
		cfg := rootConfig{}
		WithDefaultJoinTaints(taints...)(&cfg)
		cmd := newUpCommand(cfg)
		if err := cmd.RunE(cmd, nil); err == nil || !strings.Contains(err.Error(), "default join taints") {
			t.Errorf("%s: up = %v, want the default join taints refused", name, err)
		}
		if _, err := os.Stat(startLockPath); !os.IsNotExist(err) {
			t.Errorf("%s: up took the start lock before refusing: %v", name, err)
		}
	}
}

// A join whose default taint would not register is refused before anything
// on the host changes, as a bad --node-taint is.
func TestRunUpJoinAppliesTheDefaultTaintsInItsPreflight(t *testing.T) {
	join := runUpOptions{server: "https://10.50.0.3:6443", token: "abcdef.0123456789abcdef", caHash: "sha256:aa",
		defaultJoinTaints: []string{"dedicated"}}
	call, err := runUpWorker(t, join, "spec: {}\n", nil)
	if err == nil || !strings.Contains(err.Error(), "Nothing on this host was changed") || call.called {
		t.Errorf("runUp = %v (PrepareWorker called %t), want the join refused in its preflight", err, call.called)
	}
	join.noDefaultTaints = true
	if call, err := runUpWorker(t, join, "spec: {}\n", nil); err != nil || !call.called {
		t.Errorf("runUp with --no-default-taints = %v (PrepareWorker called %t), want the join to run", err, call.called)
	}
}
