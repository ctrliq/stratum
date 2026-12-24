package addons

import _ "embed"

// The admission policy that holds the Cilium agent to its own L2 announcement
// Leases. It is not one of the stacks the manifest deployer applies: every
// control plane's supervisor puts it in place, with the operator on or off,
// via RenderCiliumLeasePolicy.
//
//go:embed manifests/cilium-lease-policy.yaml
var ciliumLeasePolicyYAML []byte

// RenderCiliumLeasePolicy is the Cilium agent's Lease admission policy and its
// binding.
func RenderCiliumLeasePolicy() []byte { return ciliumLeasePolicyYAML }
