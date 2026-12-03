package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

// TestWriteBundlesRefusesAUserRolesFileItDidNotStage: earlier releases staged
// nothing in the user-roles directory, so a file an administrator dropped
// there is theirs. A start refuses rather than overwrite or remove it, names
// it, and leaves it as it was.
func TestWriteBundlesRefusesAUserRolesFileItDidNotStage(t *testing.T) {
	for name, file := range map[string]string{
		"another file":            "ops.yaml",
		"its name without header": "user-roles.yaml",
	} {
		t.Run(name, func(t *testing.T) {
			withImporterStacks(t, nil)
			path := filepath.Join(version.ManifestsDir, addons.UserRolesStack, file)
			mine := "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: ops\nrules: []\n"
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(mine), 0o644); err != nil {
				t.Fatal(err)
			}
			err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"})
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("writeBundles = %v, want a refusal naming %s", err, path)
			}
			if got, _ := os.ReadFile(path); string(got) != mine {
				t.Errorf("the administrator's file became %q", got)
			}
		})
	}
}

// TestWriteBundlesRewritesTheUserRolesAnotherReleaseStaged: a user-roles file
// another release staged carries the header, so a start replaces it with this
// release's roles rather than refusing.
func TestWriteBundlesRewritesTheUserRolesAnotherReleaseStaged(t *testing.T) {
	withImporterStacks(t, nil)
	path := filepath.Join(version.ManifestsDir, userRolesFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(addons.UserRolesHeader+"apiVersion: v1\nkind: List\nitems: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(addons.RenderUserRoles()) {
		t.Errorf("the staged user roles are %q, want this release's", got)
	}
}
