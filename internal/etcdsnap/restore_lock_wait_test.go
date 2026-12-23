package etcdsnap

import (
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/etcddata"
	"github.com/ctrliq/stratum/internal/nodelock"
	"github.com/ctrliq/stratum/internal/version"
)

// Restore waits a short while for each of its two locks, which a scheduled
// backup takes briefly, and refuses when one is still held after that. This
// drives the production wiring; the snapshot does not exist, so a restore that
// gets both locks stops at the snapshot check, before any host effect.
func TestRestoreWaitsForHeldLocks(t *testing.T) {
	dir := t.TempDir()
	oldNode, oldData, oldEtcd, oldStart := version.NodeUpgradeLockPath, version.DataDir, version.EtcdDataDir, version.StartLockPath
	oldWait, oldEvery := lockWait, lockEvery
	t.Cleanup(func() {
		version.NodeUpgradeLockPath, version.DataDir, version.EtcdDataDir, version.StartLockPath = oldNode, oldData, oldEtcd, oldStart
		lockWait, lockEvery = oldWait, oldEvery
	})
	version.NodeUpgradeLockPath = filepath.Join(dir, "node.lock")
	version.DataDir = filepath.Join(dir, "data")
	version.EtcdDataDir = filepath.Join(dir, "data", "etcd")
	version.StartLockPath = filepath.Join(dir, "start.lock")
	lockEvery = 10 * time.Millisecond

	o := RestoreOptions{Snapshot: filepath.Join(dir, "missing.db"), PeerURL: testPeer, InitialCluster: testLedger}
	nested := o
	nested.NodeLockHeld = true
	node := func() (func(), error) { return nodelock.Acquire("node-state backup") }
	data := func() (func(), error) { return etcddata.Lock(version.EtcdDataDir) }

	for _, tc := range []struct {
		name    string
		hold    func() (func(), error)
		opts    RestoreOptions
		refusal string
	}{
		{"node lock", node, o, "node-state backup is already running"},
		{"data lock", data, o, "nothing was stopped"},
		{"data lock in a rollback", data, nested, "nothing was stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, err := tc.hold()
			if err != nil {
				t.Fatal(err)
			}
			held = sync.OnceFunc(held)
			defer held()
			lockWait = 100 * time.Millisecond
			start := time.Now()
			err = Restore(io.Discard, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("with the lock held past the wait: error = %v, want %q", err, tc.refusal)
			}
			if took := time.Since(start); took < lockWait {
				t.Errorf("gave up after %s, before the %s wait", took, lockWait)
			}

			lockWait = 5 * time.Second
			timer := time.AfterFunc(60*time.Millisecond, held)
			defer timer.Stop()
			err = Restore(io.Discard, tc.opts)
			if err == nil || !strings.Contains(err.Error(), "etcd restore: snapshot "+o.Snapshot) {
				t.Fatalf("with the lock released during the wait: error = %v, want the restore past both locks", err)
			}
		})
	}
}
