package upgrade

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/assets"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/version"
)

// fakeWinHost is a Windows worker's host: its service, its supervisor and
// the file moves an upgrade makes, which it records.
type fakeWinHost struct {
	unelevated bool
	untrusted  map[string]error
	svc        host.ServiceStatus
	svcErr     error
	build      string
	supervised bool
	ops        []string
	// failMoveTo fails the move whose destination has that base name.
	failMoveTo string
	ensureErr  error
	requestErr error
	startErr   error
	stamps     []string
}

func (f *fakeWinHost) node() winNode {
	return winNode{
		elevated:        func() bool { return !f.unelevated },
		trusted:         func(path string) error { return f.untrusted[path] },
		service:         func() (host.ServiceStatus, error) { return f.svc, f.svcErr },
		supervisorBuild: func() (string, bool) { return f.build, f.supervised },
		ensureRestarts: func() error {
			f.ops = append(f.ops, "ensure the service restarts")
			return f.ensureErr
		},
		requestRestart: func(delay time.Duration) error {
			f.ops = append(f.ops, fmt.Sprintf("request a restart in %v", delay))
			return f.requestErr
		},
		startService: func() error {
			f.ops = append(f.ops, "start the service")
			return f.startErr
		},
		move: func(from, to string) error {
			f.ops = append(f.ops, "move "+filepath.Base(from)+" to "+filepath.Base(to))
			if filepath.Base(to) == f.failMoveTo {
				return errors.New("access is denied")
			}
			if _, err := os.Lstat(to); err == nil {
				return fmt.Errorf("%s already exists", to)
			}
			return os.Rename(from, to)
		},
		stamp: func() string {
			ts := f.stamps[0]
			if len(f.stamps) > 1 {
				f.stamps = f.stamps[1:]
			}
			return ts
		},
	}
}

const (
	winOldBuild = "the build that is installed"
	winNewBuild = "the build being installed"
	winStamp    = "20260102-030405"
)

// winWorker is a Windows worker whose service runs the installed binary, and
// the staged binary an upgrade is run from.
func winWorker(t *testing.T) (h *fakeWinHost, self string) {
	t.Helper()
	root := t.TempDir()
	redirect(t, &stratumInstallPath, filepath.Join(root, "Program Files", "stratum", "stratum.exe"))
	redirect(t, &version.NodeUpgradeLockPath, filepath.Join(root, "run-upgrade.lock"))
	redirect(t, &version.DataDir, filepath.Join(root, "data"))
	redirect(t, &version.BinDir, filepath.Join(root, "data", "bin"))
	redirect(t, &version.BuildID, "new-build-id")
	writeFile(t, stratumInstallPath, winOldBuild, 0o755)
	self = filepath.Join(root, "data", "upgrade", "stratum.exe")
	writeFile(t, self, winNewBuild, 0o755)
	oldSelf, oldPayload := selfExecutable, stagedPayload
	selfExecutable = func() (string, error) { return self, nil }
	stagedPayload = func(string) error { return nil }
	t.Cleanup(func() { selfExecutable, stagedPayload = oldSelf, oldPayload })
	return &fakeWinHost{
		svc:        host.ServiceStatus{Installed: true, Running: true, Exe: stratumInstallPath},
		build:      "old-build-id",
		supervised: true,
		stamps:     []string{winStamp},
	}, self
}

func fileHolds(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}
}

func installDirNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(stratumInstallPath))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestWindowsUpgradeMovesTheRunningBinaryAsideAndAsksTheServiceToRestart(t *testing.T) {
	h, self := winWorker(t)
	var out bytes.Buffer
	if err := h.node().upgrade(&out, NodeOptions{From: self, ExpectBuild: "new-build-id"}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	fileHolds(t, stratumInstallPath+".bak-"+winStamp, winOldBuild)
	fileHolds(t, self, winNewBuild)
	want := []string{
		"move stratum.exe to stratum.exe.bak-" + winStamp,
		"move stratum.exe.new-" + winStamp + " to stratum.exe",
		"ensure the service restarts",
		"request a restart in 10s",
	}
	if !slices.Equal(h.ops, want) {
		t.Errorf("ops = %q, want %q", h.ops, want)
	}
	if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe", "stratum.exe.bak-" + winStamp}) {
		t.Errorf("the install directory holds %q; want the binary and its backup only", names)
	}
	if !strings.Contains(out.String(), "rollback") || !strings.Contains(out.String(), "stratum.exe.bak-"+winStamp) {
		t.Errorf("the output does not name the backup and how to restore it:\n%s", out.String())
	}
}

func TestWindowsUpgradeBackupIsWhatRollbackAndPruningFind(t *testing.T) {
	h, self := winWorker(t)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	sets, err := scanBackupSets()
	if err != nil {
		t.Fatal(err)
	}
	ts, items := newestSet(sets)
	if ts != winStamp || len(items) != 1 || items[0].dst != stratumInstallPath || items[0].bak != stratumInstallPath+".bak-"+winStamp {
		t.Errorf("the backup scan found %q %+v; want the binary the upgrade moved aside", ts, items)
	}
}

func TestWindowsUpgradeRefusesBeforeItChangesAnything(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(h *fakeWinHost, self string, o *NodeOptions)
		want    string
	}{
		"a staged binary someone else could have changed": {
			func(h *fakeWinHost, self string, _ *NodeOptions) {
				h.untrusted = map[string]error{self: errors.New(self + " can be changed by BU")}
			}, "can be changed by BU",
		},
		"another build than the rollout's": {
			func(_ *fakeWinHost, _ string, o *NodeOptions) { o.ExpectBuild = "some-other-build" }, "some-other-build",
		},
		"another file than the rollout's": {
			func(_ *fakeWinHost, _ string, o *NodeOptions) { o.ExpectSHA256 = strings.Repeat("0", 64) }, "sha256",
		},
		"another Kubernetes version than the target": {
			func(_ *fakeWinHost, _ string, o *NodeOptions) { o.Target = "v0.0.1" }, "v0.0.1",
		},
		"a binary without a payload": {
			func(_ *fakeWinHost, _ string, _ *NodeOptions) {
				stagedPayload = func(string) error { return assets.ErrNoPayload }
			}, "no embedded payload",
		},
		"a session that is not elevated": {
			func(h *fakeWinHost, _ string, _ *NodeOptions) { h.unelevated = true }, "elevated",
		},
		"a node started by hand": {
			func(h *fakeWinHost, _ string, _ *NodeOptions) { h.svc.Running = false }, "started by hand",
		},
		"a service whose supervisor does not answer": {
			func(h *fakeWinHost, _ string, _ *NodeOptions) { h.supervised = false }, "does not answer",
		},
		"a service that starts another binary": {
			func(h *fakeWinHost, _ string, _ *NodeOptions) { h.svc.Exe = `C:\Program Files\other\stratum.exe` }, "starts",
		},
		"a service that cannot be queried": {
			func(h *fakeWinHost, _ string, _ *NodeOptions) { h.svcErr = errors.New("the RPC server is unavailable") }, "RPC server",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, self := winWorker(t)
			o := NodeOptions{From: self}
			tt.prepare(h, self, &o)
			err := h.node().upgrade(&bytes.Buffer{}, o)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("upgrade = %v, want a refusal naming %q", err, tt.want)
			}
			if len(h.ops) != 0 {
				t.Errorf("the refusal came after %q", h.ops)
			}
			fileHolds(t, stratumInstallPath, winOldBuild)
			if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe"}) {
				t.Errorf("the install directory holds %q after a refusal", names)
			}
		})
	}
}

func TestWindowsUpgradeRefusesAFromThatIsNotTheRunningBinary(t *testing.T) {
	h, _ := winWorker(t)
	other := filepath.Join(t.TempDir(), "other.exe")
	writeFile(t, other, "another binary", 0o755)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: other}); err == nil || !strings.Contains(err.Error(), "not the executing binary") {
		t.Fatalf("upgrade = %v, want a refusal of a --from that is not this binary", err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
}

func TestWindowsUpgradeCheckAnswersWithoutChangingAnything(t *testing.T) {
	h, self := winWorker(t)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self, Check: true}); !errors.Is(err, ErrUpgradeNeeded) {
		t.Fatalf("--check on a node that runs another build = %v, want ErrUpgradeNeeded", err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)

	writeFile(t, stratumInstallPath, winNewBuild, 0o755)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self, Check: true}); !errors.Is(err, ErrUpgradeNeeded) {
		t.Fatalf("--check with the binary installed but the service still on the old build = %v, want ErrUpgradeNeeded", err)
	}
	h.build = "new-build-id"
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self, Check: true}); err != nil {
		t.Fatalf("--check on a node that runs this build = %v, want nil", err)
	}
	h.unelevated = true
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self, Check: true}); err != nil {
		t.Fatalf("--check asks for elevation it does not need: %v", err)
	}
	if len(h.ops) != 0 {
		t.Errorf("--check did %q", h.ops)
	}
}

func TestWindowsUpgradeOfANodeOnThisBuildDoesNothing(t *testing.T) {
	h, self := winWorker(t)
	writeFile(t, stratumInstallPath, winNewBuild, 0o755)
	h.build = "new-build-id"
	var out bytes.Buffer
	if err := h.node().upgrade(&out, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	if len(h.ops) != 0 || !strings.Contains(out.String(), "nothing to do") {
		t.Errorf("ops = %q, output %q; want nothing done and said so", h.ops, out.String())
	}
}

func TestWindowsUpgradeFinishesARunThatInstalledButDidNotRestart(t *testing.T) {
	h, self := winWorker(t)
	writeFile(t, stratumInstallPath, winNewBuild, 0o755)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"ensure the service restarts", "request a restart in 10s"}; !slices.Equal(h.ops, want) {
		t.Errorf("ops = %q, want %q: no second swap, only the restart", h.ops, want)
	}
	if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe"}) {
		t.Errorf("the install directory holds %q; a binary that is already this build needs no backup", names)
	}
}

func TestWindowsUpgradeStartsAStoppedService(t *testing.T) {
	h, self := winWorker(t)
	h.svc.Running, h.supervised = false, false
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	if last := h.ops[len(h.ops)-1]; last != "start the service" || slices.Contains(h.ops, "request a restart in 10s") {
		t.Errorf("ops = %q; want the stopped service started, and no restart asked of a supervisor that is not there", h.ops)
	}
}

func TestWindowsUpgradeOnAHostWithoutTheServiceInstallsAndSaysHowToStart(t *testing.T) {
	h, self := winWorker(t)
	h.svc, h.supervised = host.ServiceStatus{}, false
	var out bytes.Buffer
	if err := h.node().upgrade(&out, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	if !strings.Contains(out.String(), "up --worker") {
		t.Errorf("the output does not say how to start the node:\n%s", out.String())
	}
}

func TestWindowsUpgradeInstallsWhereNothingWasInstalled(t *testing.T) {
	h, self := winWorker(t)
	h.svc, h.supervised = host.ServiceStatus{}, false
	if err := os.RemoveAll(filepath.Dir(stratumInstallPath)); err != nil {
		t.Fatal(err)
	}
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe"}) {
		t.Errorf("the install directory holds %q; with nothing installed there is nothing to back up", names)
	}
}

func TestWindowsUpgradeSaysWhereTheBinariesAreWhenNeitherCanBeMovedIn(t *testing.T) {
	h, self := winWorker(t)
	h.failMoveTo = "stratum.exe"
	err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self})
	bak, staged := stratumInstallPath+".bak-"+winStamp, stratumInstallPath+".new-"+winStamp
	if err == nil || !strings.Contains(err.Error(), bak) || !strings.Contains(err.Error(), staged) {
		t.Fatalf("upgrade = %v, want an error naming where the old and the new binary are", err)
	}
	fileHolds(t, bak, winOldBuild)
	fileHolds(t, staged, winNewBuild)
	want := []string{
		"move stratum.exe to stratum.exe.bak-" + winStamp,
		"move stratum.exe.new-" + winStamp + " to stratum.exe",
		"move stratum.exe.bak-" + winStamp + " to stratum.exe",
	}
	if !slices.Equal(h.ops, want) {
		t.Errorf("ops = %q, want %q: the old binary tried back, and no restart onto a binary that is not there", h.ops, want)
	}
}

func TestWindowsReplaceInstalledMovesTheBinaryBackAfterAFailedInstall(t *testing.T) {
	h, self := winWorker(t)
	n := h.node()
	real := n.move
	n.move = func(from, to string) error {
		if strings.Contains(filepath.Base(from), winStagedInfix) {
			return errors.New("access is denied")
		}
		return real(from, to)
	}
	moved, err := n.replaceInstalled(&bytes.Buffer{}, self, stratumInstallPath+".bak-"+winStamp, winStamp)
	if err == nil || moved {
		t.Fatalf("replaceInstalled = %v, %v; want a failure with nothing left moved", moved, err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
	if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe"}) {
		t.Errorf("the install directory holds %q; want the old binary alone, as before", names)
	}
}

func TestWindowsUpgradeLeavesTheSwapInPlaceWhenTheRestartCannotBeAsked(t *testing.T) {
	h, self := winWorker(t)
	h.requestErr = errors.New("connection refused")
	err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self})
	if err == nil || !strings.Contains(err.Error(), "Restart-Service") {
		t.Fatalf("upgrade = %v, want the failure with how to restart by hand", err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	fileHolds(t, stratumInstallPath+".bak-"+winStamp, winOldBuild)
}

func TestWindowsUpgradeKeepsTheNewestBackupsOnly(t *testing.T) {
	h, self := winWorker(t)
	for _, ts := range []string{"20250101-000000", "20250201-000000", "20250301-000000"} {
		writeFile(t, stratumInstallPath+".bak-"+ts, "an older build", 0o755)
	}
	writeFile(t, stratumInstallPath+".bak-notastamp", "someone's own copy", 0o755)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	want := []string{"stratum.exe", "stratum.exe.bak-20250301-000000", "stratum.exe.bak-" + winStamp, "stratum.exe.bak-notastamp"}
	if names := installDirNames(t); !slices.Equal(names, want) {
		t.Errorf("the install directory holds %q, want %q", names, want)
	}
}

func TestWindowsUpgradeDryRunChangesNothing(t *testing.T) {
	h, self := winWorker(t)
	h.unelevated = true
	var out bytes.Buffer
	if err := h.node().upgrade(&out, NodeOptions{From: self, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
	if len(h.ops) != 0 || !strings.Contains(out.String(), "would move") || !strings.Contains(out.String(), "restart") {
		t.Errorf("ops = %q, output:\n%s", h.ops, out.String())
	}
}

func TestWindowsUpgradeImportImagesHasNothingToImport(t *testing.T) {
	h, self := winWorker(t)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self, ImportImages: true}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
	if len(h.ops) != 0 {
		t.Errorf("--import-images did %q", h.ops)
	}
}

func TestWindowsUpgradeSweepsWhatAnEarlierRunLeft(t *testing.T) {
	h, self := winWorker(t)
	writeFile(t, stratumInstallPath+".new-20250101-000000", "a copy an interrupted run left", 0o755)
	writeFile(t, stratumInstallPath+".old-20250101-000000", "a binary a rollback moved out", 0o755)
	writeFile(t, stratumInstallPath+".old-mine", "not stratum's", 0o755)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	want := []string{"stratum.exe", "stratum.exe.bak-" + winStamp, "stratum.exe.old-mine"}
	if names := installDirNames(t); !slices.Equal(names, want) {
		t.Errorf("the install directory holds %q, want %q", names, want)
	}
}

// upgradedWinWorker is a Windows worker one upgrade on, with the build it
// replaced kept as its backup.
func upgradedWinWorker(t *testing.T) *fakeWinHost {
	t.Helper()
	h, self := winWorker(t)
	if err := h.node().upgrade(&bytes.Buffer{}, NodeOptions{From: self}); err != nil {
		t.Fatal(err)
	}
	h.ops, h.build = nil, "new-build-id"
	h.stamps = []string{"20260103-000000"}
	return h
}

func TestWindowsRollbackRestoresTheBackupAndAsksTheServiceToRestart(t *testing.T) {
	h := upgradedWinWorker(t)
	if err := h.node().rollback(&bytes.Buffer{}, RollbackOptions{}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
	fileHolds(t, stratumInstallPath+".bak-"+winStamp, winOldBuild)
	want := []string{
		"move stratum.exe to stratum.exe.old-20260103-000000",
		"move stratum.exe.new-20260103-000000 to stratum.exe",
		"ensure the service restarts",
		"request a restart in 10s",
	}
	if !slices.Equal(h.ops, want) {
		t.Errorf("ops = %q, want %q", h.ops, want)
	}
	if names := installDirNames(t); !slices.Equal(names, []string{"stratum.exe", "stratum.exe.bak-" + winStamp}) {
		t.Errorf("the install directory holds %q; want the restored binary and the backup it came from", names)
	}
}

func TestWindowsRollbackTwiceRestoresTheSameBinaryOnce(t *testing.T) {
	h := upgradedWinWorker(t)
	if err := h.node().rollback(&bytes.Buffer{}, RollbackOptions{}); err != nil {
		t.Fatal(err)
	}
	h.ops = nil
	if err := h.node().rollback(&bytes.Buffer{}, RollbackOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"ensure the service restarts", "request a restart in 10s"}; !slices.Equal(h.ops, want) {
		t.Errorf("ops = %q, want %q: the binary is already restored", h.ops, want)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
}

func TestWindowsRollbackRestoresABinaryThatIsMissing(t *testing.T) {
	h := upgradedWinWorker(t)
	h.svc.Running, h.supervised = false, false
	if err := os.Remove(stratumInstallPath); err != nil {
		t.Fatal(err)
	}
	if err := h.node().rollback(&bytes.Buffer{}, RollbackOptions{}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winOldBuild)
	if last := h.ops[len(h.ops)-1]; last != "start the service" {
		t.Errorf("ops = %q; want the stopped service started on the restored binary", h.ops)
	}
}

func TestWindowsRollbackRefusesBeforeItChangesAnything(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(h *fakeWinHost, o *RollbackOptions)
		want    string
	}{
		"no backup": {func(*fakeWinHost, *RollbackOptions) {
			_ = os.Remove(stratumInstallPath + ".bak-" + winStamp)
		}, "no backup"},
		"an etcd snapshot":               {func(_ *fakeWinHost, o *RollbackOptions) { o.EtcdSnapshot = "snap.db" }, "worker"},
		"a session that is not elevated": {func(h *fakeWinHost, _ *RollbackOptions) { h.unelevated = true }, "elevated"},
		"a node started by hand":         {func(h *fakeWinHost, _ *RollbackOptions) { h.svc.Running = false }, "started by hand"},
		"a backup someone else could have changed": {func(h *fakeWinHost, _ *RollbackOptions) {
			h.untrusted = map[string]error{stratumInstallPath + ".bak-" + winStamp: errors.New("it can be changed by BU")}
		}, "can be changed by BU"},
	} {
		t.Run(name, func(t *testing.T) {
			h := upgradedWinWorker(t)
			var o RollbackOptions
			tt.prepare(h, &o)
			err := h.node().rollback(&bytes.Buffer{}, o)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("rollback = %v, want a refusal naming %q", err, tt.want)
			}
			if len(h.ops) != 0 {
				t.Errorf("the refusal came after %q", h.ops)
			}
			fileHolds(t, stratumInstallPath, winNewBuild)
		})
	}
}

func TestWindowsRollbackDryRunChangesNothing(t *testing.T) {
	h := upgradedWinWorker(t)
	var out bytes.Buffer
	if err := h.node().rollback(&out, RollbackOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	fileHolds(t, stratumInstallPath, winNewBuild)
	if len(h.ops) != 0 || !strings.Contains(out.String(), "would restore") {
		t.Errorf("ops = %q, output:\n%s", h.ops, out.String())
	}
}
