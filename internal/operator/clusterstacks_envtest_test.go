package operator

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestClusterStackAcrossALeaderChange(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"cp1", "cp2"} {
		if _, err := cs.CoreV1().Nodes().Create(t.Context(), cpNode(n), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	bundles := map[string][]byte{"kept/config.yaml": []byte(configMap("kept", "kube-system"))}
	if _, err := RecordStagedGeneration(t.Context(), cs, StagedGeneration{
		PublicationID: "one", Digest: DigestBundles(bundles), Stacks: []string{"kept"},
	}, ""); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system") + "---\n" + configMap("g2", "kube-system")}
	var hold error
	stack := ClusterStack{Name: "gpu", Render: func(context.Context, *rest.Config) (map[string][]byte, error) {
		if hold != nil {
			return nil, hold
		}
		out := map[string][]byte{}
		for k, v := range files {
			out[k] = []byte(v)
		}
		return out, nil
	}}
	leader := func(node string) *manifestDeployer {
		dir := t.TempDir()
		for rel, data := range bundles {
			writeManifest(t, filepath.Join(dir, rel), string(data))
		}
		d, err := newManifestDeployer(cfg, dir, []ClusterStack{stack})
		if err != nil {
			t.Fatal(err)
		}
		d.node = node
		return d
	}
	exists := func(name string) bool {
		_, err := cs.CoreV1().ConfigMaps("kube-system").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	first := leader("cp1")
	first.reconcileManifests(t.Context(), "", "")
	if !exists("g1") || !exists("g2") {
		t.Fatal("the first leader did not apply the cluster stack")
	}

	files = map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}
	second := leader("cp2")
	second.reconcileManifests(t.Context(), "", "")
	second.reconcileManifests(t.Context(), "", "")
	if exists("g2") {
		t.Fatal("the next leader did not prune what the first leader's cluster stack applied and it no longer renders")
	}

	hold = ErrHoldStack
	files = map[string]string{}
	second.reconcileManifests(t.Context(), "", "")
	if !exists("g1") || !exists("kept") {
		t.Fatal("a held cluster stack lost its objects")
	}
}
