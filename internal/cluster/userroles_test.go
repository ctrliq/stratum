package cluster

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

// TestWriteBundlesStagesTheUserRolesWhereEveryReleaseCleans: the roles go in
// node-mark, a directory every published release stages and cleans, so a
// rollback's start removes them and its operator still applies the rest.
func TestWriteBundlesStagesTheUserRolesWhereEveryReleaseCleans(t *testing.T) {
	withImporterStacks(t, nil)
	if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(version.ManifestsDir, "node-mark", "user-roles.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(addons.RenderUserRoles()) {
		t.Errorf("node-mark/user-roles.yaml is %q, want this release's roles", got)
	}
}

// TestWriteBundlesRemovesTheUserRolesAnEarlierBuildStaged: an earlier build
// staged the roles in a user-roles directory, which the desired record then
// keeps. Left there, the file makes the staged tree digest to what no start
// records, so the operator applies nothing. A start removes it, and the
// directory it leaves empty.
func TestWriteBundlesRemovesTheUserRolesAnEarlierBuildStaged(t *testing.T) {
	withImporterStacks(t, nil)
	dir := filepath.Join(version.ManifestsDir, "user-roles")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "user-roles.yaml"), []byte(retiredUserRolesHeader+"apiVersion: v1\nkind: List\nitems: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after a start, %s is still there (stat: %v)", dir, err)
	}
}

// TestWriteBundlesLeavesAnAdministratorsUserRolesStack: a manifest in the
// user-roles directory that Stratum did not write, told by the missing
// header, is an administrator's stack. A start leaves it as it was.
func TestWriteBundlesLeavesAnAdministratorsUserRolesStack(t *testing.T) {
	for name, file := range map[string]string{
		"another file":            "ops.yaml",
		"its name without header": "user-roles.yaml",
	} {
		t.Run(name, func(t *testing.T) {
			withImporterStacks(t, nil)
			path := filepath.Join(version.ManifestsDir, "user-roles", file)
			mine := "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: ops\nrules: []\n"
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(mine), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(path); string(got) != mine {
				t.Errorf("the administrator's file became %q", got)
			}
		})
	}
}
