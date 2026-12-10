//go:build windows

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckTreeAcceptsWhatThisProcessMade(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkTree(root); err != nil {
		t.Errorf("checkTree = %v; want nil", err)
	}
}

func TestCheckTreeRefusesALink(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "link")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	err := checkTree(root)
	if err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("checkTree = %v; want a refusal naming the link", err)
	}
}

func TestTrustedDirRefusesAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := trustedDir(path); err == nil {
		t.Error("trustedDir on a file = nil; want an error")
	}
}
