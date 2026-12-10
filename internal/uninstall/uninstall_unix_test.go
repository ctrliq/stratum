//go:build unix

package uninstall

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/version"
)

func TestStartLockHeld(t *testing.T) {
	// Sequential by swap's stated exception: the start-lock path is shared
	// package state in internal/version, redirected here for the whole binary.
	oldPath := version.StartLockPath
	version.StartLockPath = filepath.Join(t.TempDir(), "start.lock")
	t.Cleanup(func() { version.StartLockPath = oldPath })
	if busy, err := startLockHeld(); err != nil || busy {
		t.Fatalf("unheld start lock: busy=%v err=%v", busy, err)
	}
	f, err := os.OpenFile(version.StartLockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if busy, err := startLockHeld(); err != nil || !busy {
		t.Fatalf("held start lock: busy=%v err=%v", busy, err)
	}
}

// TestRunStopsAManuallyLaunchedTopLevelProcess is a regression test: a node
// started by hand (not through systemd) has its unit loaded but
// ActiveState=inactive — systemctl stop is a real no-op there, since systemd
// never tracked an active instance to signal — so uninstall must find and stop
// the actual `stratum up` process on its own, and confirm it is really gone: no
// top-level process left behind, and the start lock it held released. Uses the
// real start lock (internal/etcddata's flock) so "released" is a genuine
// OS-level fact, not just a mocked bookkeeping flag. Stopping at
// stopSystemdUnit's no-op would leave the process (and its start lock)
// surviving the whole teardown.
func TestRunStopsAManuallyLaunchedTopLevelProcess(t *testing.T) {
	_, fx := runNode(t, "worker")
	fx.stopTopLevelFn = func() error { return stopTopLevelProcess(fx) } // undo stubTeardown's no-op: exercise the real logic
	swap(t, &topLevelStopWait, 50*time.Millisecond)
	swap(t, &topLevelKillWait, 50*time.Millisecond)
	swap(t, &pollInterval, time.Millisecond)

	oldPath := version.StartLockPath
	version.StartLockPath = filepath.Join(t.TempDir(), "start.lock")
	t.Cleanup(func() { version.StartLockPath = oldPath })
	lockFile, err := os.OpenFile(version.StartLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lockFile.Close() }) // no-op once SIGTERM below already closed it
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	const fakePID = 999999
	fakeProc(t, fx, map[int]string{fakePID: "S 1"}) // scanTopLevel's startTime read needs a real /proc/<pid>/stat
	alive := []int{fakePID}
	var terminated bool
	fx.topLevelPIDs = func() ([]int, error) { return slices.Clone(alive), nil }
	fx.signalPID = func(pid int, sig syscall.Signal) error {
		if pid == fakePID && sig == syscall.SIGTERM {
			terminated = true
			alive = nil
			// The real effect of SIGTERM reaching stratum up: the process
			// exits and the OS releases every flock it held — simulated here
			// by closing the same fd the "process" was holding.
			lockFile.Close()
		}
		return nil
	}

	if err := runUninstall(io.Discard, true, fx); err != nil {
		t.Fatalf("runUninstall(io.Discard, true, fx) = %v", err)
	}
	if !terminated {
		t.Fatal("uninstall never signalled the manually launched top-level process")
	}
	pids, err := fx.topLevelPIDs()
	if err != nil || len(pids) != 0 {
		t.Fatalf("top-level process left behind: pids=%v err=%v", pids, err)
	}
	if busy, err := startLockHeld(); err != nil || busy {
		t.Fatalf("start lock still held after uninstall: busy=%v err=%v", busy, err)
	}
}
