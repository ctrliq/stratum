package flock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func open(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestTryLockExcludesASecondDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, second := open(t, path), open(t, path)

	if err := TryLock(first); err != nil {
		t.Fatalf("first TryLock: %v", err)
	}
	if err := TryLock(second); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("second TryLock = %v, want ErrWouldBlock", err)
	}
	if err := Unlock(first); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := TryLock(second); err != nil {
		t.Fatalf("TryLock after Unlock: %v", err)
	}
}

func TestCloseReleasesTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, second := open(t, path), open(t, path)

	if err := TryLock(first); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := TryLock(second); err != nil {
		t.Fatalf("TryLock after the holder closed: %v", err)
	}
}

func TestLockedFileStaysReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	holder := open(t, path)
	if err := TryLock(holder); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.WriteAt([]byte("upgrade 42\n"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read a locked file: %v", err)
	}
	if string(got) != "upgrade 42\n" {
		t.Fatalf("read %q", got)
	}
}
