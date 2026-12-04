// Package netpol renders the cluster's own network policies: a
// CiliumNetworkPolicy for each service the engine installs, and, for the
// namespaces spec.networkPolicy lists, a default deny with the allow that
// keeps each of them talking to itself.
//
// The policies are a cluster stack the operator leader renders each pass, not
// a staged bundle, because whether they can be applied is something only the
// cluster knows. Cilium's operator registers the policy CRDs at runtime, and a
// service's namespace is there only while the service is installed. A staged
// file that fails to apply suspends pruning for every stack of the pass
// (reconcileManifests in internal/operator/manifests.go); a cluster stack
// holds only itself until the CRDs are there, and renders a service's policy
// only into a namespace that exists. The default deny and its allows are
// cluster-wide, so they need no namespace to exist.
package netpol

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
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
	"github.com/ctrliq/stratum/internal/version"
)

const (
	apiVersion   = "cilium.io/v2"
	kindCNP      = "CiliumNetworkPolicy"
	kindCCNP     = "CiliumClusterwideNetworkPolicy"
	namespaceKey = "k8s:io.kubernetes.pod.namespace"
	// sameNamespace prefixes the name of each listed namespace's allow.
	sameNamespace = "stratum-allow-same-namespace-"
	defaultDeny   = "stratum-default-deny"

	// One file holds every same-namespace allow and then the default deny.
	// The deployer applies a file's documents in order and stops at the
	// first one the API server refuses, so the deny never lands, and never
	// takes in a namespace, unless every listed namespace's allow has
	// landed before it in the same apply.
	fileDefaultDeny = addons.NetworkPolicyStack + "/90-default-deny.yaml"
)

// policyCRDs are the CRDs the stack's objects need, which Cilium's operator
// registers once it runs.
var policyCRDs = []string{
	"ciliumnetworkpolicies.cilium.io",
	"ciliumclusterwidenetworkpolicies.cilium.io",
}

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

var ccnpResource = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumclusterwidenetworkpolicies"}

// State is what Render needs from the cluster.
type State struct {
	// CRDsReady reports that both of Cilium's policy CRDs exist and are
	// Established.
	CRDsReady bool
	// SettingsFound reports that the settings ConfigMap exists.
	SettingsFound bool
	// DefaultDeny are the namespaces the ConfigMap lists, sorted.
	DefaultDeny []string
	// AppliedDeny are the namespaces the default deny now in the cluster
	// selects, sorted; nil when there is none.
	AppliedDeny []string
	// Namespaces are the base services' namespaces that exist.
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

// toAPIServer admits the API server's own port and no other. The
// kube-apiserver entity is every address the API server answers on, which
// are the control planes' node addresses: without the port, the rule would
// open the kubelet, etcd and whatever else listens there. A pod that dials
// the kubernetes Service is checked against the address and port Cilium
// translated it to, and the port is the same on every cluster.
func toAPIServer() rule {
	return rule{ToEntities: []string{"kube-apiserver"}, ToPorts: ports("TCP", strconv.Itoa(version.APIServerPort))}
}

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
			name:      addons.DashboardName,
			namespace: addons.DashboardNamespace,
			pods:      map[string]string{"app.kubernetes.io/name": addons.DashboardName},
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
// every other pod of it. It is cluster-wide, like the deny, and selects the
// namespace by label: it needs no namespace to exist, so a listed namespace
// has its allow before its first pod, and a namespace created later is never
// under the deny without it. A cluster-wide policy's peer selector matches
// pods of every namespace unless it names one, so both peers name it.
//
// It only adds, like the base policies: the deny comes from
// stratum-default-deny alone. Left to Cilium's default, the first allow
// applied would put its namespace in default deny by itself, before the
// policy that admits probes, DNS and the API server, so a probe could fail in
// between; and a default deny that failed to apply would leave the
// namespaces half denied rather than open.
func sameNamespacePolicy(namespace string) policy {
	pods := selector{MatchLabels: map[string]string{namespaceKey: namespace}}
	return policy{
		APIVersion: apiVersion,
		Kind:       kindCCNP,
		Metadata:   objectMeta{Name: sameNamespace + namespace, Labels: labels()},
		Spec: policySpec{
			EndpointSelector:  pods,
			EnableDefaultDeny: &enableDefaultDeny{},
			Ingress:           []rule{{FromEndpoints: []selector{pods}}},
			Egress:            []rule{{ToEndpoints: []selector{pods}}},
		},
	}
}

// defaultDenyPolicy puts every pod of namespaces in default deny both ways,
// which is what a policy that selects them does unless it says otherwise, and
// admits what any pod needs: its node's probes, the API server's calls,
// cluster DNS and the API server.
//
// The API server calls admission webhooks and aggregated APIs, on whatever
// port their Service names, so the nodes are admitted on any port. On the
// pod's own node the API server is the host. From another node it arrives
// through the overlay with that node's Cilium router address as its source,
// which carries the remote-node identity. The kube-apiserver identity would
// not admit it: that one goes to the addresses the API server listens on,
// which is where a pod's call to it goes and not where its own calls come
// from. So remote-node it is, and with it everything else on a node's own
// network. The nodes are trusted that far already: a pod's own node is
// admitted for the kubelet's probes, and a host-network pod is outside
// these policies altogether.
func defaultDenyPolicy(namespaces []string) policy {
	return policy{
		APIVersion: apiVersion,
		Kind:       kindCCNP,
		Metadata:   objectMeta{Name: defaultDeny, Labels: labels()},
		Spec: policySpec{
			EndpointSelector: selector{MatchExpressions: []expression{{Key: namespaceKey, Operator: "In", Values: namespaces}}},
			Ingress:          []rule{{FromEntities: []string{"host", "remote-node"}}},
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
// A default-deny namespace that does not exist yet is named in the deny and
// has its allow all the same: both are cluster-wide, so its pods are covered,
// and can reach each other, from their first moment.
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
	// A namespace keeps its allow while the deny in the cluster still
	// selects it, not only while it is listed. A pass applies before it
	// prunes, and prunes in the order objects were recorded, allows before
	// the deny: dropping a namespace's allow in the pass that drops it from
	// the deny would close traffic inside it until the deny's delete lands,
	// and for as long as that delete keeps failing. Kept, the allow goes on
	// the pass after the deny has let the namespace go.
	allowed := slices.Clone(listed)
	for _, ns := range s.AppliedDeny {
		if len(validation.IsDNS1123Label(ns)) == 0 {
			allowed = append(allowed, ns)
		}
	}
	allowed = slices.Compact(slices.Sorted(slices.Values(allowed)))
	if len(allowed) > 0 {
		// The allows first, the deny last: see fileDefaultDeny.
		var policies []policy
		for _, ns := range allowed {
			policies = append(policies, sameNamespacePolicy(ns))
		}
		if len(listed) > 0 {
			policies = append(policies, defaultDenyPolicy(listed))
		}
		if files[fileDefaultDeny], err = marshal(policies...); err != nil {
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
	if s.AppliedDeny, err = appliedDeny(ctx, dyn); err != nil {
		return State{}, err
	}

	// Only the base services' namespaces are read, each by name: the default
	// deny and its allows are cluster-wide and need none to exist.
	s.Namespaces = map[string]bool{}
	for _, b := range baseServices() {
		ns, err := cs.CoreV1().Namespaces().Get(ctx, b.namespace, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return State{}, fmt.Errorf("read namespace %s: %w", b.namespace, err)
		case ns.DeletionTimestamp == nil:
			// A namespace being deleted refuses new objects, which would
			// hold the stack until it is gone.
			s.Namespaces[b.namespace] = true
		}
	}
	return s, nil
}

// appliedDeny is the namespaces the default deny in the cluster selects, from
// its selector's namespace In expression; nil when there is no deny.
func appliedDeny(ctx context.Context, dyn dynamic.Interface) ([]string, error) {
	ccnp, err := dyn.Resource(ccnpResource).Get(ctx, defaultDeny, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read %s %s: %w", kindCCNP, defaultDeny, err)
	}
	exprs, _, _ := unstructured.NestedSlice(ccnp.Object, "spec", "endpointSelector", "matchExpressions")
	var out []string
	for _, e := range exprs {
		m, _ := e.(map[string]any)
		if m["key"] != namespaceKey || m["operator"] != "In" {
			continue
		}
		values, _ := m["values"].([]any)
		for _, v := range values {
			if ns, ok := v.(string); ok {
				out = append(out, ns)
			}
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(out))), nil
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
