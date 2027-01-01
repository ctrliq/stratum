package addons

import (
	"reflect"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// TestServiceExternalIPsPolicyIsShipped: Cilium serves whatever address a
// Service lists in externalIPs, a node's included, so the shipped policy must
// deny every writer without the marker permission, on create and update. The
// permission is checked cluster-wide: a check in the Service's namespace would
// let through a tenant whose Role allows everything there.
func TestServiceExternalIPsPolicyIsShipped(t *testing.T) {
	p, b, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.ServiceExternalIPsPolicy, RenderServiceExternalIPsPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != k8sutil.ServiceExternalIPsPolicy || b.Name != k8sutil.ServiceExternalIPsPolicy || b.Spec.PolicyName != k8sutil.ServiceExternalIPsPolicy {
		t.Errorf("policy %q, binding %q for policy %q; want all %q", p.Name, b.Name, b.Spec.PolicyName, k8sutil.ServiceExternalIPsPolicy)
	}
	if want := []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}; !reflect.DeepEqual(b.Spec.ValidationActions, want) || b.Spec.MatchResources != nil {
		t.Errorf("binding actions = %v, match = %v; want Deny everywhere", b.Spec.ValidationActions, b.Spec.MatchResources)
	}
	if p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy = %v, want Fail", p.Spec.FailurePolicy)
	}
	scope := admissionregistrationv1.AllScopes
	want := []admissionregistrationv1.NamedRuleWithOperations{{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"services"}, Scope: &scope},
	}}}
	if mc := p.Spec.MatchConstraints; mc == nil || !reflect.DeepEqual(mc.ResourceRules, want) || len(mc.ExcludeResourceRules) != 0 {
		t.Errorf("policy matches %+v, want %+v", mc, want)
	}
	if len(p.Spec.MatchConditions) != 0 {
		t.Errorf("policy matches only writes for which %v, want every write", p.Spec.MatchConditions)
	}

	const check = "authorizer.group('stratum.ciq.com').resource('externalips')"
	exprs := map[string]string{}
	for _, v := range p.Spec.Variables {
		exprs[v.Name] = v.Expression
	}
	if got := exprs["mayUseAny"]; got != check+".check('use').allowed()" {
		t.Errorf("mayUseAny = %q, want the cluster-wide check of use on externalips.stratum.ciq.com", got)
	}
	if len(p.Spec.Validations) != 1 || !strings.Contains(p.Spec.Validations[0].Expression, check+".name(ip).check('use').allowed()") {
		t.Errorf("policy validates %v, want one check of use on each externalips.stratum.ciq.com name, cluster-wide", p.Spec.Validations)
	}
}
