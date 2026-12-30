package addons

import (
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// TestCiliumLeasePolicyHoldsTheAccountTheAgentRunsAs: the policy names the
// agent by its ServiceAccount, so it must be the one the shipped DaemonSet
// runs as, and it must deny every kind of Lease write.
func TestCiliumLeasePolicyHoldsTheAccountTheAgentRunsAs(t *testing.T) {
	p, b, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.CiliumLeasePolicy, RenderCiliumLeasePolicy())
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != k8sutil.CiliumLeasePolicy || b.Name != k8sutil.CiliumLeasePolicy || b.Spec.PolicyName != k8sutil.CiliumLeasePolicy {
		t.Errorf("policy %q, binding %q for policy %q; want all %q", p.Name, b.Name, b.Spec.PolicyName, k8sutil.CiliumLeasePolicy)
	}
	if !slices.Equal(b.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding actions = %v, want Deny", b.Spec.ValidationActions)
	}
	if p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy = %v, want Fail", p.Spec.FailurePolicy)
	}
	if mc := p.Spec.MatchConstraints; mc == nil || len(mc.ResourceRules) != 1 ||
		!slices.Equal(mc.ResourceRules[0].APIGroups, []string{"coordination.k8s.io"}) ||
		!slices.Equal(mc.ResourceRules[0].Resources, []string{"leases"}) ||
		!slices.Equal(mc.ResourceRules[0].Operations, []admissionregistrationv1.OperationType{
			admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete}) {
		t.Errorf("policy matches %+v, want every create, update and delete of a Lease", mc)
	}

	ds := findObject(t, decodeAll(t, ciliumKPRTrueYAML), "DaemonSet", "cilium")
	account, _, err := unstructured.NestedString(ds.Object, "spec", "template", "spec", "serviceAccountName")
	if err != nil {
		t.Fatal(err)
	}
	user := "'system:serviceaccount:" + ds.GetNamespace() + ":" + account + "'"
	if len(p.Spec.MatchConditions) != 1 || !strings.Contains(p.Spec.MatchConditions[0].Expression, "== "+user) {
		t.Errorf("policy matches %v, want the agent's user %s", p.Spec.MatchConditions, user)
	}
}
