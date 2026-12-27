package addons

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestLocalPathSetupClosesTheVolumesParent runs the provisioner's setup
// script: a volume is open to every user, so the directory above it admits
// only root, on a node that has older volumes as on a new one.
func TestLocalPathSetupClosesTheVolumesParent(t *testing.T) {
	var setup string
	for _, o := range decodeAll(t, RenderLocalPath()) {
		if o.GetKind() == "ConfigMap" && o.GetName() == "local-path-config" {
			setup, _, _ = unstructured.NestedString(o.Object, "data", "setup")
		}
	}
	if setup == "" {
		t.Fatal("the local-path stack has no setup script")
	}
	for _, older := range []bool{false, true} {
		parent := filepath.Join(t.TempDir(), "local-path-provisioner")
		if older {
			if err := os.MkdirAll(filepath.Join(parent, "pvc-0"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		vol := filepath.Join(parent, "pvc-1_default_data")
		cmd := exec.Command("/bin/sh", "-c", setup)
		cmd.Env = append(os.Environ(), "VOL_DIR="+vol)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("setup: %v: %s", err, out)
		}
		for dir, want := range map[string]os.FileMode{parent: 0o700, vol: 0o777} {
			fi, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != want {
				t.Errorf("mode of %s = %v, want %v (older volumes: %v)", dir, got, want, older)
			}
		}
	}
}
