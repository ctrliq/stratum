package comps

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// seedOwner writes the /proc/<pid>/status fields that say whose process it is:
// its user, and its pid in each PID namespace.
func seedOwner(t *testing.T, root, pid, uid, nspid string) {
	t.Helper()
	body := "Uid:" + strings.Repeat("\t"+uid, 4) + "\nNSpid:\t" + nspid + "\n"
	if err := os.WriteFile(filepath.Join(root, pid, "status"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestProcessPIDsIgnoresLookAlikes: a pod or an unprivileged user can run any
// argv, so one that matches is still not Stratum's: it neither blocks uninstall
// nor is signalled by it. The node's own process beside them is found.
func TestProcessPIDsIgnoresLookAlikes(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"containerd": {filepath.Join(version.BinDir, "containerd")},
		"kubelet":    {filepath.Join(version.BinDir, "kubelet")},
		"operator": {"/usr/local/bin/stratum", "operator", "--kubeconfig", version.SuperAdminConf(),
			"--manifests-dir", version.ManifestsDir, "--helm-cache", version.HelmCacheDir, "--leader-elect"},
		"runtime-shim": {"containerd-shim-runc-v2", "-address", strings.TrimPrefix(version.ContainerdSock, "unix://")},
		"stratum":      {self, "up"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, pid := range []string{"100", "200", "300"} {
				seedProc(t, root, pid, args...)
				if err := os.Symlink(self, filepath.Join(root, pid, "exe")); err != nil {
					t.Fatal(err)
				}
			}
			seedOwner(t, root, "100", "1000", "100")
			seedOwner(t, root, "200", "0", "200\t1")
			if pids, err := processPIDs(root, name, 0); err != nil || !slices.Equal(pids, []int{300}) {
				t.Errorf("processPIDs(%s) = %v, %v; want only the node's own [300]", name, pids, err)
			}
		})
	}
}
