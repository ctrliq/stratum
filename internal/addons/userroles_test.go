package addons

import (
	"bytes"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// userRolesStack is the user-roles stack decoded, strictly: its ClusterRoles
// by name, and the node-maintenance policy with its binding.
type userRolesStack struct {
	roles   map[string]rbacv1.ClusterRole
	policy  admissionregistrationv1.ValidatingAdmissionPolicy
	binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
}

func decodeUserRoles(t *testing.T) userRolesStack {
	t.Helper()
	s := userRolesStack{roles: map[string]rbacv1.ClusterRole{}}
	for _, doc := range bytes.Split(RenderUserRoles(), []byte("\n---\n")) {
		var tm metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &tm); err != nil {
			t.Fatal(err)
		}
		var err error
		switch tm.Kind {
		case "ClusterRole":
			var r rbacv1.ClusterRole
			err = yaml.UnmarshalStrict(doc, &r)
			s.roles[r.Name] = r
		case "ValidatingAdmissionPolicy":
			err = yaml.UnmarshalStrict(doc, &s.policy)
		case "ValidatingAdmissionPolicyBinding":
			err = yaml.UnmarshalStrict(doc, &s.binding)
		default:
			t.Fatalf("user-roles holds a %s %s", tm.APIVersion, tm.Kind)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// TestUserRolesShipTheRolesAndThePolicy: the stack opens with
// UserRolesHeader, so a start does not refuse its own file, and holds the
// viewer, the L2 operator and the access proxy's roles, and the policy that
// holds stratum:operator-l2 to node maintenance, bound to deny.
func TestUserRolesShipTheRolesAndThePolicy(t *testing.T) {
	if !bytes.HasPrefix(RenderUserRoles(), []byte(UserRolesHeader)) {
		t.Fatal("the user-roles render does not open with UserRolesHeader, so a start refuses its own file")
	}
	s := decodeUserRoles(t)
	if got := slices.Sorted(maps.Keys(s.roles)); !slices.Equal(got, []string{"stratum:access-proxy", "stratum:operator-l2", "stratum:viewer"}) {
		t.Fatalf("user-roles ships the roles %v", got)
	}
	const name = "stratum-node-maintenance"
	if s.policy.Name != name || s.binding.Name != name || s.binding.Spec.PolicyName != name {
		t.Errorf("policy %q, binding %q for policy %q; want all %q", s.policy.Name, s.binding.Name, s.binding.Spec.PolicyName, name)
	}
	if !slices.Equal(s.binding.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding actions = %v, want Deny", s.binding.Spec.ValidationActions)
	}
	if len(s.policy.Spec.MatchConditions) != 1 ||
		!strings.Contains(s.policy.Spec.MatchConditions[0].Expression, "group('stratum.ciq.com').resource('nodes').check('maintain')") {
		t.Errorf("policy matches %+v, want the holders of the maintain marker stratum:operator-l2 grants", s.policy.Spec.MatchConditions)
	}
}

// TestUserRolesNameEveryResourceAndVerb: a wildcard grants whatever a later
// API or CRD adds, Secrets included, so every rule names its groups,
// resources and verbs.
func TestUserRolesNameEveryResourceAndVerb(t *testing.T) {
	for name, r := range decodeUserRoles(t).roles {
		for _, rule := range r.Rules {
			for _, list := range [][]string{rule.APIGroups, rule.Resources, rule.Verbs, rule.ResourceNames, rule.NonResourceURLs} {
				if slices.Contains(list, "*") {
					t.Errorf("%s grants a wildcard: %+v", name, rule)
				}
			}
		}
		if r.AggregationRule != nil {
			t.Errorf("%s aggregates other roles, so its rules are not the ones it ships", name)
		}
	}
}

// TestTheL2OperatorIsTheViewerPlusNodeMaintenance: stratum:operator-l2 reads what
// the viewer reads and adds node maintenance, the marker its policy matches,
// and nothing else, so the two roles cannot drift apart.
func TestTheL2OperatorIsTheViewerPlusNodeMaintenance(t *testing.T) {
	roles := decodeUserRoles(t).roles
	want := append(slices.Clone(roles["stratum:viewer"].Rules),
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"patch", "update"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods/eviction"}, Verbs: []string{"create"}},
		rbacv1.PolicyRule{APIGroups: []string{"stratum.ciq.com"}, Resources: []string{"nodes"}, Verbs: []string{"maintain"}},
	)
	if got := roles["stratum:operator-l2"].Rules; !reflect.DeepEqual(got, want) {
		t.Errorf("stratum:operator-l2 rules =\n%+v\nwant the viewer's rules plus node patch and update, pod eviction and the maintain marker:\n%+v", got, want)
	}
}

// TestUserRolesApplyThePolicyBeforeTheRoles: the operator applies a stack in
// file order and stops at the first failure, so the policy and its binding
// come before the roles, and a failed apply grants no Node write the policy
// does not yet limit.
func TestUserRolesApplyThePolicyBeforeTheRoles(t *testing.T) {
	var kinds []string
	for _, doc := range bytes.Split(RenderUserRoles(), []byte("\n---\n")) {
		var tm metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &tm); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, tm.Kind)
	}
	want := []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "ClusterRole", "ClusterRole", "ClusterRole"}
	if !slices.Equal(kinds, want) {
		t.Errorf("user-roles applies %v, want %v", kinds, want)
	}
}

// TestTheAccessProxyActsForTheL2AndViewerGroupsOnly: stratum:access-proxy may
// act for the groups stratum:operators-l2 and stratum:viewers, and for them
// make only the requests stratum:operator-l2 can make, API discovery, and the
// self reviews `kubectl auth` makes. It grants no legacy `impersonate`, which
// no constraint limits, and no user name: the administrator lists those.
func TestTheAccessProxyActsForTheL2AndViewerGroupsOnly(t *testing.T) {
	roles := decodeUserRoles(t).roles
	const on = "impersonate-on:user-info:"
	want := []rbacv1.PolicyRule{{
		APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"groups"},
		Verbs: []string{"impersonate:user-info"}, ResourceNames: []string{"stratum:operators-l2", "stratum:viewers"},
	}}
	for _, r := range roles["stratum:operator-l2"].Rules {
		if slices.Equal(r.Verbs, []string{"maintain"}) {
			continue
		}
		r := r.DeepCopy()
		for i, v := range r.Verbs {
			r.Verbs[i] = on + v
		}
		want = append(want, *r)
	}
	want = append(want,
		rbacv1.PolicyRule{APIGroups: []string{"authorization.k8s.io"},
			Resources: []string{"selfsubjectaccessreviews", "selfsubjectrulesreviews"}, Verbs: []string{on + "create"}},
		rbacv1.PolicyRule{APIGroups: []string{"authentication.k8s.io"},
			Resources: []string{"selfsubjectreviews"}, Verbs: []string{on + "create"}},
		rbacv1.PolicyRule{NonResourceURLs: []string{"/api", "/api/*", "/apis", "/apis/*", "/openapi", "/openapi/*", "/version"},
			Verbs: []string{on + "get"}},
	)
	if got := roles["stratum:access-proxy"].Rules; !reflect.DeepEqual(got, want) {
		t.Errorf("stratum:access-proxy rules =\n%+v\nwant impersonation of the L2 and viewer groups, the L2 operator's requests, the self reviews and discovery:\n%+v", got, want)
	}
}
