package etcdsnap

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/etcddata"
	"github.com/ctrliq/stratum/internal/nodelock"
	"github.com/ctrliq/stratum/internal/version"
)

const dataLockRefusal = "etcd restore did not stop any services or change the datastore"

// redirectRestore points every path the production wiring reads before its
// first host effect at a temp dir. The snapshot does not exist, so a restore
// that gets both locks stops at the snapshot check.
func redirectRestore(t *testing.T) (dir string, o RestoreOptions) {
	t.Helper()
	dir = t.TempDir()
	swap(t, &version.NodeUpgradeLockPath, filepath.Join(dir, "node.lock"))
	swap(t, &version.DataDir, filepath.Join(dir, "data"))
	swap(t, &version.EtcdDataDir, filepath.Join(dir, "data", "etcd"))
	swap(t, &version.StartLockPath, filepath.Join(dir, "start.lock"))
	swap(t, &lockWait, 5*time.Second)
	swap(t, &lockEvery, 10*time.Millisecond)
	return dir, RestoreOptions{Snapshot: filepath.Join(dir, "missing.db"), PeerURL: testPeer, InitialCluster: testLedger}
}

func holdRestoreNodeLock() (func(), error) { return nodelock.Acquire("node-state backup") }

func holdRestoreDataLock() (func(), error) { return etcddata.Lock(version.EtcdDataDir) }

// mustHold takes a lock and returns a release that is safe to call twice.
func mustHold(t *testing.T, hold func() (func(), error)) func() {
	t.Helper()
	release, err := hold()
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	t.Cleanup(release)
	return release
}

// Restore waits a short while for each of its two locks, which a scheduled
// backup takes briefly, and refuses when one is still held after that.
func TestRestoreWaitsForHeldLocks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hold    func() (func(), error)
		nested  bool
		refusal string
	}{
		{"node lock", holdRestoreNodeLock, false, "node-state backup is already running"},
		{"data lock", holdRestoreDataLock, false, dataLockRefusal},
		{"data lock in a rollback", holdRestoreDataLock, true, dataLockRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, o := redirectRestore(t)
			o.NodeLockHeld = tc.nested
			held := mustHold(t, tc.hold)

			lockWait = 100 * time.Millisecond
			start := time.Now()
			err := Restore(io.Discard, o)
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("with the lock held past the wait: error = %v, want %q", err, tc.refusal)
			}
			if took := time.Since(start); took < lockWait {
				t.Errorf("gave up after %s, before the %s wait", took, lockWait)
			}

			lockWait = 5 * time.Second
			timer := time.AfterFunc(60*time.Millisecond, held)
			defer timer.Stop()
			err = Restore(io.Discard, o)
			if err == nil || !strings.Contains(err.Error(), "etcd restore: snapshot "+o.Snapshot) {
				t.Fatalf("with the lock released during the wait: error = %v, want the restore past both locks", err)
			}
		})
	}
}

// A restore cancelled while it waits for a lock stops there, and so does one
// that gets both locks with its context already cancelled: neither reaches the
// snapshot check, the first step after the locks.
func TestRestoreContextCancelledAtTheLocks(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func() (func(), error)
	}{
		{"waiting for the node lock", holdRestoreNodeLock},
		{"waiting for the data lock", holdRestoreDataLock},
		{"locks free", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, o := redirectRestore(t)
			if tc.hold != nil {
				mustHold(t, tc.hold)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.hold == nil {
				cancel()
			} else {
				time.AfterFunc(60*time.Millisecond, cancel)
			}

			start := time.Now()
			err := RestoreContext(ctx, io.Discard, o)
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), dataLockRefusal) {
				t.Fatalf("cancelled restore: error = %v, want context.Canceled saying nothing changed", err)
			}
			if took := time.Since(start); took >= lockWait/2 {
				t.Errorf("returned after %s, want well before the %s wait", took, lockWait)
			}
			// Both locks are free again for the next operation.
			if tc.hold == nil {
				mustHold(t, holdRestoreNodeLock)
				mustHold(t, holdRestoreDataLock)
			}
		})
	}
}

// Only a held lock is waited for: a lock that cannot be opened at all is
// reported at once, and not as a wait that ran out.
func TestRestoreReturnsOtherLockErrorsAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		breakIt  func(t *testing.T, dir string)
		wantText string
	}{
		{"node lock", func(t *testing.T, dir string) {
			version.NodeUpgradeLockPath = filepath.Join(dir, "absent", "node.lock")
		}, "node maintenance lock"},
		{"data lock", func(t *testing.T, dir string) {
			// A file where the lock's parent directory belongs.
			version.DataDir = filepath.Join(dir, "file", "data")
			if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, dataLockRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, o := redirectRestore(t)
			tc.breakIt(t, dir)
			start := time.Now()
			err := Restore(io.Discard, o)
			if err == nil || !strings.Contains(err.Error(), tc.wantText) || strings.Contains(err.Error(), "gave up") {
				t.Fatalf("error = %v, want the lock error itself", err)
			}
			if took := time.Since(start); took >= lockWait/2 {
				t.Errorf("returned after %s, want at once", took)
			}
		})
	}
}
