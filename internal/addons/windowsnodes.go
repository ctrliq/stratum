package addons

import (
	_ "embed"
	"fmt"
	"strconv"
)

// WindowsNodesFile is the staged file of what Windows workers need from the
// cluster: the grant their kube-proxy runs under, and the node-routes setting
// with the grant that lets every node read it.
//
// It is staged in the node-mark stack's directory, and not in a stack of its
// own, for the reason UserRolesFile gives.
const WindowsNodesFile = "node-mark/windows-nodes.yaml"

// The ConfigMap spec.network.windowsNodeRoutes travels in, and its one key.
// internal/noderoutes reads it on every node with the kubelet's credential.
const (
	NodeRoutesNamespace = "kube-system"
	NodeRoutesName      = "stratum-node-routes"
	NodeRoutesKey       = "windowsNodeRoutes"
)

//go:embed manifests/windows-nodes.yaml
var windowsNodesYAML []byte

// RenderWindowsNodes is the content of WindowsNodesFile. hostRoutes is
// spec.network.windowsNodeRoutes: whether nodes keep host routes to each
// other's pod ranges for Windows workers.
func RenderWindowsNodes(hostRoutes bool) []byte {
	return fmt.Appendf(append([]byte(nil), windowsNodesYAML...), `---
# Rendered by stratum from spec.network.windowsNodeRoutes; read by every node's
# route reconciler.
apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
  labels:
    app.kubernetes.io/part-of: stratum
    app.kubernetes.io/component: windows-nodes
data:
  %s: %q
`, NodeRoutesName, NodeRoutesNamespace, NodeRoutesKey, strconv.FormatBool(hostRoutes))
}

// ParseNodeRoutes reads the key RenderWindowsNodes wrote. A ConfigMap without
// the key is a cluster that never set it, where the routes are on.
func ParseNodeRoutes(data map[string]string) (bool, error) {
	v, ok := data[NodeRoutesKey]
	if !ok {
		return true, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("ConfigMap %s/%s: %s %q is not true or false", NodeRoutesNamespace, NodeRoutesName, NodeRoutesKey, v)
	}
	return on, nil
}
