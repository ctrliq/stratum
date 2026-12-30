package upgrade

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/etcddata"
	"github.com/ctrliq/stratum/internal/version"
)

// A rollback cancelled while its etcd restore waits for the data lock does not
// restore etcd once the lock frees. This runs the real restore; its snapshot
// does not exist, so one that ignored the cancellation stops at the snapshot
// check, before any host effect.
func TestRollbackCancelledWhileTheRestoreWaits(t *testing.T) {
	for _, binaries := range []bool{false, true} {
		name := "snapshot only"
		if binaries {
			name = "binaries rolled back first"
		}
		t.Run(name, func(t *testing.T) {
			var restarted *[]string
			if binaries {
				restarted = rollbackRestartFixture(t, "")
			} else {
				resumeFixture(t)
			}
			if err := writeUpgradeMarker(io.Discard, upgradeMarker{TS: "20260928-100000", Target: "v1.37.9"}); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			redirect(t, &version.NodeUpgradeLockPath, filepath.Join(dir, "node.lock"))
			redirect(t, &version.EtcdDataDir, filepath.Join(dir, "etcd"))
			redirect(t, &version.StartLockPath, filepath.Join(dir, "start.lock"))
			release, err := etcddata.Lock(version.EtcdDataDir)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			freed := make(chan struct{})
			swap(t, &rollbackNodeIP, func() (string, error) { return "192.0.2.10", nil })
			// The member guard is the last step before the restore.
			swap(t, &rollbackMemberIPs, func(string) ([]string, error) {
				time.AfterFunc(100*time.Millisecond, func() {
					cancel()
					release()
					close(freed)
				})
				return []string{"192.0.2.10"}, nil
			})

			err = RollbackNodeContext(ctx, io.Discard, RollbackOptions{SoakSec: 1, EtcdSnapshot: filepath.Join(dir, "missing.db")})
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "etcd was not restored") {
				t.Fatalf("cancelled rollback = %v, want context.Canceled saying etcd was not restored", err)
			}
			<-freed
			if m, _ := readUpgradeMarker(); m == nil {
				t.Error("the marker was removed though etcd was not restored")
			}
			if !binaries {
				return
			}
			kubelet, err := os.ReadFile(filepath.Join(version.BinDir, "kubelet"))
			if err != nil || string(kubelet) != "old" || !strings.Contains(strings.Join(*restarted, ","), "kubelet") {
				t.Errorf("kubelet = %q (%v), restarted %q; want the rolled back binary left running", kubelet, err, *restarted)
			}
		})
	}
}
