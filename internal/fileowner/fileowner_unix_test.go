//go:build unix

package fileowner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUIDIsTheCreatingUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	uid, ok := UID(fi)
	if !ok || uid != uint32(os.Geteuid()) {
		t.Fatalf("UID = %d, %v; want %d, true", uid, ok, os.Geteuid())
	}
}
