package addons

import (
	"fmt"
	"strings"
)

// NetworkPolicyStack is the cluster stack the operator leader renders the
// cluster's network policies into (internal/netpol). It is not staged: the
// policies need Cilium's CRDs and the namespaces they name to exist, which
// only the cluster can tell.
const NetworkPolicyStack = "network-policy"

// NetworkPolicySettingsStack is the staged stack that carries
// spec.networkPolicy to the cluster, as the ConfigMap RenderNetworkPolicySettings
// renders. Staged on every control plane, so the desired-generation gate makes
// the last `stratum up` the cluster's intent, as for every staged stack.
const NetworkPolicySettingsStack = "network-policy-settings"

// The ConfigMap the settings travel in, and its one key: the default-deny
// namespaces, sorted, one per line ("" for none).
const (
	NetworkPolicySettingsNamespace = "kube-system"
	NetworkPolicySettingsName      = "stratum-network-policy"
	NetworkPolicyDefaultDenyKey    = "defaultDenyNamespaces"
)

// RenderNetworkPolicySettings renders the settings ConfigMap for the
// default-deny namespaces, which the caller has validated and sorted. An empty
// list renders the ConfigMap with an empty key: the cluster then ships only
// its services' own policies.
func RenderNetworkPolicySettings(defaultDeny []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `# Rendered by stratum from spec.networkPolicy; read by the operator leader,
# which renders the %s stack from it.
apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
  labels:
    app.kubernetes.io/part-of: stratum
    app.kubernetes.io/component: network-policy
data:
  %s: %q
`, NetworkPolicyStack, NetworkPolicySettingsName, NetworkPolicySettingsNamespace,
		NetworkPolicyDefaultDenyKey, strings.Join(defaultDeny, "\n"))
	return []byte(b.String())
}

// ParseNetworkPolicyDefaultDeny reads the key RenderNetworkPolicySettings
// wrote back into the namespace list.
func ParseNetworkPolicyDefaultDeny(v string) []string {
	var out []string
	for _, line := range strings.Split(v, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}
