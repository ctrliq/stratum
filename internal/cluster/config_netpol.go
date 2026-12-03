package cluster

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

// NetworkPolicy is spec.networkPolicy: the network policy the cluster ships
// beyond the minimal policies for its own services, which every cluster gets.
// It is cluster-wide, so every control plane's file must carry the same block.
type NetworkPolicy struct {
	DefaultDeny *DefaultDeny `json:"defaultDeny,omitempty"`
}

// DefaultDeny is spec.networkPolicy.defaultDeny: the namespaces a
// CiliumClusterwideNetworkPolicy denies traffic to and from, apart from
// traffic within the namespace, DNS, the API server's port and traffic from
// the nodes, which carries the kubelet's probes and the API server's calls.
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
		return errors.New("defaultDeny needs the operator, which applies the policies; spec.operator is false: " +
			"set spec.operator: true, or remove defaultDeny")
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

// stagedDefaultDenyNamespaces reads the namespaces the last start staged a
// default deny for, from the settings file in the manifests directory. No
// file is no namespaces: this node has staged none yet.
func stagedDefaultDenyNamespaces() ([]string, error) {
	path := filepath.Join(version.ManifestsDir, addons.NetworkPolicySettingsFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return addons.ParseNetworkPolicyDefaultDeny(cm.Data[addons.NetworkPolicyDefaultDenyKey]), nil
}

// refuseOrphaningTheDefaultDeny refuses spec.operator: false while the last
// start staged a default deny. The config's own block is refused with the
// operator off where the file is parsed; this is the block removed in the
// same restart that turns the operator off. Only the operator deletes
// stratum-default-deny, so with none left the listed namespaces would stay
// denied under a config that says nothing is.
func refuseOrphaningTheDefaultDeny(cfg *ClusterConfig) error {
	if cfg.OperatorEnabled() {
		return nil
	}
	staged, err := stagedDefaultDenyNamespaces()
	if err != nil {
		return fmt.Errorf("read the staged network policy settings, to check that spec.operator: false leaves no default deny behind: %w", err)
	}
	if len(staged) == 0 {
		return nil
	}
	return fmt.Errorf("spec.operator: false would leave the default deny in force on %s with nothing to remove it. "+
		"Restart Stratum with spec.networkPolicy removed and the operator still on, wait until "+
		"`stratum kubectl get ccnp stratum-default-deny` reports NotFound, then turn the operator off",
		strings.Join(staged, ", "))
}

// refuseForeignNetworkPolicyFiles refuses a start while the network-policy
// stack directory holds a manifest. Stratum stages nothing there: the name is
// now the stack the operator renders the cluster's network policies into, and
// earlier releases left it free, so a manifest in it is a stack an
// administrator made. The operator no longer applies a file in that directory,
// so the stack would stop following its files with nothing said.
func refuseForeignNetworkPolicyFiles() error {
	dir := filepath.Join(version.ManifestsDir, addons.NetworkPolicyStack)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var foreign []string
	for _, e := range entries {
		if e.IsDir() || (filepath.Ext(e.Name()) != ".yaml" && filepath.Ext(e.Name()) != ".yml") {
			continue
		}
		foreign = append(foreign, filepath.Join(dir, e.Name()))
	}
	if len(foreign) == 0 {
		return nil
	}
	return fmt.Errorf("%s holds %s, which Stratum did not stage: the operator now renders the cluster's own network policies "+
		"as the stack of that name, and no longer applies a file in that directory. "+
		"Move them to a directory of their own under %s, which the operator applies as a stack of that name, and start again",
		dir, strings.Join(foreign, ", "), version.ManifestsDir)
}

// HasNetworkPolicyKey reports whether the config file at path has a
// spec.networkPolicy key at all, a null value included. LoadConfig reads
// `networkPolicy: null` or a bare `networkPolicy:` as no block, but a build
// that predates the key refuses it all the same, as an unknown field, so a
// check for whether an earlier build can load the file has to look at the
// document itself. Keys match case-insensitively, as the strict decode
// does. A file that is not there has no key.
func HasNetworkPolicyKey(path string) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	for k, v := range doc {
		if !strings.EqualFold(k, "spec") {
			continue
		}
		spec, _ := v.(map[string]any)
		for sk := range spec {
			if strings.EqualFold(sk, "networkPolicy") {
				return true, nil
			}
		}
	}
	return false, nil
}
