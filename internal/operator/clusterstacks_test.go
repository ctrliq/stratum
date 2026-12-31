package operator

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func renderOf(files map[string]string, err error) func(context.Context, *rest.Config) (map[string][]byte, error) {
	return func(context.Context, *rest.Config) (map[string][]byte, error) {
		if err != nil {
			return nil, err
		}
		out := map[string][]byte{}
		for k, v := range files {
			out[k] = []byte(v)
		}
		return out, nil
	}
}

func withClusterStack(r *manifestReactor, s ClusterStack) {
	r.d.clusterStacks = []ClusterStack{s}
}

func TestClusterStackIsAppliedAndRecordedUnderItsName(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name:    "gpu",
		Render:  renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system") + "---\n" + configMap("g2", "kube-system")}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	for _, name := range []string{"g1", "g2"} {
		if stack, _ := stackLabel(t, assertApplied(t, r, name)[0]); stack != "gpu" {
			t.Errorf("%s: stack label %q, want gpu", name, stack)
		}
	}
	if rec := record(t, r.dir); len(rec["gpu"]) != 2 || len(rec["alpha"]) != 1 {
		t.Fatalf("record %+v, want gpu with g1 and g2 beside alpha", rec)
	}
	if got.Held || got.Err != nil || !slices.Equal(got.Files, []string{"gpu/one.yaml"}) {
		t.Fatalf("outcome %+v, want gpu/one.yaml applied and not held", got)
	}
}

func TestClusterStackReappliesOnlyOnChangeOrResync(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	content := configMap("g1", "kube-system")
	withClusterStack(r, ClusterStack{Name: "gpu", Render: func(context.Context, *rest.Config) (map[string][]byte, error) {
		return map[string][]byte{"gpu/one.yaml": []byte(content)}, nil
	}})
	ctx := context.Background()

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if slices.Contains(r.patchNames(), "g1") {
		t.Fatalf("unchanged cluster stack file re-applied: %v", r.patchNames())
	}

	r.ageLastApply("cluster:gpu/one.yaml", -2*manifestResync)
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")

	r.reset()
	content = configMap("g1", "kube-system") + "  extra: \"1\"\n"
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")
}

func TestHeldClusterStackKeepsItsObjectsWhileOtherStacksPrune(t *testing.T) {
	cases := map[string]struct {
		render  func(context.Context, *rest.Config) (map[string][]byte, error)
		wantErr bool
	}{
		"ErrHoldStack":             {render: renderOf(nil, ErrHoldStack), wantErr: true},
		"a render error":           {render: renderOf(nil, errors.New("bad spec")), wantErr: true},
		"a file it may not return": {render: renderOf(map[string]string{"other/x.yaml": configMap("x", "kube-system")}, nil), wantErr: true},
		"a file that fails to apply": {render: renderOf(map[string]string{
			"gpu/one.yaml": configMap("boom", "kube-system"),
		}, nil), wantErr: true},
		"a file with no objects":      {render: renderOf(map[string]string{"gpu/one.yaml": "# nothing\n"}, nil), wantErr: true},
		"a file that does not decode": {render: renderOf(map[string]string{"gpu/one.yaml": "apiVersion: v1\nmetadata:\n  name: s\n"}, nil), wantErr: true},
		"a Render that panics": {render: func(context.Context, *rest.Config) (map[string][]byte, error) {
			panic("nil map")
		}, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := deployFixture(t, cp("cp1", "10.0.0.11"))
			r.live(t, "alpha", "b")
			r.live(t, "gpu", "g-old")
			seedRecord(t, r.dir, map[string][]objRef{
				"gpu":   {{GVK: "v1,ConfigMap", Namespace: "kube-system", Name: "g-old"}},
				"alpha": {{GVK: "v1,ConfigMap", Namespace: "kube-system", Name: "a"}, {GVK: "v1,ConfigMap", Namespace: "kube-system", Name: "b"}},
			})
			writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
			r.fakeDyn.PrependReactor("patch", "configmaps", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.(clienttesting.PatchActionImpl).GetName() == "boom" {
					return true, nil, apierrors.NewInternalError(errors.New("apply refused"))
				}
				return false, nil, nil
			})
			var got ClusterStackOutcome
			withClusterStack(r, ClusterStack{Name: "gpu", Render: tc.render,
				Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o }})

			r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

			if !slices.Equal(r.deleteNames(), []string{"b"}) {
				t.Fatalf("deletes %v, want only b: the held gpu stack keeps g-old", r.deleteNames())
			}
			if rec := record(t, r.dir); !slices.ContainsFunc(rec["gpu"], func(o objRef) bool { return o.Name == "g-old" }) {
				t.Fatalf("record under gpu %+v, want g-old kept", rec["gpu"])
			}
			if !got.Held || (got.Err != nil) != tc.wantErr || got.Pruned {
				t.Fatalf("outcome %+v, want held and not pruned (error %v)", got, tc.wantErr)
			}
			if slices.Contains(r.patchNames(), "x") {
				t.Fatalf("a file outside the stack's directory was applied: %v", r.patchNames())
			}
		})
	}
}

func TestClusterStackRenderingNothingPrunesItsObjects(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	r.live(t, "gpu", "g-old")
	seedRecord(t, r.dir, map[string][]objRef{"gpu": {{GVK: "v1,ConfigMap", Namespace: "kube-system", Name: "g-old"}}})
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o }})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	if !slices.Equal(r.deleteNames(), []string{"g-old"}) {
		t.Fatalf("deletes %v, want g-old", r.deleteNames())
	}
	if got.Held || !got.Pruned {
		t.Fatalf("outcome %+v, want pruned and not held", got)
	}
}

func TestClusterStackIsNotPrunedWhileADeleteWaitsForARetry(t *testing.T) {
	ctx := context.Background()
	for name, seed := range map[string]func(*testing.T, *manifestReactor){
		"local record": func(t *testing.T, r *manifestReactor) {
			seedRecord(t, r.dir, map[string][]objRef{"gpu": {kubeCM("g-old")}})
		},
		"cluster inventory": func(t *testing.T, r *manifestReactor) {
			seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"gpu": {kubeCM("g-old")}}}})
			if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := deployFixture(t)
			r.live(t, "gpu", "g-old")
			seed(t, r)
			writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
			r.failNextDeleteOf = "g-old"
			var got ClusterStackOutcome
			withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{}, nil),
				Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o }})

			r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
			if got.Held || got.Pruned {
				t.Fatalf("outcome %+v with a failed delete, want neither held nor pruned", got)
			}

			r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
			if !got.Pruned {
				t.Fatalf("outcome %+v after the delete succeeds, want pruned", got)
			}
		})
	}
}

func TestStagedDirectoryNamedForAClusterStackIsSkipped(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	r.live(t, "gpu", "g-old")
	seedRecord(t, r.dir, map[string][]objRef{"gpu": {kubeCM("staged"), kubeCM("g-old")}})
	writeManifest(t, filepath.Join(r.dir, "gpu", "staged.yaml"), configMap("staged", "kube-system"))
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil)})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	if slices.Contains(r.patchNames(), "staged") {
		t.Fatalf("a staged file under the cluster stack's directory was applied: %v", r.patchNames())
	}
	assertApplied(t, r, "g1")
	if !slices.Equal(r.deleteNames(), []string{"g-old"}) {
		t.Fatalf("deletes %v, want only g-old: what the staged file declares is kept", r.deleteNames())
	}
	if rec := record(t, r.dir); !slices.Contains(rec["gpu"], kubeCM("staged")) {
		t.Fatalf("record under gpu %+v, want staged kept", rec["gpu"])
	}
}

func TestHeldClusterStackRecordDoesNotGrow(t *testing.T) {
	ctx := context.Background()
	t.Run("local record", func(t *testing.T) {
		r := deployFixture(t, cp("cp1", "10.0.0.11"))
		seedRecord(t, r.dir, map[string][]objRef{"gpu": {kubeCM("g1"), kubeCM("g-old")}})
		writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
		withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{
			"gpu/one.yaml": configMap("g1", "kube-system"),
			"gpu/two.yaml": "# nothing\n",
		}, nil)})
		for range 4 {
			r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
		}
		if rec := record(t, r.dir); len(rec["gpu"]) != 2 {
			t.Fatalf("record under gpu %+v, want g1 and g-old once each", rec["gpu"])
		}
	})
	t.Run("cluster inventory", func(t *testing.T) {
		r := deployFixture(t)
		seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{
			"cp1": {"gpu": {kubeCM("g-old")}},
			"cp2": {"gpu": {kubeCM("g-old")}},
		}})
		for _, name := range []string{"cp1", "cp2"} {
			if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(name), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
		withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(nil, ErrHoldStack)})
		for range 4 {
			r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
		}
		for node, entry := range clusterInventory(t, r.fakeCs).Nodes {
			if len(entry["gpu"]) != 1 {
				t.Fatalf("%s records %+v under gpu, want g-old once", node, entry["gpu"])
			}
		}
	})
}

func TestClusterStackFileThatReturnsUnchangedIsAppliedAgain(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}
	withClusterStack(r, ClusterStack{Name: "gpu", Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
		return renderOf(files, nil)(ctx, cfg)
	}})
	ctx := context.Background()

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	one := files
	files = map[string]string{}
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if !slices.Equal(r.deleteNames(), []string{"g1"}) {
		t.Fatalf("deletes %v, want g1", r.deleteNames())
	}
	files = one
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g1")
}

func TestClusterStackAppliesItsOtherFilesWhenOneFails(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	r.failNextPatchOf = "g1"
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: renderOf(map[string]string{
			"gpu/one.yaml": configMap("g1", "kube-system"),
			"gpu/two.yaml": configMap("g2", "kube-system"),
		}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})
	ctx := context.Background()

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g2")
	if !got.Held || got.Err == nil || !strings.Contains(got.Err.Error(), "gpu/one.yaml") || !slices.Equal(got.Files, []string{"gpu/two.yaml"}) {
		t.Fatalf("outcome %+v, want held by gpu/one.yaml with gpu/two.yaml applied", got)
	}

	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")
	if got.Held || !got.Pruned {
		t.Fatalf("outcome %+v after the apply succeeds, want not held and pruned", got)
	}
}

// A stack that must land one object before another puts both in one file,
// the first ahead: the network-policy stack's default deny follows the
// allows it must never be without.
func TestClusterStackFileStopsAtTheDocumentThatFails(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	r.failNextPatchOf = "g2"
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: renderOf(map[string]string{
			"gpu/one.yaml": configMap("g1", "kube-system") + "---\n" + configMap("g2", "kube-system") + "---\n" + configMap("g3", "kube-system"),
		}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})
	ctx := context.Background()

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g1")
	if slices.Contains(r.patchNames(), "g3") {
		t.Fatalf("patches %v: g3 was applied though g2, ahead of it in the file, was refused", r.patchNames())
	}
	if !got.Held || got.Err == nil || !strings.Contains(got.Err.Error(), "gpu/one.yaml") {
		t.Fatalf("outcome %+v, want held by gpu/one.yaml", got)
	}

	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if names := r.patchNames(); !slices.Contains(names, "g2") || !slices.Contains(names, "g3") || slices.Index(names, "g2") > slices.Index(names, "g3") {
		t.Fatalf("patches %v on the next pass, want g2 and then g3", names)
	}
}

func TestClusterStackOutcomeNamesNoDocumentBody(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name:    "gpu",
		Render:  renderOf(map[string]string{"gpu/one.yaml": "apiVersion: v1\nmetadata:\n  name: s\nstringData:\n  token: hunter2\n"}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	if got.Err == nil || !strings.Contains(got.Err.Error(), "gpu/one.yaml") || strings.Contains(got.Err.Error(), "hunter2") {
		t.Fatalf("outcome error %v, want gpu/one.yaml named and no document body", got.Err)
	}
}

func TestOneHeldClusterStackDoesNotStopAnother(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	r.live(t, "gpu", "g-old")
	seedRecord(t, r.dir, map[string][]objRef{"bad": {kubeCM("b-old")}, "gpu": {kubeCM("g-old")}})
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	var gpu ClusterStackOutcome
	r.d.clusterStacks = []ClusterStack{
		{Name: "bad", Render: func(context.Context, *rest.Config) (map[string][]byte, error) { panic("nil map") },
			Observe: func(context.Context, *rest.Config, ClusterStackOutcome) { panic("observe") }},
		{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil),
			Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { gpu = o }},
	}

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g1")
	if !slices.Equal(r.deleteNames(), []string{"g-old"}) {
		t.Fatalf("deletes %v, want only g-old: the held stack keeps b-old", r.deleteNames())
	}
	if gpu.Held || !gpu.Pruned {
		t.Fatalf("outcome %+v, want gpu applied and pruned beside a held stack", gpu)
	}
}

func TestClusterStackOnAnUnstagedDirectoryAppliesWithoutPruning(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	seedRecord(t, r.dir, map[string][]objRef{"alpha": {{GVK: "v1,ConfigMap", Namespace: "kube-system", Name: "a"}}})
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o }})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g1")
	if len(r.deletes) != 0 {
		t.Fatalf("an empty, unrecorded directory pruned %v", r.deleteNames())
	}
	if got.Held || got.Pruned {
		t.Fatalf("outcome %+v, want applied without pruning", got)
	}
	if rec := record(t, r.dir); !slices.Contains(rec["gpu"], kubeCM("g1")) || !slices.Contains(rec["alpha"], kubeCM("a")) {
		t.Fatalf("record %+v, want g1 added under gpu and alpha left as it was", rec)
	}
}

func TestClusterStackIsRecordedInTheInventoryOnAPassThatDoesNotPrune(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	handoff := func(name string) inventoryObject {
		return inventoryObject{Resource: schema.GroupResource{Resource: "configmaps"}, Namespace: "kube-system", Name: name}
	}
	seedInventory(t, r.fakeCs, pruneInventory{
		Nodes: map[string]map[string][]objRef{
			"cp1": {"alpha": {kubeCM("a")}},
			"cp2": {"gpu": {kubeCM("g-old")}},
		},
		Unowned: []inventoryObject{handoff("g1"), handoff("loose")},
	})
	for _, name := range []string{"cp1", "cp2"} {
		if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(name), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil)})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	if len(r.deletes) != 0 {
		t.Fatalf("an empty, unrecorded directory pruned %v", r.deleteNames())
	}
	inv := clusterInventory(t, r.fakeCs)
	if !slices.Contains(inv.Nodes[r.d.node]["gpu"], kubeCM("g1")) {
		t.Fatalf("%s records %+v under gpu, want g1", r.d.node, inv.Nodes[r.d.node]["gpu"])
	}
	if !slices.Contains(inv.Nodes["cp1"]["alpha"], kubeCM("a")) || !slices.Contains(inv.Nodes["cp2"]["gpu"], kubeCM("g-old")) {
		t.Fatalf("inventory %+v, want the entries already there kept", inv.Nodes)
	}
	if !slices.Equal(inv.Unowned, []inventoryObject{handoff("loose")}) {
		t.Fatalf("handoffs %+v, want g1 taken back by the stack and loose left", inv.Unowned)
	}
}

func TestCheckClusterStacksRefusesBadRegistrations(t *testing.T) {
	render := renderOf(nil, nil)
	cases := map[string][]ClusterStack{
		"not a label": {{Name: "GPU", Render: render}},
		"bundled":     {{Name: "cilium", Render: render}},
		"no Render":   {{Name: "gpu"}},
		"twice":       {{Name: "gpu", Render: render}, {Name: "gpu", Render: render}},
		// The engine's own stack name is reserved from an importer, and the
		// engine mark does not make any other name the engine's.
		"engine name, importer":     {{Name: "network-policy", Render: render}},
		"engine mark, other name":   {{Engine: true, Name: "gpu", Render: render}},
		"engine mark, bundled name": {{Engine: true, Name: "cilium", Render: render}},
	}
	for name, stacks := range cases {
		if err := CheckClusterStacks(stacks); err == nil {
			t.Errorf("%s: accepted %+v", name, stacks)
		}
	}
	if err := CheckClusterStacks([]ClusterStack{{Engine: true, Name: "network-policy", Render: render}, {Name: "gpu", Render: render}}); err != nil {
		t.Errorf("a valid stack refused: %v", err)
	}
}

func TestClusterStackStateKeysDoNotCollideWithStagedFiles(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil)})
	r.d.now = func() time.Time { return time.Unix(1_800_000_000, 0) }

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	for key := range r.d.state {
		if strings.HasPrefix(key, "cluster:") && key != "cluster:gpu/one.yaml" {
			t.Errorf("unexpected cluster state key %q", key)
		}
	}
	if _, ok := r.stateFor("cluster:gpu/one.yaml"); !ok {
		t.Fatal("no apply state recorded for the cluster stack file")
	}
}

func TestHeldClusterStackKeepsWhatAnyNodeRecordedInTheClusterInventory(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	r.live(t, "alpha", "b")
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{
		"cp1": {"alpha": {kubeCM("a"), kubeCM("b")}},
		"cp2": {"gpu": {kubeCM("g-old")}},
	}})
	for _, name := range []string{"cp1", "cp2"} {
		if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(name), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(nil, ErrHoldStack)})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	if !slices.Equal(r.deleteNames(), []string{"b"}) {
		t.Fatalf("deletes %v, want only b", r.deleteNames())
	}
	if !slices.ContainsFunc(clusterInventory(t, r.fakeCs).union(), func(o objRef) bool { return o.Name == "g-old" }) {
		t.Fatal("the held stack's object left the inventory")
	}
}

func TestClusterStackIsRecordedWhenThePruneStopsBeforeItsRecord(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"alpha": {kubeCM("a")}}}})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	failNodeList := true
	r.fakeCs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failNodeList {
			failNodeList = false
			return true, nil, apierrors.NewInternalError(errors.New("list failed"))
		}
		return false, nil, nil
	})
	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			return renderOf(files, nil)(ctx, cfg)
		},
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if got.Pruned {
		t.Fatalf("outcome %+v with the node list failing, want not pruned", got)
	}
	if rec := clusterInventory(t, r.fakeCs).Nodes[r.d.node]["gpu"]; !slices.Contains(rec, kubeCM("g1")) {
		t.Fatalf("%s records %+v under gpu after a prune that stopped early, want g1", r.d.node, rec)
	}

	files = map[string]string{}
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if !slices.Equal(r.deleteNames(), []string{"g1"}) {
		t.Fatalf("deletes %v once the stack drops g1, want g1", r.deleteNames())
	}
}

func TestStagedFileThatDeclaresNothingInAClusterStacksDirectoryKeepsItsObjects(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	seedRecord(t, r.dir, map[string][]objRef{"gpu": {kubeCM("staged")}})
	writeManifest(t, filepath.Join(r.dir, "gpu", "staged.yaml"), "# being written\n")
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil)})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	assertApplied(t, r, "g1")
	if len(r.deletes) != 0 {
		t.Fatalf("deletes %v, want none while a staged file in the directory declares nothing", r.deleteNames())
	}
}

func TestClusterStackIsNotAppliedWhenItsObjectsCannotBeRecorded(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	seedRecord(t, r.dir, map[string][]objRef{"alpha": {kubeCM("a")}})
	// A directory where the record's temporary file goes makes the write fail.
	blocker := filepath.Join(r.dir, appliedRecordName+".tmp")
	if err := os.Mkdir(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name:    "gpu",
		Render:  renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})
	ctx := context.Background()

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	if slices.Contains(r.patchNames(), "g1") {
		t.Fatalf("patches %v: g1 was applied though its record could not be written", r.patchNames())
	}
	if !got.Held || got.Err == nil || !strings.Contains(got.Err.Error(), "record the objects of gpu/one.yaml") || got.Pruned {
		t.Fatalf("outcome %+v, want held by the record of gpu/one.yaml and not pruned", got)
	}
	if !strings.Contains(logs.String(), "its objects could not be recorded") {
		t.Fatalf("a record write that failed was not logged; logs:\n%s", logs.String())
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")
	if got.Held {
		t.Fatalf("outcome %+v once the record can be written, want not held", got)
	}
}

func TestClusterStackIsNotPrunedWhenTheInventoryWriteFails(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"alpha": {kubeCM("a"), kubeCM("stale")}}}})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	r.fakeCs.PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		// g1 is recorded before it is applied; every write after that fails,
		// the prune's included.
		if slices.Contains(r.patchNames(), "g1") {
			return true, nil, apierrors.NewInternalError(errors.New("update failed"))
		}
		return false, nil, nil
	})
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name:    "gpu",
		Render:  renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	if got.Pruned {
		t.Fatalf("outcome %+v with the inventory write failing, want not pruned", got)
	}
	if rec := clusterInventory(t, r.fakeCs).Nodes[r.d.node]["gpu"]; !slices.Contains(rec, kubeCM("g1")) {
		t.Fatalf("%s records %+v under gpu after the prune's write failed, want g1", r.d.node, rec)
	}
}

func TestClusterStackObjectIsNeverAppliedUnrecorded(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"alpha": {kubeCM("a")}}}})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	failing := true
	r.fakeCs.PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, apierrors.NewInternalError(errors.New("update failed"))
		}
		return false, nil, nil
	})
	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			return renderOf(files, nil)(ctx, cfg)
		},
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if slices.Contains(r.patchNames(), "g1") {
		t.Fatalf("patches %v: g1 was applied on a pass that could record nothing", r.patchNames())
	}
	if !got.Held || got.Pruned {
		t.Fatalf("outcome %+v with every inventory write failing, want held and not pruned", got)
	}

	failing = false
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")
	if rec := clusterInventory(t, r.fakeCs).Nodes[r.d.node]["gpu"]; !slices.Contains(rec, kubeCM("g1")) {
		t.Fatalf("%s records %+v under gpu, want g1", r.d.node, rec)
	}

	files = map[string]string{}
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if !slices.Equal(r.deleteNames(), []string{"g1"}) {
		t.Fatalf("deletes %v once the stack drops g1, want g1", r.deleteNames())
	}
}

func TestClusterStackObjectAppliedBeforeAFailedPruneWriteIsStillPruned(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"alpha": {kubeCM("a")}}}})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	failOnceApplied := true
	r.fakeCs.PrependReactor("update", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failOnceApplied && slices.Contains(r.patchNames(), "g1") {
			return true, nil, apierrors.NewInternalError(errors.New("update failed"))
		}
		return false, nil, nil
	})
	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			return renderOf(files, nil)(ctx, cfg)
		},
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	assertApplied(t, r, "g1")

	failOnceApplied = false
	files = map[string]string{}
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if !slices.Equal(r.deleteNames(), []string{"g1"}) {
		t.Fatalf("deletes %v, want g1: it was applied on a pass whose later inventory writes all failed", r.deleteNames())
	}
}

func TestClusterStackIsNotPrunedWhenTheLocalRecordWriteFails(t *testing.T) {
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	seedRecord(t, r.dir, map[string][]objRef{"alpha": {kubeCM("a")}})
	if err := os.Mkdir(filepath.Join(r.dir, appliedRecordName+".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	var got ClusterStackOutcome
	withClusterStack(r, ClusterStack{
		Name:    "gpu",
		Render:  renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil),
		Observe: func(_ context.Context, _ *rest.Config, o ClusterStackOutcome) { got = o },
	})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	if got.Pruned {
		t.Fatalf("outcome %+v with the record write failing, want not pruned", got)
	}
}

func TestHeldClusterStackDoesNotTakeAnObjectBackFromALooseFile(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	seedInventory(t, r.fakeCs, pruneInventory{Nodes: map[string]map[string][]objRef{r.d.node: {"gpu": {kubeCM("shared")}}}})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(r.dir, "shared.yaml")
	writeManifest(t, loose, configMap("shared", "kube-system"))
	var renderErr error = ErrHoldStack
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			return renderOf(map[string]string{}, renderErr)(ctx, cfg)
		},
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	inv := clusterInventory(t, r.fakeCs)
	if slices.ContainsFunc(inv.union(), func(o objRef) bool { return o.Name == "shared" }) {
		t.Fatalf("the held stack still owns the loose file's object: %+v", inv.Nodes)
	}
	if !slices.ContainsFunc(inv.Unowned, func(o inventoryObject) bool { return o.Name == "shared" }) {
		t.Fatalf("unowned %+v, want the loose file's object handed off", inv.Unowned)
	}

	if err := os.Remove(loose); err != nil {
		t.Fatal(err)
	}
	renderErr = nil
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if len(r.deletes) != 0 {
		t.Fatalf("deletes %v once the hold ends, want none: the object was handed to the loose file", r.deleteNames())
	}
}

func TestClusterStackDoesNotRecordAnObjectWhoseApplyFailed(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t, cp("cp1", "10.0.0.11"))
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	r.failNextPatchOf = "g2"
	files := map[string]string{"gpu/one.yaml": configMap("g1", "kube-system") + "---\n" + configMap("g2", "kube-system")}
	withClusterStack(r, ClusterStack{
		Name: "gpu",
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			return renderOf(files, nil)(ctx, cfg)
		},
	})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	files = map[string]string{}
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if !slices.Equal(r.deleteNames(), []string{"g1"}) {
		t.Fatalf("deletes %v, want only g1: g2 was never applied", r.deleteNames())
	}
}

func TestClusterStackPruneLeavesAnObjectTheStackNeverApplied(t *testing.T) {
	foreign := labelled("v1", "ConfigMap", "kube-system", "foreign", "")
	foreign.SetLabels(nil)
	r := deployFixture(t, cp("cp1", "10.0.0.11"), foreign, labelled("v1", "ConfigMap", "kube-system", "mine", "gpu"))
	seedRecord(t, r.dir, map[string][]objRef{"alpha": {kubeCM("a")}, "gpu": {kubeCM("foreign"), kubeCM("mine")}})
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{}, nil)})

	r.reconcile(context.Background(), "10.0.0.1", "10.0.0.11")

	if !slices.Equal(r.deleteNames(), []string{"mine"}) {
		t.Fatalf("deletes %v, want only mine: foreign is recorded for the stack and does not carry its label", r.deleteNames())
	}
	if rec := readPruneRecord(r.dir)["gpu"]; len(rec) != 0 {
		t.Fatalf("the record still holds %+v under gpu", rec)
	}
}

func TestClusterStackWhoseApplyFailsLeavesALooseFilesHandoff(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	handoff := func(name string) inventoryObject {
		return inventoryObject{Resource: schema.GroupResource{Resource: "configmaps"}, Namespace: "kube-system", Name: name}
	}
	seedInventory(t, r.fakeCs, pruneInventory{
		Nodes:   map[string]map[string][]objRef{r.d.node: {"alpha": {kubeCM("a")}}},
		Unowned: []inventoryObject{handoff("g1")},
	})
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(r.d.node), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
	r.failNextPatchOf = "g1"
	withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{"gpu/one.yaml": configMap("g1", "kube-system")}, nil)})

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

	inv := clusterInventory(t, r.fakeCs)
	if !slices.Equal(inv.Unowned, []inventoryObject{handoff("g1")}) {
		t.Fatalf("handoffs %+v after an apply that failed, want g1 still handed off", inv.Unowned)
	}
	if slices.ContainsFunc(inv.union(), func(o objRef) bool { return o.Name == "g1" }) {
		t.Fatalf("the inventory records g1, which was never applied: %+v", inv.Nodes)
	}

	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if inv := clusterInventory(t, r.fakeCs); len(inv.Unowned) != 0 || !slices.Contains(inv.Nodes[r.d.node]["gpu"], kubeCM("g1")) {
		t.Fatalf("after the apply succeeds: handoffs %+v, record %+v; want g1 taken back and recorded", inv.Unowned, inv.Nodes)
	}
}

func TestClusterStackRefLeftInPlaceDoesNotSettleAnotherStacksRef(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		nodes map[string]map[string][]objRef
	}{
		{name: "one node", nodes: map[string]map[string][]objRef{
			"cp1": {"alpha": {kubeCM("a")}, "gpu": {kubeCM("moved"), kubeCM("foreign")}, "zeta": {kubeCM("moved")}},
			"cp2": {},
		}},
		// Another node's ref authorizes a delete only for a staged stack.
		{name: "different nodes", nodes: map[string]map[string][]objRef{
			"cp1": {"alpha": {kubeCM("a")}, "gpu": {kubeCM("moved"), kubeCM("foreign")}},
			"cp2": {"zeta": {kubeCM("moved")}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := deployFixture(t,
				labelled("v1", "ConfigMap", "kube-system", "moved", "zeta"),
				&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "kube-system", "name": "foreign"}}})
			seedInventory(t, r.fakeCs, pruneInventory{Nodes: tc.nodes})
			for _, name := range []string{"cp1", "cp2"} {
				if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode(name), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			writeManifest(t, filepath.Join(r.dir, "alpha", "a.yaml"), configMap("a", "kube-system"))
			digest := DigestBundles(map[string][]byte{"alpha/a.yaml": []byte(configMap("a", "kube-system"))})
			if _, err := RecordDesiredGeneration(ctx, r.fakeCs, digest, "test", []string{"alpha", "zeta"}); err != nil {
				t.Fatal(err)
			}
			withClusterStack(r, ClusterStack{Name: "gpu", Render: renderOf(map[string]string{}, nil)})

			r.reconcile(ctx, "10.0.0.1", "10.0.0.11")

			if !slices.Equal(r.deleteNames(), []string{"moved"}) {
				t.Fatalf("deletes %v, want only moved: zeta's ref still authorizes its delete, and foreign was never applied", r.deleteNames())
			}
			if left := clusterInventory(t, r.fakeCs).union(); slices.ContainsFunc(left, func(o objRef) bool { return o.Name == "moved" || o.Name == "foreign" }) {
				t.Fatalf("the inventory still records %+v", left)
			}
		})
	}
}
