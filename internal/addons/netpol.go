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

// NetworkPolicySettingsFile is the staged file that carries
// spec.networkPolicy to the cluster, as the ConfigMap
// RenderNetworkPolicySettings renders. Staged on every control plane, so the
// desired-generation gate makes the last `stratum up` the cluster's intent,
// as for every staged file.
//
// It is staged in the cilium stack's directory, which every release cleans
// on each start, and not in a stack of its own. A release from before the
// network policies cleans only the stack directories it stages itself, while
// the cluster's desired record keeps every stack name it was ever given. A
// control plane rolled back to such a release would keep a directory of the
// file's own, its operator would count the file in the staged tree's digest,
// the digest would never match what that release recorded, and the operator
// would apply and prune no add-on at all. In the cilium directory, the
// rolled-back start removes the file as one it did not render.
const NetworkPolicySettingsFile = "cilium/network-policy-settings.yaml"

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
