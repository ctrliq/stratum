package cli

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/operator"
	"github.com/ctrliq/stratum/internal/version"
)

// stubControlPlaneStart stubs `up` down to the control-plane start, which
// renders the importer stacks into *rendered, and returns the temp dir.
func stubControlPlaneStart(t *testing.T, rendered *map[string][]byte) string {
	t.Helper()
	tmp := t.TempDir()
	for _, sw := range []struct {
		p *string
		v string
	}{
		{&version.DataDir, filepath.Join(tmp, "data")},
		{&version.EtcdDataDir, filepath.Join(tmp, "etcd")},
		{&startLockPath, filepath.Join(tmp, "start.lock")},
		// `up` refuses an unstamped build before it starts, and this test
		// is about the stacks hook reaching that start, not about the
		// stamp, so it runs stamped.
		{&version.K8sVersion, "v1.37.1"},
	} {
		old := *sw.p
		*sw.p = sw.v
		t.Cleanup(func() { *sw.p = old })
	}
	oldInstall, oldRunController, oldPrepare, oldStacks := installUnit, runControllerFn, prepareControllerFn, cluster.ImporterStacks
	t.Cleanup(func() {
		installUnit, runControllerFn, prepareControllerFn, cluster.ImporterStacks = oldInstall, oldRunController, oldPrepare, oldStacks
	})
	old := syscall.Umask(0)
	syscall.Umask(old)
	t.Cleanup(func() { syscall.Umask(old) })

	installUnit = func([]string) error { return nil }
	prepareControllerFn = func(context.Context, *cluster.ClusterConfig, string, *k8sutil.MaintenanceLease, func()) (*cluster.NodeState, error) {
		return &cluster.NodeState{Role: "controller", Hostname: "cp1"}, nil
	}
	runControllerFn = func(context.Context, *cluster.ClusterConfig, *cluster.NodeState) error {
		if cluster.ImporterStacks == nil {
			return errors.New("the control-plane start has no importer stacks")
		}
		var err error
		*rendered, err = cluster.ImporterStacks(cluster.StackContext{ClusterDomain: "d", ServiceCIDR: "c"})
		return err
	}

	return tmp
}

func TestWithStacksReachesTheControlPlaneStart(t *testing.T) {
	var got map[string][]byte
	tmp := stubControlPlaneStart(t, &got)

	var seen StackContext
	root := NewRootCommand(WithStacks(func(c StackContext) (map[string][]byte, error) {
		seen = c
		return map[string][]byte{"addon/a.yaml": []byte("a")}, nil
	}))
	root.SetArgs([]string{"up", "--config", writeEmptyConfig(t, tmp)})
	if err := root.Execute(); err != nil {
		t.Fatalf("up = %v", err)
	}
	if want := map[string][]byte{"addon/a.yaml": []byte("a")}; !maps.EqualFunc(got, want, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Errorf("the start rendered %v, want %v", got, want)
	}
	if want := (StackContext{ClusterDomain: "d", ServiceCIDR: "c"}); seen != want {
		t.Errorf("the importer saw %+v, want %+v", seen, want)
	}
}

func TestUpRefusesAStagedFileUnderAClusterStack(t *testing.T) {
	var got map[string][]byte
	tmp := stubControlPlaneStart(t, &got)

	root := NewRootCommand(
		WithStacks(func(StackContext) (map[string][]byte, error) {
			return map[string][]byte{"addon/a.yaml": []byte("a")}, nil
		}),
		WithClusterStacks(ClusterStack{Name: "addon", Render: func(context.Context, ClusterStackContext) (map[string][]byte, error) {
			return nil, ErrHoldStack
		}}),
	)
	root.SetArgs([]string{"up", "--config", writeEmptyConfig(t, tmp)})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "is a cluster stack") {
		t.Fatalf("up = %v, want the staged file under cluster stack addon refused", err)
	}
}

func TestImporterStacksMergesAndRefusesDuplicates(t *testing.T) {
	if importerStacks(nil) != nil {
		t.Error("no importer stacks must leave the cluster hook unset")
	}
	one := func(rel string) StackFunc {
		return func(StackContext) (map[string][]byte, error) { return map[string][]byte{rel: []byte(rel)}, nil }
	}
	cfg := rootConfig{}
	for _, o := range []Option{WithStacks(one("a/x.yaml")), WithStacks(nil), WithStacks(one("b/x.yaml"))} {
		o(&cfg)
	}
	got, err := importerStacks(cfg.stacks)(cluster.StackContext{})
	if err != nil || len(got) != 2 || string(got["a/x.yaml"]) != "a/x.yaml" || string(got["b/x.yaml"]) != "b/x.yaml" {
		t.Errorf("merged = %v, %v; want both functions' files", got, err)
	}

	if _, err := importerStacks([]StackFunc{one("a/x.yaml"), one("a/x.yaml")})(cluster.StackContext{}); err == nil || !strings.Contains(err.Error(), "a/x.yaml") {
		t.Errorf("a file two functions return = %v, want a refusal naming it", err)
	}
	boom := errors.New("boom")
	failing := func(StackContext) (map[string][]byte, error) { return nil, boom }
	if _, err := importerStacks([]StackFunc{one("a/x.yaml"), failing})(cluster.StackContext{}); !errors.Is(err, boom) {
		t.Errorf("a failing function = %v, want its error", err)
	}
}

func TestWithClusterStacksReachTheOperator(t *testing.T) {
	var observed ClusterStackOutcome
	var observedCfg *rest.Config
	gpu := ClusterStack{
		Name: "gpu",
		Render: func(_ context.Context, c ClusterStackContext) (map[string][]byte, error) {
			if c.Config == nil || c.Config.Host != "https://cp" {
				return nil, errors.New("no operator config")
			}
			return nil, ErrHoldStack
		},
		Observe: func(_ context.Context, c ClusterStackContext, o ClusterStackOutcome) {
			observedCfg, observed = c.Config, o
		},
	}
	oldRun := runOperatorFn
	t.Cleanup(func() { runOperatorFn = oldRun })
	var ops []operator.ClusterStack
	runOperatorFn = func(_ context.Context, o operator.Options) error {
		ops = o.ClusterStacks
		return nil
	}
	root := NewRootCommand(WithClusterStacks(gpu))
	root.SetArgs([]string{"operator"})
	if err := root.Execute(); err != nil {
		t.Fatalf("operator = %v", err)
	}

	// The engine's network-policy stack comes first, and only it is an
	// engine stack: an importer's never is.
	if len(ops) != 2 || ops[0].Name != "network-policy" || !ops[0].Engine || ops[1].Name != "gpu" || ops[1].Engine {
		t.Fatalf("the operator command passed stacks %+v, want the engine's network-policy, then gpu", ops)
	}
	ops = ops[1:]
	rc := &rest.Config{Host: "https://cp"}
	if _, err := ops[0].Render(context.Background(), rc); !errors.Is(err, operator.ErrHoldStack) {
		t.Fatalf("render = %v, want the operator's ErrHoldStack", err)
	}
	ops[0].Observe(context.Background(), rc, operator.ClusterStackOutcome{Files: []string{"gpu/a.yaml"}, Held: true})
	if !observed.Held || len(observed.Files) != 1 {
		t.Fatalf("observed %+v, want the operator's outcome", observed)
	}
	if observedCfg != rc {
		t.Fatalf("Observe saw config %p, want the operator's %p", observedCfg, rc)
	}
}

func TestImporterStacksRefuseAClusterStacksName(t *testing.T) {
	staged := func(StackContext) (map[string][]byte, error) {
		return map[string][]byte{"gpu/x.yaml": []byte("x")}, nil
	}
	_, err := importerStacks([]StackFunc{staged}, ClusterStack{Name: "gpu"})(cluster.StackContext{})
	if err == nil || !strings.Contains(err.Error(), "cluster stack") {
		t.Fatalf("a staged file under a cluster stack = %v, want a refusal", err)
	}
}

func TestUpRefusesABadClusterStack(t *testing.T) {
	render := func(context.Context, ClusterStackContext) (map[string][]byte, error) { return nil, nil }
	cases := map[string][]ClusterStack{
		"no Render":   {{Name: "gpu"}},
		"not a label": {{Name: "GPU", Render: render}},
		"bundled":     {{Name: "cilium", Render: render}},
		"twice":       {{Name: "gpu", Render: render}, {Name: "gpu", Render: render}},
	}
	for name, stacks := range cases {
		cfg := rootConfig{}
		WithClusterStacks(stacks...)(&cfg)
		cmd := newUpCommand(cfg)
		if err := cmd.RunE(cmd, nil); err == nil || !strings.Contains(err.Error(), "cluster stack") {
			t.Errorf("%s: up = %v, want the cluster stack refused", name, err)
		}
	}
}
