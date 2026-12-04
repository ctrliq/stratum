package addons

import _ "embed"

//go:embed manifests/user-cert-policy.yaml
var userCertPolicyYAML []byte

// RenderUserCertPolicy is the user-certificate lifetime admission policy and its binding.
func RenderUserCertPolicy() []byte { return userCertPolicyYAML }
