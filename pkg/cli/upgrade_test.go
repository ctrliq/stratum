package cli

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/upgrade"
	"github.com/ctrliq/stratum/internal/version"
)

// TestUpgradeClusterRefusesAnUnstampedBuildBeforeItsOwnGates pins the
// upgrade-side half of the stamp guard (its command cases live in
// up_test.go): the refusal precedes the command's own gates — the --yes
// confirmation and the orchestrator's --from precondition — and an explicit
// --target does not buy an unstamped binary out of it, because its node
// images render :unknown whatever Kubernetes version the rollout aims at.
// The admin kubeconfig points into a temp dir, so even while the refusal is
// missing the red path stops at the client build and touches no host. FAILS
// WITHOUT THE FIX: the command reaches its gates and the orchestrator
// instead of refusing.
func TestUpgradeClusterRefusesAnUnstampedBuildBeforeItsOwnGates(t *testing.T) {
	old := version.K8sVersion
	version.K8sVersion = "unknown"
	t.Cleanup(func() { version.K8sVersion = old })
	oldAdmin := version.AdminConf
	version.AdminConf = filepath.Join(t.TempDir(), "admin.conf")
	t.Cleanup(func() { version.AdminConf = oldAdmin })

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"before the confirmation gate", []string{"upgrade", "--cluster"}},
		{"with every orchestrator precondition satisfied", []string{"upgrade", "--cluster", "--yes",
			"--from", filepath.Join(t.TempDir(), "stratum-next"),
			"--target", "v1.37.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewRootCommand()
			root.SetArgs(tc.args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			assertStampRefusal(t, root.Execute())
		})
	}
}

// TestUpgradeCommandAcceptsTheOrchestratorsArgv pins the node's half of the
// upgrade argv contract: the cluster orchestrator runs the staged binary on
// every node's Job with the flags nodeUpgradeArgv and nodeCheckArgv build
// (internal/upgrade/orchestrate.go), and a node binary that
// stops accepting one of them fails every node Job of a rollout that an
// orchestrator of the current release is still driving — including a rollout
// already in flight when the flag changes.
//
// The argv is written out by hand, with a comment naming its builders,
// because those are unexported in internal/upgrade and importing them into
// this test's expectations would widen the package for the test's sake. The
// command is parsed, never run.
func TestUpgradeCommandAcceptsTheOrchestratorsArgv(t *testing.T) {
	const (
		from   = "/var/lib/stratum/upgrade/stratum-next"
		target = "v1.37.1"
		build  = "0123abcd" // readStagedBuild's build ID
		sum    = "feedface" // hex sha256 of the staged binary
	)
	for _, tc := range []struct {
		name string
		// argv is what follows the binary path and "upgrade" in the Job's
		// exec: stagedUpgradeArgv's --from/--target/--expect-build/
		// --expect-sha256, then nodeUpgradeArgv's --soak and optional
		// --skip-snapshot and --keep-cordon, nodeCheckArgv's --check, or
		// nodeImportImagesArgv's --import-images.
		argv             []string
		wantSoak         int
		wantSkipSnapshot bool
		wantKeepCordon   bool
		wantCheck        bool
		wantImportImages bool
	}{
		{
			name: "per-node upgrade Job",
			argv: []string{"--from", from, "--target", target,
				"--expect-build", build, "--expect-sha256", sum,
				"--soak", "5", "--skip-snapshot"},
			wantSoak:         5,
			wantSkipSnapshot: true,
		},
		{
			name: "per-node upgrade Job of a control plane with post-upgrade checks",
			argv: []string{"--from", from, "--target", target,
				"--expect-build", build, "--expect-sha256", sum,
				"--soak", "15", "--keep-cordon"},
			wantSoak:       15,
			wantKeepCordon: true,
		},
		{
			name: "build-check Job",
			argv: []string{"--from", from, "--target", target,
				"--expect-build", build, "--expect-sha256", sum,
				"--check"},
			wantCheck: true,
			// The check Job sends no --soak and no --skip-snapshot; it must
			// land on the command's own defaults, not on a zero that would
			// change what a later upgrade in the same process would do.
			wantSoak: 15,
		},
		{
			name: "image-import Job",
			argv: []string{"--from", from, "--target", target,
				"--expect-build", build, "--expect-sha256", sum,
				"--import-images"},
			wantImportImages: true,
			wantSoak:         15,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newUpgradeCommand()
			if err := cmd.ParseFlags(tc.argv); err != nil {
				t.Fatalf("the upgrade command rejected the orchestrator's argv %q: %v", tc.argv, err)
			}
			fs := cmd.Flags()
			for _, check := range []struct{ flag, want string }{
				{"from", from},
				{"target", target},
				{"expect-build", build},
				{"expect-sha256", sum},
			} {
				got, err := fs.GetString(check.flag)
				if err != nil {
					t.Fatalf("read --%s: %v", check.flag, err)
				}
				if got != check.want {
					t.Errorf("--%s = %q, want %q", check.flag, got, check.want)
				}
			}
			if got, err := fs.GetInt("soak"); err != nil || got != tc.wantSoak {
				t.Errorf("--soak = %d (%v), want %d", got, err, tc.wantSoak)
			}
			if got, err := fs.GetBool("skip-snapshot"); err != nil || got != tc.wantSkipSnapshot {
				t.Errorf("--skip-snapshot = %v (%v), want %v", got, err, tc.wantSkipSnapshot)
			}
			if got, err := fs.GetBool("keep-cordon"); err != nil || got != tc.wantKeepCordon {
				t.Errorf("--keep-cordon = %v (%v), want %v", got, err, tc.wantKeepCordon)
			}
			if got, err := fs.GetBool("check"); err != nil || got != tc.wantCheck {
				t.Errorf("--check = %v (%v), want %v", got, err, tc.wantCheck)
			}
			if got, err := fs.GetBool("import-images"); err != nil || got != tc.wantImportImages {
				t.Errorf("--import-images = %v (%v), want %v", got, err, tc.wantImportImages)
			}
		})
	}
}

// TestUpgradeImportImagesRefusesTheModesItCannotCombineWith: --import-images
// is one node's step of a cluster upgrade, so it is refused beside --cluster,
// --check and --dry-run before the command does anything else.
func TestUpgradeImportImagesRefusesTheModesItCannotCombineWith(t *testing.T) {
	for _, mode := range []string{"--cluster", "--check", "--dry-run"} {
		t.Run(mode, func(t *testing.T) {
			root := NewRootCommand()
			root.SetArgs([]string{"upgrade", "--import-images", mode, "--yes", "--from", filepath.Join(t.TempDir(), "stratum-next")})
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "cannot be combined with --cluster, --check or --dry-run") {
				t.Errorf("upgrade --import-images %s = %v, want it refused", mode, err)
			}
		})
	}
}

func TestUpgradeImportImagesIsHidden(t *testing.T) {
	f := newUpgradeCommand().Flags().Lookup("import-images")
	if f == nil || !f.Hidden {
		t.Errorf("--import-images = %+v, want a hidden flag", f)
	}
}

func TestUpgradeKeepCordonReachesTheNodeUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"with --keep-cordon", []string{"upgrade", "--soak", "5", "--keep-cordon"}, true},
		{"without it", []string{"upgrade", "--soak", "5"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *upgrade.NodeOptions
			old := upgradeNode
			upgradeNode = func(_ io.Writer, o upgrade.NodeOptions) error { got = &o; return nil }
			t.Cleanup(func() { upgradeNode = old })

			root := NewRootCommand()
			root.SetArgs(tc.args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			if err := root.Execute(); err != nil {
				t.Fatalf("%q: %v", tc.args, err)
			}
			if got == nil {
				t.Fatalf("%q never reached the node upgrade", tc.args)
			}
			if got.KeepCordon != tc.want || got.SoakSec != 5 {
				t.Errorf("NodeOptions = %+v, want KeepCordon=%v SoakSec=5", *got, tc.want)
			}
		})
	}
}

func TestUpgradeNodeChecksReachTheClusterUpgrade(t *testing.T) {
	oldVersion := version.K8sVersion
	version.K8sVersion = "v1.37.1"
	t.Cleanup(func() { version.K8sVersion = oldVersion })
	var got *upgrade.ClusterOptions
	old := upgradeCluster
	upgradeCluster = func(_ io.Writer, o upgrade.ClusterOptions) error { got = &o; return nil }
	t.Cleanup(func() { upgradeCluster = old })

	root := NewRootCommand()
	root.SetArgs([]string{"upgrade", "--cluster", "--dry-run", "--from", "/var/lib/stratum/upgrade/stratum-next",
		"--node-checks", "accel-diag,fw-match", "--node-checks", "nccl"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got == nil || !slices.Equal(got.NodeChecks, []string{"accel-diag", "fw-match", "nccl"}) {
		t.Fatalf("ClusterOptions = %+v, want NodeChecks accel-diag, fw-match, nccl", got)
	}

	root = NewRootCommand()
	root.SetArgs([]string{"upgrade", "--node-checks", "accel-diag"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--node-checks names the post-upgrade checks a cluster upgrade runs; it needs --cluster") {
		t.Errorf("--node-checks without --cluster = %v, want it refused", err)
	}
}

// TestUpgradeWindowsFlagsReachTheClusterUpgrade: --windows-from and
// --windows-sha256 name the binary a cluster upgrade runs on Windows nodes.
// The path defaults to the Windows node's staging path, and neither flag
// means anything to one node's upgrade.
func TestUpgradeWindowsFlagsReachTheClusterUpgrade(t *testing.T) {
	oldVersion := version.K8sVersion
	version.K8sVersion = "v1.37.1"
	t.Cleanup(func() { version.K8sVersion = oldVersion })
	var got *upgrade.ClusterOptions
	old := upgradeCluster
	upgradeCluster = func(_ io.Writer, o upgrade.ClusterOptions) error { got = &o; return nil }
	t.Cleanup(func() { upgradeCluster = old })
	const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	run := func(args ...string) error {
		got = nil
		root := NewRootCommand()
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		return root.Execute()
	}
	cluster := []string{"upgrade", "--cluster", "--dry-run", "--from", "/var/lib/stratum/upgrade/stratum-next"}

	if err := run(cluster...); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.WindowsFrom != `C:\ProgramData\stratum\data\upgrade\stratum.exe` || got.WindowsSHA256 != "" {
		t.Fatalf("ClusterOptions = %+v, want the default Windows path and no pin", got)
	}

	if err := run(append(cluster, "--windows-from", `D:\stage\stratum.exe`, "--windows-sha256", sum)...); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.WindowsFrom != `D:\stage\stratum.exe` || got.WindowsSHA256 != sum {
		t.Fatalf("ClusterOptions = %+v, want the given Windows path and pin", got)
	}

	for _, args := range [][]string{
		{"upgrade", "--windows-sha256", sum},
		{"upgrade", "--windows-from", `D:\stage\stratum.exe`},
	} {
		if err := run(args...); err == nil || !strings.Contains(err.Error(), "they need --cluster") {
			t.Errorf("%q = %v, want it refused without --cluster", args, err)
		}
	}
}
