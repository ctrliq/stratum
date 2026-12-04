package cluster

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/stackpath"
	"github.com/ctrliq/stratum/internal/version"
)

// TestWriteBundlesStagesTheUserRolesInADirectoryEveryReleaseCleans: the user
// roles are staged beside the node-mark policy, not in a stack directory of
// their own, which a control plane rolled back to an earlier release would
// keep and its operator refuse the whole staged tree over.
func TestWriteBundlesStagesTheUserRolesInADirectoryEveryReleaseCleans(t *testing.T) {
	withImporterStacks(t, nil)
	if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(version.ManifestsDir, addons.UserRolesFile)); err != nil || string(got) != string(addons.RenderUserRoles()) {
		t.Errorf("staged user roles = %q, %v; want this release's", got, err)
	}
	if dir := filepath.Dir(addons.UserRolesFile); dir != "node-mark" || !slices.Contains(stackpath.Bundled, dir) {
		t.Errorf("the user roles are staged in %q, want the node-mark stack every release stages", dir)
	}
	if _, err := os.Stat(filepath.Join(version.ManifestsDir, "user-roles")); !os.IsNotExist(err) {
		t.Errorf("a user-roles stack directory was staged: %v", err)
	}
}

// TestWriteBundlesRemovesTheUserRolesAnEarlierBuildStaged: a build from before
// the roles moved staged them in a directory of their own, which nothing
// cleans now. A start removes that generated file and its emptied directory,
// and leaves a file of the administrator's, and the directory holding it.
func TestWriteBundlesRemovesTheUserRolesAnEarlierBuildStaged(t *testing.T) {
	for name, tc := range map[string]struct {
		extra    string
		ownFile  bool
		wantDir  bool
		wantFile bool
	}{
		"the generated file alone":            {},
		"beside an administrator's file":      {extra: "ops.yaml", wantDir: true},
		"an administrator's file by its name": {ownFile: true, wantDir: true, wantFile: true},
	} {
		t.Run(name, func(t *testing.T) {
			withImporterStacks(t, nil)
			path := filepath.Join(version.ManifestsDir, legacyUserRolesFile)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			content := legacyUserRolesHeader + "apiVersion: v1\nkind: List\nitems: []\n"
			if tc.ownFile {
				content = "apiVersion: v1\nkind: List\nitems: []\n"
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.extra != "" {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), tc.extra), []byte("apiVersion: v1\nkind: List\nitems: []\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); os.IsNotExist(err) == tc.wantFile {
				t.Errorf("%s after the start: %v, want kept=%v", path, err, tc.wantFile)
			}
			if _, err := os.Stat(filepath.Dir(path)); os.IsNotExist(err) == tc.wantDir {
				t.Errorf("%s after the start: %v, want kept=%v", filepath.Dir(path), err, tc.wantDir)
			}
			if tc.extra != "" {
				if _, err := os.Stat(filepath.Join(filepath.Dir(path), tc.extra)); err != nil {
					t.Errorf("the administrator's %s: %v", tc.extra, err)
				}
			}
		})
	}
}
