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
var Bundled = []string{"crds", "node-mark", "cilium", "coredns", "local-path", "dashboard", addons.RuntimeClassStack, addons.UserRolesStack}

// CheckName reports whether name may be an importer's stack.
func CheckName(name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("stack name %q must be a DNS-1123 label: %s", name, strings.Join(errs, "; "))
	}
	if slices.Contains(Bundled, name) {
		return fmt.Errorf("%q is a bundled stack", name)
	}
	return nil
}

// Check reports whether rel is a valid importer stack file key, <stack>/<file>.yaml.
func Check(rel string) error {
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
	case slices.Contains(Bundled, stack):
		return fmt.Errorf("importer stack file %q: %q is a bundled stack", rel, stack)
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
