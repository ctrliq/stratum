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
