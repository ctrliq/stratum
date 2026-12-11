// Package stackpath holds the naming rules for an importer's manifest stacks.
package stackpath

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ctrliq/stratum/internal/addons"
)

// Bundled are the stack names the engine stages itself.
//
// A name added here is a directory that a release from before it does not
// clean. A file left there by a rollback to such a release stops its operator
// applying anything (addons.NetworkPolicySettingsFile has the why). A rollback
// removes the directory when the upgrade's backup set records that it was
// absent before; a set without that record leaves it, with a warning.
var Bundled = []string{"crds", "node-mark", "cilium", "coredns", "local-path", "dashboard", addons.RuntimeClassStack}

// ImporterIndex is the file, in the manifests directory, that lists as
// "stack/file.yaml" the files an importer's stacks staged.
const ImporterIndex = ".importer-stacks.json"

// Engine are the cluster stacks the engine registers itself: rendered by the
// operator leader, never staged. Their names are reserved from importers like
// the bundled ones.
var Engine = []string{addons.NetworkPolicyStack}

// reserved reports whether name is a bundled or an engine stack.
func reserved(name string) bool {
	return slices.Contains(Bundled, name) || slices.Contains(Engine, name)
}

// CheckName reports whether name may be an importer's stack.
func CheckName(name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("stack name %q must be a DNS-1123 label: %s", name, strings.Join(errs, "; "))
	}
	if reserved(name) {
		return fmt.Errorf("%q is a bundled stack", name)
	}
	return nil
}

// Check reports whether rel is a valid importer stack file key, <stack>/<file>.yaml.
func Check(rel string) error {
	if err := checkKey(rel); err != nil {
		return err
	}
	if stack, _, _ := strings.Cut(rel, "/"); reserved(stack) {
		return fmt.Errorf("importer stack file %q: %q is a bundled stack", rel, stack)
	}
	return nil
}

// CheckEngineIn reports whether rel is a valid file key for the engine's own
// cluster stack name: the shape an importer's key must have, under a name
// only the engine may use.
func CheckEngineIn(name, rel string) error {
	if !slices.Contains(Engine, name) {
		return fmt.Errorf("%q is not an engine cluster stack", name)
	}
	if err := checkKey(rel); err != nil {
		return err
	}
	if stack, _, _ := strings.Cut(rel, "/"); stack != name {
		return fmt.Errorf("engine stack file %q: stack %q may return only files under %s/", rel, name, name)
	}
	return nil
}

// checkKey checks rel's shape, <stack>/<file>.yaml, and nothing about whose
// stack it names.
func checkKey(rel string) error {
	stack, file, ok := strings.Cut(rel, "/")
	switch {
	case !ok || path.Clean(rel) != rel || strings.Contains(file, "/"):
		return fmt.Errorf("importer stack file %q: want <stack>/<file>.yaml", rel)
	case stack == "" || strings.HasPrefix(stack, ".") || strings.HasPrefix(file, "."):
		return fmt.Errorf("importer stack file %q: names may not be empty or start with a dot", rel)
	case len(validation.IsDNS1123Label(stack)) > 0:
		return fmt.Errorf("importer stack file %q: the stack name must be a DNS-1123 label: %s",
			rel, strings.Join(validation.IsDNS1123Label(stack), "; "))
	case !strings.HasSuffix(file, ".yaml") && !strings.HasSuffix(file, ".yml"):
		return fmt.Errorf("importer stack file %q: the deployer applies only .yaml and .yml files", rel)
	}
	return nil
}

// CheckIn reports whether rel is a valid importer stack file key under stack name.
func CheckIn(name, rel string) error {
	if err := Check(rel); err != nil {
		return err
	}
	if stack, _, _ := strings.Cut(rel, "/"); stack != name {
		return fmt.Errorf("importer stack file %q: stack %q may return only files under %s/", rel, name, name)
	}
	return nil
}
