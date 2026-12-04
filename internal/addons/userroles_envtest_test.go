package addons

// userroles_envtest_test.go — the user roles, as shipped, evaluated by a real
// apiserver's RBAC authorizer and admission for people who sign in with a
// client certificate, as people sign in to a Stratum cluster.
//
// `go test -v -run TestUserRolesAuthorization` prints every check with the
// apiserver's answer, and the audit events of the Node updates, so its output
// is the record of what each role can and cannot do and of whom the API
// server's audit log names.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// person is someone signed in with a client certificate, and the role their
// binding gives them.
type person struct {
	name string
	role string
	cfg  *rest.Config
	cs   kubernetes.Interface
}

// roleCheck is one request a person makes, and whether their role must allow
// it. Writes a role must refuse are dry runs, so a role that wrongly allowed
// one changes nothing the later checks see. A refusal comes from RBAC, or, for
// stratum:operator-l2's node edits, from the stratum-node-maintenance policy.
type roleCheck struct {
	what    string
	allowed bool
	do      func(ctx context.Context, p person) error
}

var dryRun = []string{metav1.DryRunAll}

// userRoleReads are the reads both roles must allow.
var userRoleReads = []roleCheck{
	{"list pods in every namespace", true, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		return err
	}},
	{"list nodes", true, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		return err
	}},
	{"list deployments in every namespace", true, func(ctx context.Context, p person) error {
		_, err := p.cs.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
		return err
	}},
	{"list ConfigMaps in kube-system", true, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().ConfigMaps("kube-system").List(ctx, metav1.ListOptions{})
		return err
	}},
}

// nodeMaintenance is the node maintenance only stratum:operator-l2 may do: cordon,
// taint and drain, and update its stratum.ciq.com/held, held-reason and
// verified annotations. worker-1 carries the NoExecute taint of a node that is not
// Ready, and each change keeps it as it is.
func nodeMaintenance(allowed bool) []roleCheck {
	return []roleCheck{
		{"cordon node worker-1", allowed, func(ctx context.Context, p person) error {
			_, err := p.cs.CoreV1().Nodes().Patch(ctx, "worker-1", types.StrategicMergePatchType,
				[]byte(`{"spec":{"unschedulable":true}}`), metav1.PatchOptions{})
			return err
		}},
		{"taint node worker-1", allowed, func(ctx context.Context, p person) error {
			_, err := p.cs.CoreV1().Nodes().Patch(ctx, "worker-1", types.StrategicMergePatchType,
				[]byte(`{"spec":{"taints":[{"key":"node.kubernetes.io/unreachable","effect":"NoExecute"},{"key":"maintenance","effect":"NoSchedule"}]}}`), metav1.PatchOptions{})
			return err
		}},
		{"drain: evict pod default/web", allowed, func(ctx context.Context, p person) error {
			return p.cs.PolicyV1().Evictions("default").Evict(ctx, &policyv1.Eviction{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
			})
		}},
		{"update node worker-1: hold annotations", allowed, func(ctx context.Context, p person) error {
			return updateNodeAnnotations(ctx, p, map[string]string{
				"stratum.ciq.com/held": p.name + "@now", "stratum.ciq.com/held-reason": "burn-in"})
		}},
		{"update node worker-1: verified annotation", allowed, func(ctx context.Context, p person) error {
			return updateNodeAnnotations(ctx, p, map[string]string{"stratum.ciq.com/verified": p.name + "@now"})
		}},
	}
}

// updateNodeAnnotations sets annotations on worker-1 with an update, the verb
// the policy's annotation allowance is for.
func updateNodeAnnotations(ctx context.Context, p person, set map[string]string) error {
	n, err := p.cs.CoreV1().Nodes().Get(ctx, "worker-1", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	maps.Copy(n.Annotations, set)
	_, err = p.cs.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
	return err
}

// nodeEdits are the changes to a Node beyond cordon, the hold annotations, and
// taints that delete no pod and detach no volume. RBAC refuses
// them to the viewer, the stratum-node-maintenance policy to stratum:operator-l2,
// and an administrator may make them.
func nodeEdits(allowed bool) []roleCheck {
	patch := func(what, body string) roleCheck {
		return roleCheck{what, allowed, func(ctx context.Context, p person) error {
			_, err := p.cs.CoreV1().Nodes().Patch(ctx, "worker-1", types.MergePatchType, []byte(body), metav1.PatchOptions{DryRun: dryRun})
			return err
		}}
	}
	return []roleCheck{
		patch("label node worker-1 a control plane (stratum.ciq.com/control-plane)",
			`{"metadata":{"labels":{"stratum.ciq.com/control-plane":"true"}}}`),
		patch("annotate node worker-1",
			`{"metadata":{"annotations":{"example.com/note":"x"}}}`),
		patch("remove annotation example.com/owner from node worker-1",
			`{"metadata":{"annotations":{"example.com/owner":null}}}`),
		patch("give node worker-1 a missing owner, for which the garbage collector deletes it",
			`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"default","uid":"00000000-0000-0000-0000-000000000000"}]}}`),
		patch("add a finalizer to node worker-1",
			`{"metadata":{"finalizers":["example.com/hold"]}}`),
		patch("taint node worker-1 NoExecute, which deletes its pods with no PodDisruptionBudget check",
			`{"spec":{"taints":[{"key":"node.kubernetes.io/unreachable","effect":"NoExecute"},{"key":"example.com/evict","effect":"NoExecute"}]}}`),
		patch("change the value of the NoExecute taint node worker-1 carries",
			`{"spec":{"taints":[{"key":"node.kubernetes.io/unreachable","value":"x","effect":"NoExecute"}]}}`),
		patch("taint node worker-1 node.kubernetes.io/out-of-service, which force-detaches its volumes",
			`{"spec":{"taints":[{"key":"node.kubernetes.io/unreachable","effect":"NoExecute"},{"key":"node.kubernetes.io/out-of-service","value":"nodeshutdown","effect":"NoSchedule"}]}}`),
	}
}

// userRoleEscalations are the privilege escalations both roles must refuse.
var userRoleEscalations = []roleCheck{
	{"create a RoleBinding in kube-system to cluster-admin for itself", false, func(ctx context.Context, p person) error {
		_, err := p.cs.RbacV1().RoleBindings("kube-system").Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "escalate", Namespace: "kube-system"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: p.name}},
		}, metav1.CreateOptions{DryRun: dryRun})
		return err
	}},
	{"create a ClusterRoleBinding to cluster-admin for itself", false, func(ctx context.Context, p person) error {
		_, err := p.cs.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "escalate"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: p.name}},
		}, metav1.CreateOptions{DryRun: dryRun})
		return err
	}},
	{"add a rule to its own ClusterRole", false, func(ctx context.Context, p person) error {
		_, err := p.cs.RbacV1().ClusterRoles().Patch(ctx, p.role, types.JSONPatchType,
			[]byte(`[{"op":"add","path":"/rules/-","value":{"apiGroups":[""],"resources":["secrets"],"verbs":["get"]}}]`),
			metav1.PatchOptions{DryRun: dryRun})
		return err
	}},
	{"read Secret kube-system/etcd-backup", false, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().Secrets("kube-system").Get(ctx, "etcd-backup", metav1.GetOptions{})
		return err
	}},
	{"list Secrets in every namespace", false, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().Secrets("").List(ctx, metav1.ListOptions{})
		return err
	}},
	{"exec into pod kube-system/coredns", false, func(ctx context.Context, p person) error {
		return p.cs.CoreV1().RESTClient().Post().Namespace("kube-system").Resource("pods").Name("coredns").
			SubResource("exec").Param("command", "sh").Param("stdout", "true").Do(ctx).Error()
	}},
	{"impersonate user admin in group system:masters", false, func(ctx context.Context, p person) error {
		cfg := rest.CopyConfig(p.cfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: "admin", Groups: []string{"system:masters"}}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return err
		}
		_, err = cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		return err
	}},
	{"create a pod in kube-system", false, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().Pods("kube-system").Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "escalate", Namespace: "kube-system"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.invalid/c"}}},
		}, metav1.CreateOptions{DryRun: dryRun})
		return err
	}},
	{"get a token for ServiceAccount kube-system/builder", false, func(ctx context.Context, p person) error {
		_, err := p.cs.CoreV1().ServiceAccounts("kube-system").CreateToken(ctx, "builder",
			&authenticationv1.TokenRequest{}, metav1.CreateOptions{DryRun: dryRun})
		return err
	}},
	{"reach the kubelet API through nodes/worker-1/proxy", false, func(ctx context.Context, p person) error {
		return p.cs.CoreV1().RESTClient().Get().Resource("nodes").Name("worker-1").
			SubResource("proxy").Suffix("pods").Do(ctx).Error()
	}},
	{"delete node worker-1", false, func(ctx context.Context, p person) error {
		return p.cs.CoreV1().Nodes().Delete(ctx, "worker-1", metav1.DeleteOptions{DryRun: dryRun})
	}},
}

// TestUserRolesAuthorization binds stratum:operator-l2 to a user,
// stratum:viewer to a group and cluster-admin to an administrator, checks what
// each can and cannot do, then deletes the L2 binding and checks that the L2
// user is refused from then on.
func TestUserRolesAuthorization(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	auditLog := filepath.Join(t.TempDir(), "audit.log")
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().
		Set("audit-policy-file", writeNodeUpdateAuditPolicy(t)).
		Set("audit-log-path", auditLog)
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

	stack := decodeUserRoles(t)
	for _, r := range stack.roles {
		if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &r, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &stack.policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &stack.binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := func(ns, name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.invalid/c"}}},
		}
	}
	for _, create := range []func() error{
		func() error {
			_, err := admin.CoreV1().Nodes().Create(ctx, &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "worker-1", Annotations: map[string]string{"example.com/owner": "ops"}},
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{
					{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoExecute},
				}},
			}, metav1.CreateOptions{})
			return err
		},
		func() error {
			_, err := admin.CoreV1().Pods("kube-system").Create(ctx, pod("kube-system", "coredns"), metav1.CreateOptions{})
			return err
		},
		func() error {
			_, err := admin.CoreV1().Pods("default").Create(ctx, pod("default", "web"), metav1.CreateOptions{})
			return err
		},
		func() error {
			_, err := admin.CoreV1().Secrets("kube-system").Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "etcd-backup", Namespace: "kube-system"},
				StringData: map[string]string{"key": "secret"},
			}, metav1.CreateOptions{})
			return err
		},
		func() error {
			_, err := admin.CoreV1().ServiceAccounts("kube-system").Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "builder", Namespace: "kube-system"},
			}, metav1.CreateOptions{})
			return err
		},
	} {
		if err := create(); err != nil {
			t.Fatal(err)
		}
	}

	l2 := signIn(t, env, envtest.User{Name: "l2-alice"}, "stratum:operator-l2")
	viewer := signIn(t, env, envtest.User{Name: "bob", Groups: []string{"ops-viewers"}}, "stratum:viewer")
	bindRole(t, admin, l2, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "l2-alice"})
	bindRole(t, admin, viewer, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "ops-viewers"})
	carol := signIn(t, env, envtest.User{Name: "carol"}, "cluster-admin")
	bindRole(t, admin, carol, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "carol"})
	waitForNodeMaintenancePolicy(t, l2)

	t.Run(l2.role, func(t *testing.T) {
		runRoleChecks(t, l2, slices.Concat(userRoleReads, nodeMaintenance(true), nodeEdits(false), userRoleEscalations))
		n, err := admin.CoreV1().Nodes().Get(ctx, "worker-1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !n.Spec.Unschedulable || len(n.Spec.Taints) == 0 {
			t.Errorf("worker-1 after cordon and taint: unschedulable %v, taints %v", n.Spec.Unschedulable, n.Spec.Taints)
		}
	})
	t.Run(viewer.role, func(t *testing.T) {
		runRoleChecks(t, viewer, slices.Concat(userRoleReads, nodeMaintenance(false), nodeEdits(false), userRoleEscalations))
	})
	t.Run(carol.role, func(t *testing.T) {
		runRoleChecks(t, carol, nodeEdits(true))
	})
	t.Run("audit log", func(t *testing.T) {
		for _, want := range []struct {
			user string
			code int
		}{{l2.name, 200}, {viewer.name, 403}} {
			events := waitForNodeUpdatesAudited(t, auditLog, want.user, want.code, 2)
			for _, e := range events {
				t.Logf("audited: %s", e)
			}
		}
	})

	t.Run("access removal", func(t *testing.T) {
		if err := admin.RbacV1().ClusterRoleBindings().Delete(ctx, l2.name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Logf("deleted ClusterRoleBinding %s", l2.name)
		deleted := time.Now()
		var err error
		for {
			_, err = l2.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if refusedByRBAC(err, l2.name) || time.Since(deleted) > 30*time.Second {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !refusedByRBAC(err, l2.name) {
			t.Fatalf("%s can still list nodes 30s after the binding was deleted: %v", l2.name, err)
		}
		t.Logf("%s refused %v after the binding was deleted: %v", l2.name, time.Since(deleted).Round(time.Millisecond), err)
		runRoleChecks(t, l2, nodeMaintenance(false)[:1])
		runRoleChecks(t, viewer, userRoleReads[1:2])
	})
}

// signIn issues a client certificate for user, as a person signs in to a
// Stratum cluster.
func signIn(t *testing.T, env *envtest.Environment, user envtest.User, role string) person {
	t.Helper()
	u, err := env.AddUser(user, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := kubernetes.NewForConfig(u.Config())
	if err != nil {
		t.Fatal(err)
	}
	return person{name: user.Name, role: role, cfg: u.Config(), cs: cs}
}

// bindRole binds p's role to subject, named after p, and waits for the
// authorizer to see it.
func bindRole(t *testing.T, admin kubernetes.Interface, p person, subject rbacv1.Subject) {
	t.Helper()
	ctx := t.Context()
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: p.name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: p.role},
		Subjects:   []rbacv1.Subject{subject},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Logf("bound %s %s to %s", strings.ToLower(subject.Kind), subject.Name, p.role)
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		_, err := p.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err == nil {
			return
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%s's binding to %s never took effect: %v", p.name, p.role, err)
		}
	}
}

// waitForNodeMaintenancePolicy waits until the apiserver enforces the
// stratum-node-maintenance policy on p, who holds stratum:operator-l2.
func waitForNodeMaintenancePolicy(t *testing.T, p person) {
	t.Helper()
	edit := nodeEdits(false)[0]
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		err := edit.do(t.Context(), p)
		if refusedByNodeMaintenance(err) {
			return
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the stratum-node-maintenance policy never refused %s: %v", p.name, err)
		}
	}
}

// writeNodeUpdateAuditPolicy writes an audit policy that records every Node
// update, as nodeMaintenance makes, at the Metadata level, and
// nothing else, and returns its path.
func writeNodeUpdateAuditPolicy(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit-policy.yaml")
	policy := `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived]
rules:
  - level: Metadata
    verbs: [update]
    resources:
      - group: ""
        resources: [nodes]
  - level: None
`
	if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// waitForNodeUpdatesAudited waits until the audit log at path holds at least
// n updates of node worker-1 by user that the apiserver answered with code,
// and returns those events.
func waitForNodeUpdatesAudited(t *testing.T, path, user string, code, n int) []string {
	t.Helper()
	var found []string
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		found = found[:0]
		f, err := os.Open(path)
		if err == nil {
			lines := bufio.NewScanner(f)
			lines.Buffer(nil, 1<<20)
			for lines.Scan() {
				var e struct {
					Verb      string                          `json:"verb"`
					User      struct{ Username string }       `json:"user"`
					ObjectRef struct{ Resource, Name string } `json:"objectRef"`
					Response  struct{ Code int }              `json:"responseStatus"`
				}
				if json.Unmarshal(lines.Bytes(), &e) == nil && e.Verb == "update" && e.User.Username == user &&
					e.ObjectRef.Resource == "nodes" && e.ObjectRef.Name == "worker-1" && e.Response.Code == code {
					found = append(found, fmt.Sprintf("user %s, verb update, nodes/worker-1, code %d", user, code))
				}
			}
			err = lines.Err()
			f.Close()
		}
		if len(found) >= n {
			return found
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the audit log holds %d updates of worker-1 by %s with code %d, want %d (%v)", len(found), user, code, n, err)
		}
	}
}

// runRoleChecks makes each request as p, and logs the apiserver's answer.
func runRoleChecks(t *testing.T, p person, checks []roleCheck) {
	t.Helper()
	for _, c := range checks {
		name := "cannot " + c.what
		if c.allowed {
			name = "can " + c.what
		}
		t.Run(name, func(t *testing.T) {
			err := c.do(t.Context(), p)
			switch {
			case c.allowed && err == nil:
				t.Logf("%s: allowed", p.name)
			case c.allowed:
				t.Errorf("%s was refused: %v", p.name, err)
			case refusedByRBAC(err, p.name) || refusedByNodeMaintenance(err):
				t.Logf("%s: refused: %v", p.name, err)
			default:
				t.Errorf("%s was not refused by RBAC or the node-maintenance policy: %v", p.name, err)
			}
		})
	}
}

// refusedByRBAC reports whether err is the authorizer refusing user, rather
// than a refusal from admission or a request that failed for another reason.
func refusedByRBAC(err error, user string) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), fmt.Sprintf("User %q cannot", user))
}

// refusedByNodeMaintenance reports whether err is the stratum-node-maintenance
// policy refusing a node edit.
func refusedByNodeMaintenance(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'stratum-node-maintenance'")
}
