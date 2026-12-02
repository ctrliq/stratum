// Package netpol renders the cluster's own network policies: a
// CiliumNetworkPolicy for each service the engine installs, and, for the
// namespaces spec.networkPolicy lists, a default deny with the allow that
// keeps each of them talking to itself.
//
// The policies are a cluster stack the operator leader renders each pass, not
// a staged bundle, because whether they can be applied is something only the
// cluster knows. Cilium's operator registers the policy CRDs at runtime, and a
// listed namespace may not exist yet. A staged file that fails to apply
// suspends pruning for every stack of the pass (reconcileManifests in
// internal/operator/manifests.go); a cluster stack holds only itself until the
// CRDs are there, and renders a namespaced policy only into a namespace that
// exists.
package netpol

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/addons"
)

const (
	apiVersion    = "cilium.io/v2"
	kindCNP       = "CiliumNetworkPolicy"
	kindCCNP      = "CiliumClusterwideNetworkPolicy"
	namespaceKey  = "k8s:io.kubernetes.pod.namespace"
	sameNamespace = "stratum-allow-same-namespace"
	defaultDeny   = "stratum-default-deny"

	fileSameNamespace = addons.NetworkPolicyStack + "/20-allow-same-namespace.yaml"
	// The default deny sorts after the allows, and files are applied in
	// order: a namespace is never put under the deny before its
	// same-namespace allow has landed in the same pass.
	fileDefaultDeny = addons.NetworkPolicyStack + "/90-default-deny.yaml"
)

// policyCRDs are the CRDs the stack's objects need, which Cilium's operator
// registers once it runs.
var policyCRDs = []string{
	"ciliumnetworkpolicies.cilium.io",
	"ciliumclusterwidenetworkpolicies.cilium.io",
}

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// State is what Render needs from the cluster.
type State struct {
	// CRDsReady reports that both of Cilium's policy CRDs exist and are
	// Established.
	CRDsReady bool
	// SettingsFound reports that the settings ConfigMap exists.
	SettingsFound bool
	// DefaultDeny are the namespaces the ConfigMap lists, sorted.
	DefaultDeny []string
	// Namespaces are the namespaces that exist.
	Namespaces map[string]bool
}

type selector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []expression      `json:"matchExpressions,omitempty"`
}

type expression struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

type port struct {
	Port     string `json:"port"`
	Protocol string `json:"protocol"`
}

type portRule struct {
	Ports []port `json:"ports"`
}

type rule struct {
	FromEntities  []string   `json:"fromEntities,omitempty"`
	FromEndpoints []selector `json:"fromEndpoints,omitempty"`
	ToEntities    []string   `json:"toEntities,omitempty"`
	ToEndpoints   []selector `json:"toEndpoints,omitempty"`
	ToPorts       []portRule `json:"toPorts,omitempty"`
}

type enableDefaultDeny struct {
	Ingress bool `json:"ingress"`
	Egress  bool `json:"egress"`
}

type objectMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels"`
}

type policySpec struct {
	EndpointSelector  selector           `json:"endpointSelector"`
	EnableDefaultDeny *enableDefaultDeny `json:"enableDefaultDeny,omitempty"`
	Ingress           []rule             `json:"ingress"`
	Egress            []rule             `json:"egress"`
}

// policy is the part of a CiliumNetworkPolicy, or of its cluster-wide kind,
// that the stack writes.
type policy struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   objectMeta `json:"metadata"`
	Spec       policySpec `json:"spec"`
}

func labels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/part-of":   "stratum",
		"app.kubernetes.io/component": "network-policy",
	}
}

func ports(protocol string, numbers ...string) []portRule {
	var out []port
	for _, n := range numbers {
		out = append(out, port{Port: n, Protocol: protocol})
	}
	return []portRule{{Ports: out}}
}

func dnsPorts() []portRule {
	return []portRule{{Ports: []port{{Port: "53", Protocol: "UDP"}, {Port: "53", Protocol: "TCP"}}}}
}

// fromHost admits the pod's own node on any port, for the kubelet's probes.
func fromHost() rule { return rule{FromEntities: []string{"host"}} }

func toAPIServer() rule { return rule{ToEntities: []string{"kube-apiserver"}} }

// baseService is one service the engine installs and the flows its pods take.
type baseService struct {
	file      string
	name      string
	namespace string
	pods      map[string]string
	ingress   []rule
	egress    []rule
}

// baseServices are the engine's services that run on the pod network. Each
// policy admits the node's own host first, and the API server on egress.
func baseServices() []baseService {
	return []baseService{
		{
			file:      "10-base-coredns.yaml",
			name:      "stratum-coredns",
			namespace: "kube-system",
			pods:      map[string]string{"k8s-app": "kube-dns"},
			ingress: []rule{
				fromHost(),
				{FromEntities: []string{"cluster"}, ToPorts: dnsPorts()},
			},
			egress: []rule{
				toAPIServer(),
				// The upstream resolvers of the node's resolv.conf. One on a
				// node of the cluster is an entity, not an address: Cilium
				// runs without policy-cidr-match-mode nodes.
				{ToEntities: []string{"world", "host", "remote-node"}, ToPorts: dnsPorts()},
			},
		},
		{
			// The helper pods the provisioner starts use no network.
			file:      "10-base-local-path.yaml",
			name:      "stratum-local-path-provisioner",
			namespace: "local-path-storage",
			pods:      map[string]string{"app": "local-path-provisioner"},
			ingress:   []rule{fromHost()},
			egress:    []rule{toAPIServer()},
		},
		{
			file:      "10-base-dashboard.yaml",
			name:      "stratum-dashboard",
			namespace: "stratum-dashboard",
			pods:      map[string]string{"app.kubernetes.io/name": "stratum-dashboard"},
			ingress: []rule{
				fromHost(),
				// Its NodePort's clients arrive from outside the cluster or
				// by way of another node.
				{FromEntities: []string{"all"}, ToPorts: ports("TCP", "8443")},
			},
			// It reaches the API server by the address in its environment,
			// so it resolves no name.
			egress: []rule{toAPIServer()},
		},
	}
}

// policy renders the service's CiliumNetworkPolicy. It turns default deny off
// both ways, so it only adds to what the cluster admits: it changes nothing
// until some other policy puts the service's pods in default deny.
func (b baseService) policy() policy {
	return policy{
		APIVersion: apiVersion,
		Kind:       kindCNP,
		Metadata:   objectMeta{Name: b.name, Namespace: b.namespace, Labels: labels()},
		Spec: policySpec{
			EndpointSelector:  selector{MatchLabels: b.pods},
			EnableDefaultDeny: &enableDefaultDeny{},
			Ingress:           b.ingress,
			Egress:            b.egress,
		},
	}
}

// sameNamespacePolicy lets every pod of namespace reach, and be reached by,
// every other pod of it. An empty endpoint selector in a namespaced policy
// selects the pods of the policy's own namespace.
//
// It only adds, like the base policies: the deny comes from the clusterwide
// policy alone. Left to Cilium's default, this policy would put the namespace
// in default deny by itself, applied in the same pass just before the
// clusterwide policy that admits probes, DNS and the API server, so a probe
// could fail in between; and a clusterwide policy that failed to apply would
// leave a namespace half denied rather than open.
func sameNamespacePolicy(namespace string) policy {
	return policy{
		APIVersion: apiVersion,
		Kind:       kindCNP,
		Metadata:   objectMeta{Name: sameNamespace, Namespace: namespace, Labels: labels()},
		Spec: policySpec{
			EnableDefaultDeny: &enableDefaultDeny{},
			Ingress:           []rule{{FromEndpoints: []selector{{}}}},
			Egress:            []rule{{ToEndpoints: []selector{{}}}},
		},
	}
}

// defaultDenyPolicy puts every pod of namespaces in default deny both ways,
// which is what a policy that selects them does unless it says otherwise, and
// admits what any pod needs: its node's probes, cluster DNS and the API
// server.
func defaultDenyPolicy(namespaces []string) policy {
	return policy{
		APIVersion: apiVersion,
		Kind:       kindCCNP,
		Metadata:   objectMeta{Name: defaultDeny, Labels: labels()},
		Spec: policySpec{
			EndpointSelector: selector{MatchExpressions: []expression{{Key: namespaceKey, Operator: "In", Values: namespaces}}},
			Ingress:          []rule{fromHost()},
			Egress: []rule{
				{
					ToEndpoints: []selector{{MatchLabels: map[string]string{namespaceKey: "kube-system", "k8s:k8s-app": "kube-dns"}}},
					ToPorts:     dnsPorts(),
				},
				toAPIServer(),
			},
		},
	}
}

func marshal(policies ...policy) ([]byte, error) {
	var b bytes.Buffer
	for i, p := range policies {
		if i > 0 {
			b.WriteString("---\n")
		}
		doc, err := yaml.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", p.Kind, p.Metadata.Name, err)
		}
		b.Write(doc)
	}
	return b.Bytes(), nil
}

// Render renders the stack's files from s. It is pure. hold reports that the
// stack must be kept as it is running, with nothing applied or pruned: the
// CRDs are not ready, or the settings are missing, as they are while a leader
// runs ahead of the node that stages them, and rendering without them would
// prune a default deny the cluster asked for.
//
// A default-deny namespace that does not exist yet is named in the cluster-wide
// policy, so its pods are covered from their first moment, and gets its
// same-namespace allow on the pass after it appears.
func Render(s State) (files map[string][]byte, hold bool, err error) {
	if !s.CRDsReady || !s.SettingsFound {
		return nil, true, nil
	}
	listed := slices.Compact(slices.Sorted(slices.Values(s.DefaultDeny)))
	for _, ns := range listed {
		// The ConfigMap can be edited by hand; a name that is no namespace
		// would be refused at apply, and with it the whole default deny.
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return nil, false, fmt.Errorf("default-deny namespace %q: not a namespace name: %s", ns, strings.Join(errs, "; "))
		}
	}

	files = map[string][]byte{}
	for _, b := range baseServices() {
		if !s.Namespaces[b.namespace] {
			continue
		}
		if files[addons.NetworkPolicyStack+"/"+b.file], err = marshal(b.policy()); err != nil {
			return nil, false, err
		}
	}
	var allows []policy
	for _, ns := range listed {
		if s.Namespaces[ns] {
			allows = append(allows, sameNamespacePolicy(ns))
		}
	}
	if len(allows) > 0 {
		if files[fileSameNamespace], err = marshal(allows...); err != nil {
			return nil, false, err
		}
	}
	if len(listed) > 0 {
		if files[fileDefaultDeny], err = marshal(defaultDenyPolicy(listed)); err != nil {
			return nil, false, err
		}
	}
	return files, false, nil
}

// ReadState reads State through cfg. A settings ConfigMap that is not there
// is SettingsFound false, not an error. While the CRDs are not ready nothing
// else is read: Render holds on that alone.
func ReadState(ctx context.Context, cfg *rest.Config) (State, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return State{}, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return State{}, err
	}
	return readState(ctx, dyn, cs)
}

func readState(ctx context.Context, dyn dynamic.Interface, cs kubernetes.Interface) (State, error) {
	var s State
	for _, name := range policyCRDs {
		ok, err := established(ctx, dyn, name)
		if err != nil {
			return State{}, err
		}
		if !ok {
			return s, nil
		}
	}
	s.CRDsReady = true

	cm, err := cs.CoreV1().ConfigMaps(addons.NetworkPolicySettingsNamespace).Get(ctx, addons.NetworkPolicySettingsName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return s, nil
	case err != nil:
		return State{}, fmt.Errorf("read the network policy settings: %w", err)
	}
	s.SettingsFound = true
	s.DefaultDeny = slices.Compact(slices.Sorted(slices.Values(addons.ParseNetworkPolicyDefaultDeny(cm.Data[addons.NetworkPolicyDefaultDenyKey]))))

	list, err := cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return State{}, fmt.Errorf("list the namespaces: %w", err)
	}
	s.Namespaces = map[string]bool{}
	for _, ns := range list.Items {
		// A namespace being deleted refuses new objects, which would hold
		// the stack until it is gone.
		if ns.DeletionTimestamp == nil {
			s.Namespaces[ns.Name] = true
		}
	}
	return s, nil
}

// established reports whether the CRD exists and the API server serves it.
func established(ctx context.Context, dyn dynamic.Interface, name string) (bool, error) {
	crd, err := dyn.Resource(crdResource).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read CRD %s: %w", name, err)
	}
	conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
	for _, c := range conditions {
		m, _ := c.(map[string]any)
		if m["type"] == "Established" {
			return m["status"] == "True", nil
		}
	}
	return false, nil
}
