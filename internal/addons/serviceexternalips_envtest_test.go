package addons

// serviceexternalips_envtest_test.go — the Service externalIPs policy, as
// shipped and as the supervisor puts it in place, enforced by a real apiserver
// with RBAC authorization.

import (
	"os"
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

// TestTenantCannotClaimAnExternalIPOnAnAPIServer: a tenant who may do anything
// in one namespace cannot make a Service there claim an address through
// externalIPs, by creating one, by adding the address to one, or by moving one
// that already lists an address to another port. The tenant still writes every
// other Service and every other field. An admin, and a role granted the marker
// permission for any address or for the one claimed, may set externalIPs.
func TestTenantCannotClaimAnExternalIPOnAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Set("authorization-mode", "RBAC")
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

	policy, binding, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.ServiceExternalIPsPolicy, RenderServiceExternalIPsPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sutil.EnsureValidatingAdmissionPolicy(ctx, admin, policy, binding); err != nil {
		t.Fatal(err)
	}

	const ns = "team-b"
	const node, second, third, other = "192.0.2.10", "192.0.2.11", "192.0.2.12", "192.0.2.99"
	if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	listNodes := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"list"}}
	writeServices := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"create", "patch"}}
	for _, r := range []rbacv1.ClusterRole{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-lister"}, Rules: []rbacv1.PolicyRule{listNodes}},
		{ObjectMeta: metav1.ObjectMeta{Name: "any-external-ip"}, Rules: []rbacv1.PolicyRule{listNodes, writeServices,
			{APIGroups: []string{"stratum.ciq.com"}, Resources: []string{"externalips"}, Verbs: []string{"use"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "named-external-ips"}, Rules: []rbacv1.PolicyRule{listNodes, writeServices,
			{APIGroups: []string{"stratum.ciq.com"}, Resources: []string{"externalips"}, Verbs: []string{"use"},
				ResourceNames: []string{node, second, third}}}},
	} {
		if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &r, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// cluster-admin's wildcards, held in one namespace only.
	if _, err := admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "tenant"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	tenant := signIn(t, env, envtest.User{Name: "tenant"}, "node-lister")
	anyIP := signIn(t, env, envtest.User{Name: "any-ip"}, "any-external-ip")
	named := signIn(t, env, envtest.User{Name: "named-ips"}, "named-external-ips")
	carol := signIn(t, env, envtest.User{Name: "carol"}, "cluster-admin")
	for _, p := range []person{tenant, anyIP, named, carol} {
		bindRole(t, admin, p, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: p.name})
	}

	service := func(name string, addresses ...string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.ServiceSpec{
				Selector:    map[string]string{"app": "trap"},
				Ports:       []corev1.ServicePort{{Port: 80}},
				ExternalIPs: addresses,
			},
		}
	}
	create := func(p person, name string, addresses ...string) func() error {
		return func() error {
			_, err := p.cs.CoreV1().Services(ns).Create(ctx, service(name, addresses...), metav1.CreateOptions{})
			return err
		}
	}
	// Patches are dry runs, so each finds the Service as the admin made it.
	patch := func(p person, name, body string) func() error {
		return func() error {
			_, err := p.cs.CoreV1().Services(ns).Patch(ctx, name, types.MergePatchType, []byte(body), metav1.PatchOptions{DryRun: dryRun})
			return err
		}
	}

	// A tenant's own Service, and one that listed an address already, as on a
	// cluster upgraded from a release without the policy.
	for _, svc := range []*corev1.Service{service("plain"), service("listed", node)} {
		if _, err := admin.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		_, err := tenant.cs.CoreV1().Services(ns).Create(ctx, service("probe", node), metav1.CreateOptions{DryRun: dryRun})
		if refusedByServiceExternalIPsPolicy(err) {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the stratum-service-external-ips policy never refused the tenant: %v", err)
		}
	}
	assertEnsureWritesNothing(t, admin, k8sutil.ServiceExternalIPsPolicy, RenderServiceExternalIPsPolicy())

	for _, c := range []struct {
		desc    string
		refused bool
		do      func() error
	}{
		{"the tenant creates a Service without externalIPs", false, create(tenant, "tenant-plain")},
		{"…with a node's address", true, create(tenant, "tenant-node", node)},
		{"…with an address no node holds", true, create(tenant, "tenant-other", other)},
		{"…with three addresses", true, create(tenant, "tenant-three", node, second, third)},
		{"…with a node's address, by a PUT to a name that does not exist", true, func() error {
			_, err := tenant.cs.CoreV1().Services(ns).Update(ctx, service("tenant-put", node), metav1.UpdateOptions{})
			return err
		}},
		{"the tenant changes a plain Service's port", false, patch(tenant, "plain", `{"spec":{"ports":[{"port":6443,"protocol":"TCP"}]}}`)},
		{"…sets an empty externalIPs on it", false, patch(tenant, "plain", `{"spec":{"externalIPs":[]}}`)},
		{"…adds a node's address to it", true, patch(tenant, "plain", `{"spec":{"externalIPs":["192.0.2.10"]}}`)},

		{"the tenant labels a Service that lists an address", false, patch(tenant, "listed", `{"metadata":{"labels":{"a":"b"}}}`)},
		{"…changes its selector and target port", false, patch(tenant, "listed", `{"spec":{"selector":{"app":"web"},"ports":[{"port":80,"protocol":"TCP","targetPort":8080}]}}`)},
		{"…removes its address", false, patch(tenant, "listed", `{"spec":{"externalIPs":null}}`)},
		{"…adds another address", true, patch(tenant, "listed", `{"spec":{"externalIPs":["192.0.2.10","192.0.2.99"]}}`)},
		{"…replaces its address", true, patch(tenant, "listed", `{"spec":{"externalIPs":["192.0.2.99"]}}`)},
		{"…changes its port to 6443", true, patch(tenant, "listed", `{"spec":{"ports":[{"port":6443,"protocol":"TCP"}]}}`)},
		{"…changes its port's protocol", true, patch(tenant, "listed", `{"spec":{"ports":[{"port":80,"protocol":"UDP"}]}}`)},
		{"…adds a port", true, patch(tenant, "listed", `{"spec":{"ports":[{"name":"a","port":80,"protocol":"TCP"},{"name":"b","port":6443,"protocol":"TCP"}]}}`)},

		{"a role granted three addresses by name uses one", false, create(named, "named-one", node)},
		{"…uses two", false, create(named, "named-two", node, second)},
		{"…uses three in one write", true, create(named, "named-three", node, second, third)},
		{"…uses one it was not granted", true, create(named, "named-other", other)},
		{"…uses one granted and one not", true, create(named, "named-mixed", node, other)},
		{"…changes the port of a Service that lists a granted address", false, patch(named, "listed", `{"spec":{"ports":[{"port":81,"protocol":"TCP"}]}}`)},

		{"a role granted any address uses three", false, create(anyIP, "any-three", node, second, third)},
		{"a cluster-admin, as admin.conf is, uses three", false, create(carol, "carol-three", node, second, third)},
		{"an admin in system:masters uses three", false, func() error {
			_, err := admin.CoreV1().Services(ns).Create(ctx, service("masters-three", node, second, third), metav1.CreateOptions{})
			return err
		}},
	} {
		err := c.do()
		switch {
		case !c.refused && err != nil:
			t.Errorf("%s: want allowed, got %v", c.desc, err)
		case c.refused && !refusedByServiceExternalIPsPolicy(err):
			t.Errorf("%s: want refused by the policy, got %v", c.desc, err)
		default:
			t.Logf("%s: %v", c.desc, answer(err))
		}
	}
}

// refusedByServiceExternalIPsPolicy reports whether err is the
// stratum-service-external-ips policy's own refusal, not an error evaluating it.
func refusedByServiceExternalIPsPolicy(err error) bool {
	return apierrors.IsForbidden(err) &&
		strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'stratum-service-external-ips'") &&
		strings.Contains(err.Error(), "only an admin may set externalIPs")
}
