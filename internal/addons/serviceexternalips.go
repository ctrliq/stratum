package addons

import _ "embed"

// The admission policy that lets only an admin set a Service's externalIPs.
// Like the control-plane label policy, every control plane's supervisor puts
// it in place, not the manifest deployer.
//
//go:embed manifests/service-external-ips-policy.yaml
var serviceExternalIPsPolicyYAML []byte

// RenderServiceExternalIPsPolicy is the Service externalIPs admission policy
// and its binding.
func RenderServiceExternalIPsPolicy() []byte { return serviceExternalIPsPolicyYAML }
