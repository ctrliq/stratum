//go:build unix

package upgrade

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestCopyFileAppliesModePastUmask: os.WriteFile applies its mode only on
// create and through the umask, so the permissions have to be chmodded on
// explicitly. This is what makes the identical-content skip below able to
// match — a 0o755 install that landed 0o750 would be re-installed on every
// single rollback.
func TestCopyFileAppliesModePastUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)

	dir := t.TempDir()
	src := filepath.Join(dir, "kubelet.bak")
	dst := filepath.Join(dir, "kubelet")
	if err := os.WriteFile(src, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(io.Discard, src, dst, 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want -rwxr-xr-x (the umask must not reach an installed binary)", fi.Mode().Perm())
	}
	// Now identical in content AND mode, so a second copy must be a no-op.
	if err := copyFile(io.Discard, src, dst, 0o755); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fi, after) {
		t.Error("an identical file was re-installed — the no-op guard never matches, so every rollback rewrites everything")
	}
}
