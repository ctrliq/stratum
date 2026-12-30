package addons

// ciliumlease_envtest_test.go — the Cilium agent's Lease policy, as shipped and
// as the supervisor puts it in place, enforced by a real apiserver on a real
// token of the agent's ServiceAccount, under the ClusterRole Stratum ships.

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// TestCiliumAgentWritesOnlyItsL2LeasesOnAnAPIServer: root on a worker holds the
// Cilium agent's token, which RBAC lets write every Lease. With the policy it
// can neither create, take over nor delete the VIP's lease, a maintenance
// lease, a leader election or a node's heartbeat, while it still runs an L2
// announcement election, and every other identity still writes its own leases.
func TestCiliumAgentWritesOnlyItsL2LeasesOnAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Set("authorization-mode", "Node,RBAC")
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

	installCiliumAgentRBAC(t, admin)
	agent := serviceAccountClient(t, cfg, admin, "kube-system", "cilium")
	other := serviceAccountClient(t, cfg, admin, "kube-system", "other")
	namesake := serviceAccountClient(t, cfg, admin, "default", "cilium")

	held := []struct{ namespace, name string }{
		{"kube-system", "plndr-cp-lock"},
		{"kube-system", "stratum-cluster-maintenance"},
		{"kube-system", "stratum-cluster-upgrade"},
		{"kube-system", "kube-controller-manager"},
		{"kube-system", "kube-scheduler"},
		{"kube-system", "cilium-operator-resource-lock"},
		{"kube-system", "cilium-l2announce"},
		{"kube-node-lease", "worker-2"},
		{"default", "cilium-l2announce-default.web"},
	}
	for _, l := range held {
		if err := createLease(ctx, admin, l.namespace, l.name, "owner"); err != nil {
			t.Fatal(err)
		}
	}

	// RBAC alone lets the agent take each of them. Without this, a refusal below
	// could be RBAC's and prove nothing about the policy.
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		err := takeLease(ctx, agent, "kube-node-lease", "worker-2", metav1.DryRunAll)
		if err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the shipped ClusterRole never let the agent write a lease: %v", err)
		}
	}

	policy, binding, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.CiliumLeasePolicy, RenderCiliumLeasePolicy())
	if err != nil {
		t.Fatal(err)
	}
	ensure := func() {
		t.Helper()
		if err := k8sutil.EnsureValidatingAdmissionPolicy(ctx, admin, policy.DeepCopy(), binding.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	policies := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	bindings := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()

	// The supervisor also restores a policy somebody edited and a binding
	// somebody deleted.
	ensure()
	edited, err := policies.Get(ctx, k8sutil.CiliumLeasePolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	edited.Spec.Validations[0].Expression = "true"
	if _, err := policies.Update(ctx, edited, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := bindings.Delete(ctx, k8sutil.CiliumLeasePolicy, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	ensure()

	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		err := takeLease(ctx, agent, "kube-system", "plndr-cp-lock", metav1.DryRunAll)
		if refusedByCiliumLeasePolicy(err) {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the %s policy never refused the agent: %v", k8sutil.CiliumLeasePolicy, err)
		}
	}
	// A field the apiserver defaults that the manifest leaves out would make
	// every ensure a write.
	p, err := policies.Get(ctx, k8sutil.CiliumLeasePolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Spec, policy.Spec) {
		t.Errorf("the stored policy spec differs from the manifest's:\nstored   %+v\nmanifest %+v", p.Spec, policy.Spec)
	}
	b, err := bindings.Get(ctx, k8sutil.CiliumLeasePolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(b.Spec, binding.Spec) {
		t.Errorf("the stored binding spec differs from the manifest's:\nstored   %+v\nmanifest %+v", b.Spec, binding.Spec)
	}

	for _, l := range held {
		what := l.namespace + "/" + l.name
		if err := takeLease(ctx, agent, l.namespace, l.name); !refusedByCiliumLeasePolicy(err) {
			t.Errorf("the agent takes over %s: want refused, got %v", what, err)
		}
		if err := agent.CoordinationV1().Leases(l.namespace).Delete(ctx, l.name, metav1.DeleteOptions{}); !refusedByCiliumLeasePolicy(err) {
			t.Errorf("the agent deletes %s: want refused, got %v", what, err)
		}
		got, err := admin.CoordinationV1().Leases(l.namespace).Get(ctx, l.name, metav1.GetOptions{})
		if err != nil {
			t.Errorf("read %s back: %v", what, err)
		} else if *got.Spec.HolderIdentity != "owner" {
			t.Errorf("%s is held by %q after the agent's attempts, want owner", what, *got.Spec.HolderIdentity)
		}
		if err := admin.CoordinationV1().Leases(l.namespace).Delete(ctx, l.name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := createLease(ctx, agent, l.namespace, l.name, "attacker"); !refusedByCiliumLeasePolicy(err) {
			t.Errorf("the agent creates %s: want refused, got %v", what, err)
		}
	}
	generated := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{GenerateName: "stratum-"}}
	if _, err := agent.CoordinationV1().Leases("kube-system").Create(ctx, generated, metav1.CreateOptions{}); !refusedByCiliumLeasePolicy(err) {
		t.Errorf("the agent creates a lease with a generated name: want refused, got %v", err)
	}

	const l2 = "cilium-l2announce-default.web"
	for _, step := range []struct {
		what string
		do   func() error
	}{
		{"creates", func() error { return createLease(ctx, agent, "kube-system", l2, "worker-1") }},
		{"renews or takes over", func() error { return takeLease(ctx, agent, "kube-system", l2) }},
		{"deletes", func() error {
			return agent.CoordinationV1().Leases("kube-system").Delete(ctx, l2, metav1.DeleteOptions{})
		}},
	} {
		if err := step.do(); err != nil {
			t.Errorf("the agent %s %s: want allowed, got %v", step.what, l2, err)
		}
	}

	for who, cs := range map[string]kubernetes.Interface{"an admin": admin, "another ServiceAccount": other, "a ServiceAccount named cilium elsewhere": namesake} {
		for _, do := range []func() error{
			func() error { return createLease(ctx, cs, "kube-system", "plndr-cp-lock", "owner") },
			func() error { return takeLease(ctx, cs, "kube-system", "plndr-cp-lock") },
			func() error {
				return cs.CoordinationV1().Leases("kube-system").Delete(ctx, "plndr-cp-lock", metav1.DeleteOptions{})
			},
		} {
			if err := do(); err != nil {
				t.Errorf("%s writes plndr-cp-lock: want allowed, got %v", who, err)
			}
		}
	}
}

// installCiliumAgentRBAC creates the agent's ServiceAccount and the ClusterRole
// and binding Stratum ships, and binds two other ServiceAccounts to the same
// role.
func installCiliumAgentRBAC(t *testing.T, admin kubernetes.Interface) {
	t.Helper()
	ctx := t.Context()
	objs := decodeAll(t, ciliumKPRTrueYAML)
	var role rbacv1.ClusterRole
	var binding rbacv1.ClusterRoleBinding
	for kind, into := range map[string]any{"ClusterRole": &role, "ClusterRoleBinding": &binding} {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findObject(t, objs, kind, "cilium").Object, into); err != nil {
			t.Fatal(err)
		}
	}
	binding.Subjects = append(binding.Subjects,
		rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "kube-system", Name: "other"},
		rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "default", Name: "cilium"})
	if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// serviceAccountClient creates a ServiceAccount and signs in with a token the
// apiserver issues for it, as a pod does.
func serviceAccountClient(t *testing.T, cfg *rest.Config, admin kubernetes.Interface, namespace, name string) kubernetes.Interface {
	t.Helper()
	ctx := t.Context()
	accounts := admin.CoreV1().ServiceAccounts(namespace)
	if _, err := accounts.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	token, err := accounts.CreateToken(ctx, name, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := rest.AnonymousClientConfig(cfg)
	c.BearerToken = token.Status.Token
	cs, err := kubernetes.NewForConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func createLease(ctx context.Context, cs kubernetes.Interface, namespace, name, holder string) error {
	_, err := cs.CoordinationV1().Leases(namespace).Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder},
	}, metav1.CreateOptions{})
	return err
}

// takeLease replaces the lease's holder, as `kubectl replace` does.
func takeLease(ctx context.Context, cs kubernetes.Interface, namespace, name string, dryRun ...string) error {
	l, err := cs.CoordinationV1().Leases(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the lease: %w", err)
	}
	l.Spec.HolderIdentity = new("attacker")
	_, err = cs.CoordinationV1().Leases(namespace).Update(ctx, l, metav1.UpdateOptions{DryRun: dryRun})
	return err
}

// refusedByCiliumLeasePolicy reports whether err is the
// stratum-cilium-agent-leases policy's refusal.
func refusedByCiliumLeasePolicy(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'stratum-cilium-agent-leases'")
}
