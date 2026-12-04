package addons

import (
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// TestControlPlaneLabelPolicyHoldsEveryWriterButAnAdmin: workloads and
// stratum's own orchestration trust ControlPlaneLabel, and NodeRestriction
// leaves a node free to set a label outside kubernetes.io, so a policy must
// refuse that label on create and update, through the Node and through its
// status, where the API server keeps a label change too. A worker also holds
// the credentials of the pods on it, so the policy holds every writer to it but
// whoever has the marker permission, as an admin does.
func TestControlPlaneLabelPolicyHoldsEveryWriterButAnAdmin(t *testing.T) {
	p, b, err := k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.ControlPlaneLabelPolicy, RenderControlPlaneLabelPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != k8sutil.ControlPlaneLabelPolicy || b.Name != k8sutil.ControlPlaneLabelPolicy || b.Spec.PolicyName != k8sutil.ControlPlaneLabelPolicy {
		t.Errorf("policy %q, binding %q for policy %q; want all %q", p.Name, b.Name, b.Spec.PolicyName, k8sutil.ControlPlaneLabelPolicy)
	}
	if !slices.Equal(b.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding actions = %v, want Deny", b.Spec.ValidationActions)
	}
	if p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy = %v, want Fail", p.Spec.FailurePolicy)
	}
	var ops []admissionregistrationv1.OperationType
	var resources []string
	if mc := p.Spec.MatchConstraints; mc != nil {
		for _, r := range mc.ResourceRules {
			if slices.Equal(r.APIGroups, []string{""}) {
				ops = append(ops, r.Operations...)
				resources = append(resources, r.Resources...)
			}
		}
	}
	for _, want := range []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update} {
		if !slices.Contains(ops, want) {
			t.Errorf("policy matches operations %v, want %s", ops, want)
		}
	}
	for _, want := range []string{"nodes", "nodes/status"} {
		if !slices.Contains(resources, want) {
			t.Errorf("policy matches resources %v, want %s", resources, want)
		}
	}
	if len(p.Spec.MatchConditions) != 0 {
		t.Errorf("policy matches only writers for which %v, want every writer", p.Spec.MatchConditions)
	}
	if len(p.Spec.Validations) != 1 ||
		!strings.Contains(p.Spec.Validations[0].Expression, "authorizer.group('stratum.ciq.com').resource('nodes').check('label-control-plane').allowed()") {
		t.Errorf("policy validates %v, want it to let through only holders of label-control-plane on nodes.stratum.ciq.com", p.Spec.Validations)
	}
	if len(p.Spec.Variables) == 0 || p.Spec.Variables[0].Expression != "'"+k8sutil.ControlPlaneLabel+"'" {
		t.Errorf("policy guards %v, want the %s label", p.Spec.Variables, k8sutil.ControlPlaneLabel)
	}
}
