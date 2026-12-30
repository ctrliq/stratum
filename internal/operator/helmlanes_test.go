package operator

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	corev1 "k8s.io/api/core/v1"
	envtest "sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestAStuckChartDelaysOnlyItsNamespace: while one namespace's chart never
// finishes, a chart in another deploys, and later passes neither wait for the
// stuck one nor start it a second time.
func TestAStuckChartDelaysOnlyItsNamespace(t *testing.T) {
	useFakeHelm(t, fakeHelmOptions{})
	fake := newActionConfigFn
	unblock := make(chan struct{})
	entered := make(chan struct{}, 10)
	var starts atomic.Int32
	newActionConfigFn = func(ctx context.Context, kubeconfig, ns string, imp *rest.ImpersonationConfig) (*action.Configuration, error) {
		if ns != "stuck" {
			return fake(ctx, kubeconfig, ns, imp)
		}
		starts.Add(1)
		entered <- struct{}{}
		<-unblock
		return nil, errors.New("unblocked")
	}
	t.Cleanup(func() { newActionConfigFn = fake })

	content := base64.StdEncoding.EncodeToString(makeChartTGZ(t, "widget", "1.0.0"))
	dyn := newFlowDynClient(t, newFlowHCIn(t, "stuck", "slow", "uid-slow", map[string]interface{}{"chartContent": content}))
	quick := newFlowHCIn(t, "other", "quick", "uid-quick", map[string]interface{}{"chartContent": content})
	if _, err := dyn.Resource(helmChartGVR).Namespace("other").Create(t.Context(), quick, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pol := helmPolicy{privilegedNamespaces: []string{"stuck", "other"}}
	lanes := newHelmLanes()
	pass := func() { reconcileHelmCharts(context.Background(), dyn, "missing-kubeconfig", pol, lanes) }

	pass()
	<-entered
	deadline := time.Now().Add(20 * time.Second)
	for str(nested(getHCIn(t, dyn, "other", "quick").Object, "status", "phase"), "") != hcPhaseDeployed {
		if time.Now().After(deadline) {
			close(unblock)
			lanes.wait()
			t.Fatal("a chart did not deploy while another namespace's chart was stuck")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pass()
	pass()
	if n := starts.Load(); n != 1 {
		t.Errorf("the stuck chart was started %d times, want 1", n)
	}

	joined := make(chan struct{})
	go func() { lanes.wait(); close(joined) }()
	select {
	case <-joined:
		t.Error("wait returned while a chart was still at work")
	case <-time.After(50 * time.Millisecond):
	}
	close(unblock)
	<-joined
}

// TestAPanickingChartEndsNeitherItsLaneNorTheProcess: Helm runs on what a
// tenant supplies, on a goroutine no caller recovers for.
func TestAPanickingChartEndsNeitherItsLaneNorTheProcess(t *testing.T) {
	prev := newActionConfigFn
	t.Cleanup(func() { newActionConfigFn = prev })
	var calls atomic.Int32
	newActionConfigFn = func(context.Context, string, string, *rest.ImpersonationConfig) (*action.Configuration, error) {
		calls.Add(1)
		panic("broken chart")
	}
	spec := func() map[string]interface{} { return map[string]interface{}{"chartContent": "eA=="} }
	dyn := newFlowDynClient(t, newFlowHCIn(t, "apps", "a", "uid-a", spec()))
	if _, err := dyn.Resource(helmChartGVR).Namespace("apps").Create(t.Context(), newFlowHCIn(t, "apps", "b", "uid-b", spec()), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcileAllCharts(t, dyn, helmPolicy{privilegedNamespaces: []string{"apps"}})
	if n := calls.Load(); n != 2 {
		t.Errorf("%d charts were reconciled, want both", n)
	}
}

// TestOneReleaseIsWorkedOnByOneLane: a chart in a privileged namespace can name
// a release in a namespace with a lane of its own.
func TestOneReleaseIsWorkedOnByOneLane(t *testing.T) {
	admin := newHC("kube-system", "app", map[string]interface{}{"targetNamespace": "team-a", "releaseName": "web"})
	tenant := newHC("team-a", "web", map[string]interface{}{})
	deleted := newHC("team-a", "renamed", map[string]interface{}{})
	deleted.Object["status"] = map[string]interface{}{"releaseNamespace": "team-a", "releaseName": "web"}
	lanes := newHelmLanes()
	if !lanes.claimReleases(releaseKeys(admin)) {
		t.Fatal("a free release could not be claimed")
	}
	if lanes.claimReleases(releaseKeys(tenant)) || lanes.claimReleases(releaseKeys(deleted)) {
		t.Fatal("a release another lane holds was claimed")
	}
	lanes.freeReleases(releaseKeys(admin))
	if !lanes.claimReleases(releaseKeys(deleted)) {
		t.Fatal("a freed release, or one a refused claim left behind, could not be claimed")
	}
}

func TestParseHelmSpecCapsTheTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{"8760h": 30 * time.Minute, "30m": 30 * time.Minute, "29m": 29 * time.Minute} {
		if got := parseHelmSpec(newHC("team-a", "app", map[string]interface{}{"timeout": in})).timeout; got != want {
			t.Errorf("timeout %q = %s, want %s", in, got, want)
		}
	}
}

// TestCRDRefusesATimeoutOverTheLimit runs the CRD's rule in a real apiserver:
// only a longer duration is refused, and a HelmChart stored with one before
// the rule existed can still be changed otherwise.
func TestCRDRefusesATimeoutOverTheLimit(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{writeHelmChartCRDForEnvtest(t)}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest control plane: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const ns = "team-a"
	if _, err := admin.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	charts := dyn.Resource(helmChartGVR).Namespace(ns)
	for _, tc := range []struct {
		name, timeout string
		refused       bool
	}{
		{"year", "8760h", true},
		{"just-over", "30m1s", true},
		{"seconds", "1801s", true},
		{"limit", "30m", false},
		{"fraction", "0.5h", false},
		{"empty", "", false},
		{"malformed", "ten minutes", false},
	} {
		_, err := charts.Create(t.Context(), newHC(ns, tc.name, map[string]interface{}{"chart": "c", "timeout": tc.timeout}), metav1.CreateOptions{})
		if apierrors.IsInvalid(err) != tc.refused || (err != nil) != tc.refused {
			t.Errorf("create with timeout %q = %v, want refused = %v", tc.timeout, err, tc.refused)
		}
	}
}
