package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/upgrade"
	"github.com/ctrliq/stratum/internal/version"
)

// stageDir points version.UpgradeStageDir at a fresh directory owned by the
// test's user, which stands in for root.
func stageDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "upgrade")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir, oldOwner := version.UpgradeStageDir, upgradeStageOwner
	t.Cleanup(func() { version.UpgradeStageDir, upgradeStageOwner = oldDir, oldOwner })
	version.UpgradeStageDir, upgradeStageOwner = dir, uint32(os.Getuid())
	return dir
}

func stage(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/true\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// A binary staged in the stage directory is accepted by name or by its path.
func TestStagedUpgradeBinaryAcceptsAStagedBinary(t *testing.T) {
	dir := stageDir(t)
	want := stage(t, dir, "stratum-v1.37.2", 0o755)
	for _, from := range []string{"stratum-v1.37.2", want, dir + "//stratum-v1.37.2"} {
		got, err := stagedUpgradeBinary(from)
		if err != nil || got != want {
			t.Errorf("stagedUpgradeBinary(%q) = %q, %v; want %q", from, got, err, want)
		}
	}
}

// Anything the operator did not stage in the directory, or could have been
// changed by someone other than root, is refused.
func TestStagedUpgradeBinaryRefusesWhatWasNotStaged(t *testing.T) {
	dir := stageDir(t)
	stage(t, dir, "stratum", 0o755)
	outside := stage(t, filepath.Dir(dir), "stratum-outside", 0o755)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage(t, filepath.Join(dir, "sub"), "stratum", 0o755)
	stage(t, dir, "group-writable", 0o775)
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{
		outside,
		"/usr/bin/stratum",
		dir + "/../stratum-outside",
		dir + "/sub/stratum",
		"sub/stratum",
		"..",
		dir,
		"link",
		"group-writable",
		"missing",
	} {
		if got, err := stagedUpgradeBinary(from); err == nil {
			t.Errorf("stagedUpgradeBinary(%q) = %q, want a refusal", from, got)
		}
	}

	upgradeStageOwner = uint32(os.Getuid()) + 1
	if _, err := stagedUpgradeBinary("stratum"); err == nil || !strings.Contains(err.Error(), "not owned by root") {
		t.Errorf("a binary owned by another user: %v, want a refusal naming the owner", err)
	}
	upgradeStageOwner = uint32(os.Getuid())

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := stagedUpgradeBinary("stratum"); err == nil {
		t.Error("a binary in a world-writable stage directory was accepted")
	}
}

// upgrade_apply refuses a cluster upgrade from an unstaged binary before it
// runs anything.
func TestUpgradeApplyClusterRefusesAnUnstagedBinary(t *testing.T) {
	stageDir(t)
	_, _, err := UpgradeApplyHandler(nil)(context.Background(), nil, UpgradeApplyIn{Scope: "cluster", From: "/tmp/anything"})
	if err == nil || !strings.Contains(err.Error(), "is not a binary in") {
		t.Fatalf("upgrade_apply scope=cluster from=/tmp/anything: %v, want a refusal naming the stage directory", err)
	}
}

// TestWindowsUpgradeHintNamesTheToolInput: a cluster upgrade refused for its
// Windows options names the CLI's flags, so the tool adds its own input's name
// to that refusal, and to no other error.
func TestWindowsUpgradeHintNamesTheToolInput(t *testing.T) {
	refused := fmt.Errorf("%w: --windows-sha256 is not set", upgrade.ErrWindowsOptions)
	got := windowsUpgradeHint(refused)
	if !errors.Is(got, upgrade.ErrWindowsOptions) {
		t.Fatalf("the hint dropped the refusal: %v", got)
	}
	for _, want := range []string{"--windows-sha256 is not set", "windows_sha256", version.WindowsUpgradeStagePath} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("the hinted refusal is missing %q: %v", want, got)
		}
	}
	other := errors.New("drain: timed out")
	if got := windowsUpgradeHint(other); got != other {
		t.Errorf("an unrelated error was rewritten: %v", got)
	}
	if got := windowsUpgradeHint(nil); got != nil {
		t.Errorf("no error became %v", got)
	}
}

// TestWindowsPlanNote: the plan says nothing more for a Linux cluster, and
// for one with Windows nodes names them and the input upgrade_apply needs.
func TestWindowsPlanNote(t *testing.T) {
	if got := windowsPlanNote([]upgrade.Node{{Name: "cp1", IsCP: true}, {Name: "w1", OS: "linux"}}); got != "" {
		t.Errorf("a Linux cluster's plan adds %q", got)
	}
	got := windowsPlanNote([]upgrade.Node{{Name: "cp1", IsCP: true}, {Name: "win1", OS: "windows"}, {Name: "win2", OS: "windows"}})
	for _, want := range []string{"win1, win2", "windows_sha256", version.WindowsUpgradeStagePath, "not run on them"} {
		if !strings.Contains(got, want) {
			t.Errorf("the note is missing %q: %s", want, got)
		}
	}
}
