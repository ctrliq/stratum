package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// guardedHost is the API server the stubbed kubeconfig names, which a
// guard must be handed.
const guardedHost = "https://cp1.example:6443"

// runGuardedRelease runs `stratum node <args>` from a root built with opts,
// against stubNodeGate's node and a stubbed kubeconfig, and counts the
// kubeconfig loads.
func runGuardedRelease(t *testing.T, opts []Option, args ...string) (out string, cs *fake.Clientset, loads *int, err error) {
	t.Helper()
	cs, _ = stubNodeGate(t)
	loads = new(int)
	old := nodeGateConfig
	t.Cleanup(func() { nodeGateConfig = old })
	nodeGateConfig = func(string) (*rest.Config, error) { *loads++; return &rest.Config{Host: guardedHost}, nil }

	var buf bytes.Buffer
	root := NewRootCommand(opts...)
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(append([]string{"node"}, args...))
	err = root.ExecuteContext(context.Background())
	return buf.String(), cs, loads, err
}

func guardedNode(t *testing.T, cs *fake.Clientset) *corev1.Node {
	t.Helper()
	n, err := cs.CoreV1().Nodes().Get(context.Background(), "gpu1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func held(n *corev1.Node) bool {
	return len(n.Spec.Taints) == 1 && n.Annotations[k8sutil.VerifiedAnnotation] == ""
}

func guardSaying(refusal string, err error) NodeReleaseGuard {
	return func(context.Context, NodeReleaseContext) (string, error) { return refusal, err }
}

// A build that registers no guard releases as it always did, and never loads
// the kubeconfig a guard would be handed.
func TestNodeReleaseWithoutAGuardIsUnchanged(t *testing.T) {
	out, cs, loads, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(nil)}, "release", "gpu1", "--by", "alice")
	if err != nil {
		t.Fatalf("release: %v\n%s", err, out)
	}
	n := guardedNode(t, cs)
	if len(n.Spec.Taints) != 0 || n.Annotations[k8sutil.VerifiedAnnotation] != "alice@2026-10-31T16:00:00Z" {
		t.Errorf("after release the node is %+v", n)
	}
	if _, forced := n.Annotations[k8sutil.ReleaseForcedAnnotation]; forced || strings.Contains(out, "guard") {
		t.Errorf("an unguarded release recorded or reported a guard:\n%s\n%+v", out, n.Annotations)
	}
	if *loads != 0 {
		t.Errorf("an unguarded release loaded the guard's kubeconfig %d times", *loads)
	}
}

// The guard is handed the node the operator named and a connection through
// the kubeconfig the release acts through.
// A guard that allows the node leaves the release an ordinary one, with or
// without --force.
func TestNodeReleaseGuardAllows(t *testing.T) {
	for _, extra := range [][]string{nil, {"--force"}} {
		var got NodeReleaseContext
		calls := 0
		guard := func(_ context.Context, c NodeReleaseContext) (string, error) {
			calls++
			got = c
			return " ", nil
		}
		out, cs, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, append([]string{"release", "gpu1", "--by", "alice"}, extra...)...)
		if err != nil {
			t.Fatalf("release %v: %v\n%s", extra, err, out)
		}
		if calls != 1 || got.Node != "gpu1" || got.UID != "" || got.Config == nil || got.Config.Host != guardedHost {
			t.Errorf("release %v called the guard %d times with %+v", extra, calls, got)
		}
		n := guardedNode(t, cs)
		if len(n.Spec.Taints) != 0 || n.Annotations[k8sutil.VerifiedAnnotation] == "" {
			t.Errorf("release %v left the node %+v", extra, n)
		}
		if _, forced := n.Annotations[k8sutil.ReleaseForcedAnnotation]; forced || strings.Contains(out, "forced") {
			t.Errorf("release %v of a node the guard allows recorded a forced release:\n%s", extra, out)
		}
	}
}

// A refusal fails the release with the guard's reason and the --force hint,
// and changes nothing.
func TestNodeReleaseGuardRefuses(t *testing.T) {
	guard := guardSaying("gpu1 has no passed hardware certification", nil)
	out, cs, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, "release", "gpu1", "--by", "alice")
	if !errors.Is(err, errNodeReleaseGuarded) {
		t.Fatalf("release = %v, want the guard's refusal\n%s", err, out)
	}
	for _, want := range []string{"gpu1 has no passed hardware certification", "--force", "nothing was changed", k8sutil.ReleaseForcedAnnotation} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %q, want %q in it", err, want)
		}
	}
	if n := guardedNode(t, cs); !held(n) || len(n.Annotations) != 0 {
		t.Errorf("a refused release changed the node: %+v", n)
	}
}

// A guard that cannot decide fails closed: the node stays held.
func TestNodeReleaseGuardErrorFailsClosed(t *testing.T) {
	guard := guardSaying("", errors.New("list certifications: connection refused"))
	out, cs, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, "release", "gpu1", "--by", "alice")
	if !errors.Is(err, errNodeReleaseGuarded) {
		t.Fatalf("release = %v, want it refused\n%s", err, out)
	}
	for _, want := range []string{"could not check the node", "list certifications: connection refused", "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %q, want %q in it", err, want)
		}
	}
	if n := guardedNode(t, cs); !held(n) || len(n.Annotations) != 0 {
		t.Errorf("a release whose guard failed changed the node: %+v", n)
	}
}

// A guard the API server refused its read is a matter of the caller's
// kubeconfig, not of the node: the release names the kubeconfig it acted
// through and who can read, and does not offer --force as the way out.
func TestNodeReleaseGuardRefusedByTheAPIServer(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "example.com", Resource: "certifications"}, "",
		errors.New(`User "alice" cannot list resource "certifications"`))
	const acted, role = "it acted through ", "a user whose role also reads what the release guard checks"
	for name, c := range map[string]struct {
		guards []NodeReleaseGuard
		want   []string
	}{
		"forbidden": {
			[]NodeReleaseGuard{guardSaying("", forbidden)},
			[]string{"could not check the node", `cannot list resource "certifications"`, acted, role, "super-admin.conf"},
		},
		"forbidden, wrapped": {
			[]NodeReleaseGuard{guardSaying("", fmt.Errorf("list certifications: %w", forbidden))},
			[]string{"list certifications: ", acted, role},
		},
		"forbidden beside a refusal": {
			[]NodeReleaseGuard{guardSaying("not certified", nil), guardSaying("", forbidden)},
			[]string{"not certified", acted, role},
		},
		"unauthorized": {
			[]NodeReleaseGuard{guardSaying("", apierrors.NewUnauthorized("Unauthorized"))},
			[]string{"did not accept the credentials in ", "renew an expired certificate"},
		},
	} {
		var opts []Option
		for _, g := range c.guards {
			opts = append(opts, WithNodeReleaseGuard(g))
		}
		out, cs, _, err := runGuardedRelease(t, opts, "release", "gpu1", "--by", "alice", "--kubeconfig", "/home/alice/alice.conf")
		if !errors.Is(err, errNodeReleaseGuarded) {
			t.Fatalf("%s: release = %v, want it refused\n%s", name, err, out)
		}
		for _, want := range append(c.want, "nothing was changed", "/home/alice/alice.conf") {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal = %q, want %q in it", name, err, want)
			}
		}
		if strings.Contains(err.Error(), "--force") {
			t.Errorf("%s: refusal = %q, which offers --force for a read the API server refused", name, err)
		}
		if n := strings.Count(err.Error(), "pass --kubeconfig"); n != 1 {
			t.Errorf("%s: refusal = %q, which gives the kubeconfig remedy %d times", name, err, n)
		}
		if n := guardedNode(t, cs); !held(n) || len(n.Annotations) != 0 {
			t.Errorf("%s: a release whose guard was refused changed the node: %+v", name, n)
		}
	}
}

// A guard that flattens the API server's refusal into text leaves the
// release nothing to tell it by, so it is answered as any other failure.
func TestNodeReleaseGuardRefusalFlattenedToTextOffersForce(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "certifications"}, "", errors.New("no"))
	guard := guardSaying("", fmt.Errorf("list certifications: %v", forbidden))
	_, _, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, "release", "gpu1", "--by", "alice")
	if !errors.Is(err, errNodeReleaseGuarded) || !strings.Contains(err.Error(), "--force") || strings.Contains(err.Error(), "--kubeconfig") {
		t.Errorf("release = %v, want the --force remedy and no kubeconfig one", err)
	}
}

// --force releases past a refusal, and past a guard that could not decide,
// and records who forced it, when, and what the guard said.
func TestNodeReleaseForcePastTheGuardIsRecorded(t *testing.T) {
	for name, c := range map[string]struct {
		guard  NodeReleaseGuard
		reason string
	}{
		"a refusal":                     {guardSaying(" gpu1 has no passed hardware certification\n", nil), "gpu1 has no passed hardware certification"},
		"an error":                      {guardSaying("", errors.New("connection refused")), "the release guard could not check the node: connection refused"},
		"a read the API server refused": {guardSaying("", apierrors.NewUnauthorized("token expired")), "the release guard could not check the node: token expired"},
	} {
		out, cs, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(c.guard)}, "release", "gpu1", "--by", "alice", "--force")
		if err != nil {
			t.Fatalf("%s: forced release: %v\n%s", name, err, out)
		}
		n := guardedNode(t, cs)
		if len(n.Spec.Taints) != 0 || n.Annotations[k8sutil.VerifiedAnnotation] != "alice@2026-10-31T16:00:00Z" {
			t.Errorf("%s: a forced release left the node %+v", name, n)
		}
		if got := n.Annotations[k8sutil.ReleaseForcedAnnotation]; got != "alice@2026-10-31T16:00:00Z" {
			t.Errorf("%s: %s = %q, want alice@2026-10-31T16:00:00Z", name, k8sutil.ReleaseForcedAnnotation, got)
		}
		if got := n.Annotations[k8sutil.ReleaseForcedReasonAnnotation]; got != c.reason {
			t.Errorf("%s: %s = %q, want %q", name, k8sutil.ReleaseForcedReasonAnnotation, got, c.reason)
		}
		if !strings.Contains(out, "forced gpu1 past the release guard") || !strings.Contains(out, "alice") || !strings.Contains(out, c.reason) {
			t.Errorf("%s: a forced release printed:\n%s", name, out)
		}
	}
}

// Every guard must allow the release, and a forced release records what each
// one that did not said.
func TestNodeReleaseAsksEveryGuard(t *testing.T) {
	opts := []Option{
		WithNodeReleaseGuard(guardSaying("", nil)),
		WithNodeReleaseGuard(guardSaying("not certified", nil)),
		WithNodeReleaseGuard(guardSaying("not approved", nil)),
	}
	if out, _, _, err := runGuardedRelease(t, opts, "release", "gpu1", "--by", "alice"); !errors.Is(err, errNodeReleaseGuarded) {
		t.Fatalf("release = %v, want it refused\n%s", err, out)
	}
	out, cs, _, err := runGuardedRelease(t, opts, "release", "gpu1", "--by", "alice", "--force")
	if err != nil {
		t.Fatalf("forced release: %v\n%s", err, out)
	}
	if got := guardedNode(t, cs).Annotations[k8sutil.ReleaseForcedReasonAnnotation]; got != "not certified; not approved" {
		t.Errorf("%s = %q, want both refusals", k8sutil.ReleaseForcedReasonAnnotation, got)
	}
}

// A guarded release that cannot load its kubeconfig refuses even with
// --force: without the guard's answer there is nothing to record.
func TestNodeReleaseGuardNeedsTheKubeconfig(t *testing.T) {
	cs, _ := stubNodeGate(t)
	old := nodeGateConfig
	t.Cleanup(func() { nodeGateConfig = old })
	nodeGateConfig = func(string) (*rest.Config, error) { return nil, errors.New("no kubeconfig") }
	called := false
	guard := func(context.Context, NodeReleaseContext) (string, error) { called = true; return "", nil }

	root := NewRootCommand(WithNodeReleaseGuard(guard))
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"node", "release", "gpu1", "--by", "alice", "--force"})
	if err := root.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "no kubeconfig") {
		t.Errorf("release = %v, want the kubeconfig failure", err)
	}
	if called || !held(guardedNode(t, cs)) {
		t.Error("a release without the kubeconfig called the guard or changed the node")
	}
}

// The guard reads through the kubeconfig the release itself acts through, so
// it is checked against the same person's role.
func TestNodeReleaseGuardReadsThroughTheCallersKubeconfig(t *testing.T) {
	_, _, acted := stubNodeGateKubeconfig(t)
	old := nodeGateConfig
	t.Cleanup(func() { nodeGateConfig = old })
	var loaded []string
	nodeGateConfig = func(path string) (*rest.Config, error) {
		loaded = append(loaded, path)
		return &rest.Config{Host: guardedHost}, nil
	}
	mine := filepath.Join(t.TempDir(), "alice.conf")

	root := NewRootCommand(WithNodeReleaseGuard(guardSaying("", nil)))
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"node", "release", "gpu1", "--by", "alice", "--kubeconfig", mine})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0] != mine || *acted != mine {
		t.Errorf("the guard's config was loaded from %q and the release acted through %q, want both %q", loaded, *acted, mine)
	}
}

// hold is not guarded, and it clears the record of a forced release.
func TestNodeHoldClearsAForcedReleaseRecord(t *testing.T) {
	guard := guardSaying("not certified", nil)
	_, cs, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, "release", "gpu1", "--by", "alice", "--force")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runNode(t, "hold", "gpu1", "--by", "bob", "--reason", "burn-in"); err != nil {
		t.Fatalf("hold: %v\n%s", err, out)
	}
	n := guardedNode(t, cs)
	if n.Annotations[k8sutil.ReleaseForcedAnnotation] != "" || n.Annotations[k8sutil.ReleaseForcedReasonAnnotation] != "" {
		t.Errorf("a hold left the forced-release record: %+v", n.Annotations)
	}
}

// A node deleted and registered again while the guard decides is not the one
// the guard decided about: the release refuses it, forced or not, and leaves
// the new Node held with no record.
func TestNodeReleaseRefusesANodeReplacedWhileTheGuardDecides(t *testing.T) {
	for name, c := range map[string]struct {
		refusal string
		args    []string
	}{
		"allowed": {"", nil},
		"forced":  {"not certified", []string{"--force"}},
	} {
		cs, _ := stubNodeGate(t)
		old := nodeGateConfig
		t.Cleanup(func() { nodeGateConfig = old })
		nodeGateConfig = func(string) (*rest.Config, error) { return &rest.Config{Host: guardedHost}, nil }
		ctx := context.Background()
		register := func(uid types.UID) {
			t.Helper()
			n := guardedNode(t, cs)
			if err := cs.CoreV1().Nodes().Delete(ctx, "gpu1", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			n.UID, n.ResourceVersion = uid, ""
			if _, err := cs.CoreV1().Nodes().Create(ctx, n, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		register("first")
		var asked types.UID
		guard := func(_ context.Context, rc NodeReleaseContext) (string, error) {
			asked = rc.UID
			register("second")
			return c.refusal, nil
		}

		root := NewRootCommand(WithNodeReleaseGuard(guard))
		root.SetOut(new(bytes.Buffer))
		root.SetErr(new(bytes.Buffer))
		root.SetArgs(append([]string{"node", "release", "gpu1", "--by", "alice"}, c.args...))
		if err := root.ExecuteContext(ctx); !errors.Is(err, k8sutil.ErrNodeReplaced) {
			t.Errorf("%s: release = %v, want ErrNodeReplaced", name, err)
		}
		if asked != "first" {
			t.Errorf("%s: the guard was asked about UID %q, want first", name, asked)
		}
		if n := guardedNode(t, cs); n.UID != "second" || !held(n) || len(n.Annotations) != 0 {
			t.Errorf("%s: the replacement node was changed: %+v", name, n)
		}
	}
}

// A guarded release of a node that does not exist fails before a guard runs.
func TestNodeReleaseOfAMissingNodeAsksNoGuard(t *testing.T) {
	called := false
	guard := func(context.Context, NodeReleaseContext) (string, error) { called = true; return "", nil }
	_, _, _, err := runGuardedRelease(t, []Option{WithNodeReleaseGuard(guard)}, "release", "absent", "--by", "alice", "--force")
	if !apierrors.IsNotFound(err) || called {
		t.Errorf("release of a missing node = %v, guard called = %v; want NotFound and no guard call", err, called)
	}
}

// A hold placed while the guard decides is newer than the node the guard
// decided about: the release refuses to undo it, forced or not.
func TestNodeReleaseRefusesAHoldPlacedWhileTheGuardDecides(t *testing.T) {
	for name, c := range map[string]struct {
		refusal string
		args    []string
	}{
		"allowed": {"", nil},
		"forced":  {"not certified", []string{"--force"}},
	} {
		var cs *fake.Clientset
		guard := func(ctx context.Context, _ NodeReleaseContext) (string, error) {
			if err := k8sutil.HoldNode(ctx, cs, "gpu1", "bob", "fan failure", nodeGateNow()); err != nil {
				t.Fatal(err)
			}
			return c.refusal, nil
		}
		cs, _ = stubNodeGate(t)
		old := nodeGateConfig
		t.Cleanup(func() { nodeGateConfig = old })
		nodeGateConfig = func(string) (*rest.Config, error) { return &rest.Config{Host: guardedHost}, nil }

		root := NewRootCommand(WithNodeReleaseGuard(guard))
		root.SetOut(new(bytes.Buffer))
		root.SetErr(new(bytes.Buffer))
		root.SetArgs(append([]string{"node", "release", "gpu1", "--by", "alice"}, c.args...))
		if err := root.ExecuteContext(context.Background()); !errors.Is(err, k8sutil.ErrHeldMeanwhile) {
			t.Errorf("%s: release = %v, want ErrHeldMeanwhile", name, err)
		}
		n := guardedNode(t, cs)
		if !held(n) || n.Annotations[k8sutil.HeldReasonAnnotation] != "fan failure" || n.Annotations[k8sutil.ReleaseForcedAnnotation] != "" {
			t.Errorf("%s: the hold placed meanwhile was undone: %+v", name, n)
		}
	}
}
