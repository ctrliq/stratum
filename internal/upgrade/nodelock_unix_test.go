//go:build unix

package upgrade

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/ctrliq/stratum/internal/nodelock"
	"github.com/ctrliq/stratum/internal/version"
)

// TestNewNodeLockStillArbitratesByFlock pins the mixed-release host pin,
// holding direction: the new lockNode records "op pid" in the lock file, but
// the lock itself must still be the released flock. A released binary takes a
// raw syscall.Flock on a fresh descriptor; while the new code holds the lock,
// that raw taker must be refused. A rewrite to a pid file, a different lock
// kind, or a moved path would pass every record-format test and still let an
// old and a new binary run one host at once.
func TestNewNodeLockStillArbitratesByFlock(t *testing.T) {
	redirect(t, &version.NodeUpgradeLockPath, filepath.Join(t.TempDir(), "upgrade.lock"))
	release, err := nodelock.Acquire("upgrade")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// What a released binary's lockNode does: open the path, flock it.
	f, err := os.OpenFile(version.NodeUpgradeLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		t.Fatal("a released-style raw flock took the node lock while the run holds it — the lock does not arbitrate by flock")
	}
}

// TestHelperHoldRawNodeLock is not a test. Re-executed with holdRawFlockEnv set
// to a lock path, it takes a raw syscall.Flock there, records its pid the way
// lockNode does, and holds until killed or its parent dies — what a released
// binary's lockNode leaves behind.
func TestHelperHoldRawNodeLock(t *testing.T) {
	path := os.Getenv(holdRawFlockEnv)
	if path == "" {
		t.Skip("helper process only")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }()
	fmt.Println("held")
	// Held until the parent closes stdin or dies, not parked on select {}:
	// with every goroutine parked, a test binary without cgo — what macOS
	// builds by default — dies of the runtime's deadlock detector milliseconds after
	// saying "held", and the kernel drops the lock with it. A blocked read
	// keeps a thread in a syscall, which that detector counts as running.
	_, _ = io.Copy(io.Discard, os.Stdin)
}
