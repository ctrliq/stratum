package addons

// userroles_envtest_test.go — the user roles, as shipped, evaluated by a real
// apiserver's RBAC authorizer and admission for people who sign in with a
// client certificate, as people sign in to a Stratum cluster, or for whom an
// access proxy's agent acts.
//
// `go test -v -run 'TestUserRolesAuthorization|TestAccessProxy'` prints every
// check with the apiserver's answer, and the audit events of the Node updates,
// so its output is the record of what each role can and cannot do and of whom
// the API server's audit log names.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// person is someone signed in with a client certificate, or someone an access
// proxy's agent acts for, and the role their binding gives them. agent names
// that agent, or is empty.
type person struct {
	name  string
	role  string
	agent string
	cfg   *rest.Config
	cs    kubernetes.Interface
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
// taint and drain, and hold and release as `stratum node hold` and `stratum
// node release` do. worker-1 carries the NoExecute taint of a node that is not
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
		{"stratum node hold worker-1", allowed, func(ctx context.Context, p person) error {
			return k8sutil.HoldNode(ctx, p.cs, "worker-1", p.name, "burn-in", time.Now())
		}},
		{"stratum node release worker-1", allowed, func(ctx context.Context, p person) error {
			_, err := k8sutil.ReleaseNode(ctx, p.cs, "worker-1", p.name, true, time.Now())
			return err
		}},
		{"stratum node release --force worker-1 past a release guard, which records the override", allowed, func(ctx context.Context, p person) error {
			base, err := k8sutil.ReadReleaseBaseline(ctx, p.cs, "worker-1")
			if err != nil {
				return err
			}
			_, err = k8sutil.ForceReleaseNode(ctx, p.cs, "worker-1", base, p.name, "not certified", time.Now())
			return err
		}},
		{"stratum node hold worker-1, which removes the record of the forced release", allowed, func(ctx context.Context, p person) error {
			return k8sutil.HoldNode(ctx, p.cs, "worker-1", p.name, "burn-in", time.Now())
		}},
		{"stratum node release worker-1 again", allowed, func(ctx context.Context, p person) error {
			_, err := k8sutil.ReleaseNode(ctx, p.cs, "worker-1", p.name, true, time.Now())
			return err
		}},
	}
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
	env, admin, auditLog := startUserRoles(t)
	ctx := t.Context()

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
			events := waitForNodeUpdatesAudited(t, auditLog, want.user, "", want.code, 2)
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
		took, err := waitForRBACRefusal(t, l2, l2.name)
		t.Logf("%s refused %v after the binding was deleted: %v", l2.name, took, err)
		runRoleChecks(t, l2, nodeMaintenance(false)[:1])
		runRoleChecks(t, viewer, userRoleReads[1:2])
	})
}

// startUserRoles starts an apiserver that writes Node updates to an audit
// log, applies the user-roles stack to it, and creates the objects the checks
// act on. It returns the environment, an administrator's client, and the
// audit log's path.
func startUserRoles(t *testing.T) (*envtest.Environment, kubernetes.Interface, string) {
	t.Helper()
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
	return env, admin, auditLog
}

// TestAccessProxyActsForTheL2Role signs an access proxy's agent in with a
// client certificate, binds it to stratum:access-proxy, lists alice and carol
// as the people it may act for, and binds the group stratum:operators-l2 to
// stratum:operator-l2. Acting for alice in that group, the agent can do what
// the L2 role does and nothing more, and every Node update it makes for her is
// audited with the agent as the user and alice as the one it acted for. It can
// also make the requests kubectl makes before any command, and for kubectl
// auth can-i and whoami, which its role allows by rules of their own.
// Acting for carol, bound to cluster-admin by user name, it makes only the L2
// role's requests, but with her own bindings too: she needs no group, and the
// node-maintenance policy does not hold her, which is why the hardening guide
// lists only names that have no binding of their own. It cannot act for anyone
// else, in another group, or in its own name. Once alice is off the list, her
// next request is refused.
func TestAccessProxyActsForTheL2Role(t *testing.T) {
	env, admin, auditLog := startUserRoles(t)
	ctx := t.Context()

	agent := signIn(t, env, envtest.User{Name: "access-proxy"}, "stratum:access-proxy")
	user := func(name string) rbacv1.Subject {
		return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}
	}
	listed := func(names ...string) []rbacv1.PolicyRule {
		return []rbacv1.PolicyRule{{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"users"},
			Verbs: []string{"impersonate:user-info"}, ResourceNames: names}}
	}
	if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "access-proxy-users"}, Rules: listed("alice", "carol"),
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	createBinding(t, admin, "access-proxy", agent.role, user(agent.name))
	createBinding(t, admin, "access-proxy-users", "access-proxy-users", user(agent.name))
	alice := actingFor(t, agent, "stratum:operator-l2", "alice", "stratum:operators-l2")
	bindRole(t, admin, alice, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "stratum:operators-l2"})
	carol := actingFor(t, agent, "cluster-admin", "carol", "stratum:operators-l2")
	bindRole(t, admin, carol, user("carol"))
	waitForNodeMaintenancePolicy(t, alice)

	t.Run("acting for alice in stratum:operators-l2", func(t *testing.T) {
		runRoleChecks(t, alice, slices.Concat(kubectlRequests, userRoleReads, nodeMaintenance(true), nodeEdits(false), userRoleEscalations))
	})
	t.Run("acting for carol, a cluster-admin by user name", func(t *testing.T) {
		runRoleChecks(t, carol, slices.Concat(userRoleReads, nodeEdits(true), userRoleEscalations))
		runRoleChecks(t, actingFor(t, agent, "cluster-admin", "carol"), userRoleReads[1:2])
	})
	t.Run("acting for anyone else", func(t *testing.T) {
		actFor := func(what, name string, groups ...string) roleCheck {
			as := actingFor(t, agent, "", name, groups...)
			return roleCheck{what, false, func(ctx context.Context, _ person) error {
				_, err := as.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				return err
			}}
		}
		runRoleChecks(t, agent, []roleCheck{
			actFor("act for dave, who is not listed", "dave", "stratum:operators-l2"),
			actFor("act for alice in group stratum:cluster-admins", "alice", "stratum:cluster-admins"),
			actFor("act for alice in group system:masters", "alice", "system:masters"),
			actFor("act for ServiceAccount kube-system/builder", "system:serviceaccount:kube-system:builder"),
			actFor("act for node worker-1", "system:node:worker-1"),
			{"list nodes in its own name", false, func(ctx context.Context, p person) error {
				_, err := p.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				return err
			}},
		})
		runRoleChecks(t, actingFor(t, agent, "", "alice"), []roleCheck{
			{"list nodes for alice in no group, as she has no binding of her own", false, userRoleReads[1].do},
		})
	})
	t.Run("audit log", func(t *testing.T) {
		for _, e := range waitForNodeUpdatesAudited(t, auditLog, agent.name, alice.name, 200, 2) {
			t.Logf("audited: %s", e)
			if !slices.Contains(e.ImpersonatedUser.Groups, "stratum:operators-l2") ||
				e.AuthenticationMetadata.ImpersonationConstraint != "impersonate:user-info" {
				t.Errorf("the event does not name the group the agent acted in, or the constraint that allowed it: %s", e)
			}
		}
	})

	t.Run("access removal", func(t *testing.T) {
		if _, err := admin.RbacV1().ClusterRoles().Update(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "access-proxy-users"}, Rules: listed("carol"),
		}, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Log("took alice off the ClusterRole access-proxy-users")
		took, err := waitForRBACRefusal(t, alice, agent.name)
		t.Logf("acting for alice refused %v after she was taken off the list: %v", took, err)
		runRoleChecks(t, carol, userRoleReads[1:2])
	})
}

// kubectlRequests are the requests kubectl makes before any command, API
// discovery, and those of kubectl auth can-i and kubectl auth whoami. Every
// person can make them, but an access proxy's agent needs a rule for each, so
// a proxied kubectl works only if each is allowed.
var kubectlRequests = []roleCheck{
	{"discover the API groups at /api and /apis", true, func(_ context.Context, p person) error {
		_, err := p.cs.Discovery().ServerGroups()
		return err
	}},
	{"discover the resources at /api/v1", true, func(_ context.Context, p person) error {
		_, err := p.cs.Discovery().ServerResourcesForGroupVersion("v1")
		return err
	}},
	{"discover the resources at /apis/apps/v1", true, func(_ context.Context, p person) error {
		_, err := p.cs.Discovery().ServerResourcesForGroupVersion("apps/v1")
		return err
	}},
	{"get the server version at /version", true, func(_ context.Context, p person) error {
		_, err := p.cs.Discovery().ServerVersion()
		return err
	}},
	{"get the OpenAPI index at /openapi/v3", true, func(ctx context.Context, p person) error {
		return p.cs.Discovery().RESTClient().Get().AbsPath("/openapi/v3").Do(ctx).Error()
	}},
	{"review its own access, as kubectl auth can-i does", true, func(ctx context.Context, p person) error {
		_, err := p.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "list", Resource: "nodes"},
			},
		}, metav1.CreateOptions{})
		return err
	}},
	{"list its own rules, as kubectl auth can-i --list does", true, func(ctx context.Context, p person) error {
		_, err := p.cs.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{
			Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: "default"},
		}, metav1.CreateOptions{})
		return err
	}},
	{"review who it is, as kubectl auth whoami does", true, func(ctx context.Context, p person) error {
		_, err := p.cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		return err
	}},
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

// actingFor is agent, an access proxy's agent, acting for user in groups, as
// the proxy does for the person signed in to it, who holds role.
func actingFor(t *testing.T, agent person, role, user string, groups ...string) person {
	t.Helper()
	cfg := rest.CopyConfig(agent.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return person{name: user, role: role, agent: agent.name, cfg: cfg, cs: cs}
}

// createBinding creates the ClusterRoleBinding name of role to subject.
func createBinding(t *testing.T, admin kubernetes.Interface, name, role string, subject rbacv1.Subject) {
	t.Helper()
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{subject},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Logf("bound %s %s to %s", strings.ToLower(subject.Kind), subject.Name, role)
}

// bindRole binds p's role to subject, named after p, and waits for the
// authorizer to see it.
func bindRole(t *testing.T, admin kubernetes.Interface, p person, subject rbacv1.Subject) {
	t.Helper()
	ctx := t.Context()
	createBinding(t, admin, p.name, p.role, subject)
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

// waitForRBACRefusal lists nodes as p until the authorizer refuses user, and
// returns how long that took and the refusal. It fails the test after 30
// seconds.
func waitForRBACRefusal(t *testing.T, p person, user string) (time.Duration, error) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		_, err := p.cs.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{})
		if refusedByRBAC(err, user) {
			return time.Since(start).Round(time.Millisecond), err
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%s can still list nodes 30s after access was removed: %v", p.name, err)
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
// update, as stratum node hold and release make, at the Metadata level, and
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

// nodeUpdate is the part of an update's audit event the checks read.
type nodeUpdate struct {
	Verb             string                    `json:"verb"`
	User             struct{ Username string } `json:"user"`
	ImpersonatedUser *struct {
		Username string
		Groups   []string
	} `json:"impersonatedUser"`
	AuthenticationMetadata struct{ ImpersonationConstraint string } `json:"authenticationMetadata"`
	ObjectRef              struct{ Resource, Name string }          `json:"objectRef"`
	ResponseStatus         struct{ Code int }                       `json:"responseStatus"`
}

func (e nodeUpdate) String() string {
	s := fmt.Sprintf("user %s, verb %s, %s/%s, code %d", e.User.Username, e.Verb, e.ObjectRef.Resource, e.ObjectRef.Name, e.ResponseStatus.Code)
	if e.ImpersonatedUser != nil {
		s += fmt.Sprintf(", impersonated user %s in groups %v, constraint %s",
			e.ImpersonatedUser.Username, e.ImpersonatedUser.Groups, e.AuthenticationMetadata.ImpersonationConstraint)
	}
	return s
}

// waitForNodeUpdatesAudited waits until the audit log at path holds at least
// n updates of node worker-1 by user, acting for actingFor or for no one when
// it is empty, that the apiserver answered with code, and returns them.
func waitForNodeUpdatesAudited(t *testing.T, path, user, actingFor string, code, n int) []nodeUpdate {
	t.Helper()
	var found []nodeUpdate
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		found = found[:0]
		f, err := os.Open(path)
		if err == nil {
			lines := bufio.NewScanner(f)
			lines.Buffer(nil, 1<<20)
			for lines.Scan() {
				var e nodeUpdate
				if json.Unmarshal(lines.Bytes(), &e) != nil || e.Verb != "update" || e.User.Username != user ||
					e.ObjectRef.Resource != "nodes" || e.ObjectRef.Name != "worker-1" || e.ResponseStatus.Code != code {
					continue
				}
				if (e.ImpersonatedUser == nil && actingFor == "") || (e.ImpersonatedUser != nil && e.ImpersonatedUser.Username == actingFor) {
					found = append(found, e)
				}
			}
			err = lines.Err()
			f.Close()
		}
		if len(found) >= n {
			return found
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the audit log holds %d updates of worker-1 by %s acting for %q with code %d, want %d (%v)", len(found), user, actingFor, code, n, err)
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
			case refusedByRBAC(err, p.name) || (p.agent != "" && refusedByRBAC(err, p.agent)) || refusedByNodeMaintenance(err):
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
