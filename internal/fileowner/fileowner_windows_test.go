//go:build windows

package fileowner

import (
	"os"
	"testing"
)

func TestUIDReportsNoOwner(t *testing.T) {
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := UID(fi); ok {
		t.Fatal("UID reported an owner on Windows")
	}
}
