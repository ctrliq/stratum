package addons

import _ "embed"

// The admission policy that lets only an admin change a Node's control-plane
// label. It is not one of the stacks the manifest deployer applies: every
// control plane's supervisor puts it in place, with the operator on or off,
// via RenderControlPlaneLabelPolicy.
//
//go:embed manifests/control-plane-label-policy.yaml
var controlPlaneLabelPolicyYAML []byte

// RenderControlPlaneLabelPolicy is the control-plane label admission policy
// and its binding.
func RenderControlPlaneLabelPolicy() []byte { return controlPlaneLabelPolicyYAML }
