package cluster

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// NetworkPolicy is spec.networkPolicy: the network policy the cluster ships
// beyond the minimal policies for its own services, which every cluster gets.
// It is cluster-wide, so every control plane's file must carry the same block.
type NetworkPolicy struct {
	DefaultDeny *DefaultDeny `json:"defaultDeny,omitempty"`
}

// DefaultDeny is spec.networkPolicy.defaultDeny: the namespaces a
// CiliumClusterwideNetworkPolicy denies traffic to and from, apart from
// traffic within the namespace, DNS, the API server and the kubelet's probes.
type DefaultDeny struct {
	Namespaces []string `json:"namespaces"`
}

// maxDefaultDenyNamespaces bounds the list the policy's selector carries.
const maxDefaultDenyNamespaces = 64

// systemNamespaces run the control plane, CoreDNS and Cilium. A default deny
// there would cut the cluster's own services off; they carry their own
// minimal policies instead.
var systemNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// validate checks spec.networkPolicy. Errors name the field below
// spec.networkPolicy.
func (n *NetworkPolicy) validate(operator bool) error {
	if n == nil || n.DefaultDeny == nil {
		return nil
	}
	if !operator {
		return errors.New("defaultDeny needs the operator, which applies the policies; spec.operator is false")
	}
	ns := n.DefaultDeny.Namespaces
	switch {
	case len(ns) == 0:
		return errors.New("defaultDeny.namespaces is empty: list the namespaces to deny traffic between, or remove defaultDeny")
	case len(ns) > maxDefaultDenyNamespaces:
		return fmt.Errorf("defaultDeny.namespaces has %d entries; at most %d", len(ns), maxDefaultDenyNamespaces)
	}
	seen := map[string]bool{}
	for i, name := range ns {
		field := fmt.Sprintf("defaultDeny.namespaces[%d]", i)
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return fmt.Errorf("%s %q is not a namespace name: %s", field, name, strings.Join(errs, "; "))
		}
		if slices.Contains(systemNamespaces, name) {
			return fmt.Errorf("%s %q is a system namespace: the control plane, CoreDNS and Cilium run there, and a default "+
				"deny would cut them off; give a workload there its own CiliumNetworkPolicy instead", field, name)
		}
		if seen[name] {
			return fmt.Errorf("%s %q is listed twice", field, name)
		}
		seen[name] = true
	}
	return nil
}

// DefaultDenyNamespaces is spec.networkPolicy.defaultDeny.namespaces, sorted,
// or nil when no default deny is set.
func (c *ClusterConfig) DefaultDenyNamespaces() []string {
	n := c.Spec.NetworkPolicy
	if n == nil || n.DefaultDeny == nil {
		return nil
	}
	out := slices.Clone(n.DefaultDeny.Namespaces)
	slices.Sort(out)
	return out
}
