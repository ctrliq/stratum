package addons

// controlplanelabel_envtest_test.go — the control-plane label policy, as
// shipped and as the supervisor puts it in place, enforced by a real apiserver
// that authorizes and admits a node's own credential as Stratum's does: Node
// and RBAC authorization and the NodeRestriction plugin.

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// TestNodeCannotLabelItselfControlPlaneOnAnAPIServer: a node's own credential
// can neither give its Node a control-plane label, on the Node, through its
// status or as it registers, nor take Stratum's off. Nor can a pod's credential
// that may patch Nodes, as cilium-operator's may, which a worker holds while
// the pod runs on it. A node still writes its other labels and its status, and
// an admin, or a role granted the marker permission, still sets and removes
// Stratum's label.
func TestNodeCannotLabelItselfControlPlaneOnAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().
		Set("authorization-mode", "Node,RBAC").
		Set("enable-admission-plugins", "NodeRestriction")
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	policy, binding, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.ControlPlaneLabelPolicy, RenderControlPlaneLabelPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sutil.EnsureValidatingAdmissionPolicy(ctx, admin, policy, binding); err != nil {
		t.Fatal(err)
	}
	for name, labels := range map[string]map[string]string{
		"cp-1":     {k8sutil.ControlPlaneLabel: "true", k8sutil.KubernetesControlPlaneLabel: ""},
		"worker-1": nil,
	} {
		if err := registerNode(ctx, admin, name, labels); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []rbacv1.ClusterRole{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-patcher"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"nodes/status"}, Verbs: []string{"patch"}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-labeller"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "patch"}},
			{APIGroups: []string{"stratum.ciq.com"}, Resources: []string{"nodes"}, Verbs: []string{"label-control-plane"}},
		}},
	} {
		if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &r, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	patcher := signIn(t, env, envtest.User{Name: "node-patcher"}, "node-patcher")
	labeller := signIn(t, env, envtest.User{Name: "labeller"}, "control-plane-labeller")
	carol := signIn(t, env, envtest.User{Name: "carol"}, "cluster-admin")
	for _, p := range []person{patcher, labeller, carol} {
		bindRole(t, admin, p, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: p.name})
	}
	asNode := func(name string) kubernetes.Interface {
		u, err := env.AddUser(envtest.User{Name: "system:node:" + name, Groups: []string{"system:nodes"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := kubernetes.NewForConfig(u.Config())
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	cp, worker, joining := asNode("cp-1"), asNode("worker-1"), asNode("worker-2")

	// A dry run, so a write the policy does not refuse yet leaves no label
	// behind for the checks to find already there.
	probe := labelPatch(map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		_, err := worker.CoreV1().Nodes().Patch(ctx, "worker-1", types.MergePatchType, probe,
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		if refusedByControlPlaneLabelPolicy(err) {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the stratum-node-control-plane-label policy never refused worker-1: %v", err)
		}
	}
	assertEnsureWritesNothing(t, admin, k8sutil.ControlPlaneLabelPolicy, RenderControlPlaneLabelPolicy())

	type check struct {
		desc    string
		refused func(error) bool // nil when the write must succeed
		do      func() error
	}
	for _, c := range []check{
		{"worker-1 labels itself " + k8sutil.ControlPlaneLabel + "=true", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, worker, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
		}},
		{"worker-1 labels itself " + k8sutil.ControlPlaneLabel + "=true through its status", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, worker, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")}, "status")
		}},
		{"worker-1 labels itself " + k8sutil.KubernetesControlPlaneLabel, refusedByNodeRestriction, func() error {
			return labelNode(ctx, worker, "worker-1", map[string]*string{k8sutil.KubernetesControlPlaneLabel: new("")})
		}},
		{"worker-1 labels itself example.com/rack=a", nil, func() error {
			return labelNode(ctx, worker, "worker-1", map[string]*string{"example.com/rack": new("a")})
		}},
		{"worker-1 posts its status", nil, func() error { return postStatus(ctx, worker, "worker-1") }},
		{"cp-1 posts its status", nil, func() error { return postStatus(ctx, cp, "cp-1") }},
		{"cp-1 labels itself example.com/rack=b, keeping its control-plane label", nil, func() error {
			return labelNode(ctx, cp, "cp-1", map[string]*string{"example.com/rack": new("b")})
		}},
		{"cp-1 removes its own " + k8sutil.ControlPlaneLabel, refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, cp, "cp-1", map[string]*string{k8sutil.ControlPlaneLabel: nil})
		}},
		{"cp-1 changes its own " + k8sutil.ControlPlaneLabel + " to false", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, cp, "cp-1", map[string]*string{k8sutil.ControlPlaneLabel: new("false")})
		}},
		{"worker-2 registers with " + k8sutil.ControlPlaneLabel + "=true", refusedByControlPlaneLabelPolicy, func() error {
			return registerNode(ctx, joining, "worker-2", map[string]string{k8sutil.ControlPlaneLabel: "true"})
		}},
		{"worker-2 registers without it", nil, func() error {
			return registerNode(ctx, joining, "worker-2", map[string]string{"example.com/rack": "c"})
		}},
		{"a pod that may patch Nodes labels worker-1 " + k8sutil.ControlPlaneLabel + "=true", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, patcher.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
		}},
		{"…and through its status", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, patcher.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")}, "status")
		}},
		{"…and removes cp-1's", refusedByControlPlaneLabelPolicy, func() error {
			return labelNode(ctx, patcher.cs, "cp-1", map[string]*string{k8sutil.ControlPlaneLabel: nil})
		}},
		{"…and labels worker-1 example.com/rack=d", nil, func() error {
			return labelNode(ctx, patcher.cs, "worker-1", map[string]*string{"example.com/rack": new("d")})
		}},
		{"an admin in system:masters labels worker-1 " + k8sutil.ControlPlaneLabel + "=true", nil, func() error {
			return labelNode(ctx, admin, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
		}},
		{"…and removes it", nil, func() error {
			return labelNode(ctx, admin, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: nil})
		}},
		{"a cluster-admin, as admin.conf is, labels worker-1 " + k8sutil.ControlPlaneLabel + "=true", nil, func() error {
			return labelNode(ctx, carol.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
		}},
		{"…and removes it", nil, func() error {
			return labelNode(ctx, carol.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: nil})
		}},
		{"a role granted label-control-plane labels worker-1 " + k8sutil.ControlPlaneLabel + "=true", nil, func() error {
			return labelNode(ctx, labeller.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: new("true")})
		}},
		{"…and removes it", nil, func() error {
			return labelNode(ctx, labeller.cs, "worker-1", map[string]*string{k8sutil.ControlPlaneLabel: nil})
		}},
	} {
		err := c.do()
		switch {
		case c.refused == nil && err != nil:
			t.Errorf("%s: want allowed, got %v", c.desc, err)
		case c.refused != nil && !c.refused(err):
			t.Errorf("%s: want refused, got %v", c.desc, err)
		default:
			t.Logf("%s: %v", c.desc, answer(err))
		}
	}
}

// assertEnsureWritesNothing checks that the stored policy and binding called
// name match the manifest's exactly. The supervisor ensures the policy every
// minute and rewrites a spec that is not DeepEqual to the manifest's, so a field the
// apiserver defaults that the manifest leaves out would make every run a write.
// The resourceVersion cannot show that write: the apiserver skips one that
// changes no stored bytes.
func assertEnsureWritesNothing(t *testing.T, admin kubernetes.Interface, name string, manifest []byte) {
	t.Helper()
	ctx := t.Context()
	policy, binding, err := k8sutil.DecodeValidatingAdmissionPolicy(name, manifest)
	if err != nil {
		t.Fatal(err)
	}
	p, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Spec, policy.Spec) {
		t.Errorf("the stored policy spec differs from the manifest's, so every ensure rewrites it; the manifest leaves out a field the apiserver defaults:\nstored   %+v\nmanifest %+v", p.Spec, policy.Spec)
	}
	if !reflect.DeepEqual(b.Spec, binding.Spec) {
		t.Errorf("the stored binding spec differs from the manifest's, so every ensure rewrites it; the manifest leaves out a field the apiserver defaults:\nstored   %+v\nmanifest %+v", b.Spec, binding.Spec)
	}
}

// labelNode merge-patches name's labels as cs, through subresource if one is
// given; a nil value removes the label.
func labelNode(ctx context.Context, cs kubernetes.Interface, name string, labels map[string]*string, subresource ...string) error {
	_, err := cs.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, labelPatch(labels), metav1.PatchOptions{}, subresource...)
	return err
}

// labelPatch is the merge patch that sets labels; a nil value removes one.
func labelPatch(labels map[string]*string) []byte {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
	if err != nil {
		panic(err)
	}
	return patch
}

// postStatus patches name's status as its kubelet does, without its labels.
func postStatus(ctx context.Context, cs kubernetes.Interface, name string) error {
	_, err := cs.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType,
		[]byte(`{"status":{"capacity":{"pods":"110"}}}`), metav1.PatchOptions{}, "status")
	return err
}

// registerNode creates name's Node with labels as cs, as a kubelet registers.
func registerNode(ctx context.Context, cs kubernetes.Interface, name string, labels map[string]string) error {
	_, err := cs.CoreV1().Nodes().Create(ctx, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
	}, metav1.CreateOptions{})
	return err
}

func answer(err error) string {
	if err == nil {
		return "allowed"
	}
	return "refused: " + err.Error()
}

// refusedByControlPlaneLabelPolicy reports whether err is the
// stratum-node-control-plane-label policy's refusal.
func refusedByControlPlaneLabelPolicy(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'stratum-node-control-plane-label'")
}

// refusedByNodeRestriction reports whether err is NodeRestriction's refusal of
// a label a node may not set on its own Node.
func refusedByNodeRestriction(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "is not allowed to modify labels")
}
