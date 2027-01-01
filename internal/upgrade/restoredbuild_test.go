package upgrade

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/supervisor"
	"github.com/ctrliq/stratum/internal/version"
)

const bgpBlockConfig = "spec:\n  vip:\n    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n" +
	"      peers: [{address: 10.0.0.1, asn: 64500}]\n"

// rollbackWithConfig stages a control plane with an interrupted upgrade whose
// set backs up the stratum binary, restarting on a config holding doc, and
// returns the config's path.
func rollbackWithConfig(t *testing.T, doc string) string {
	t.Helper()
	resumeFixture(t)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, cfg, doc, 0o600)
	writeFile(t, filepath.Join(version.K8sConfDir, "node.yaml"), "role: controller\n", 0o600)
	writeFile(t, stratumInstallPath, "installed", 0o755)
	swap(t, &unitArgv, func() ([]string, error) {
		return []string{stratumInstallPath, "up", "--config", cfg}, nil
	})
	swap(t, &supervisorArgv, func() ([]string, string, error) {
		return []string{stratumInstallPath, "up", "--config", cfg}, "/", nil
	})
	interruptedAt(t, "v1.37.8")
	return cfg
}

// Which config the restored build will be started on, and whether it loads it,
// decides whether the node comes back: not knowing is a refusal.
func TestRollbackRefusesAConfigItCannotCheck(t *testing.T) {
	lookup := errors.New("lookup failed")
	for name, breakIt := range map[string]func(t *testing.T, cfg string){
		"the unit cannot be read": func(t *testing.T, _ string) {
			swap(t, &unitArgv, func() ([]string, error) { return nil, lookup })
		},
		"the running supervisor cannot be read": func(t *testing.T, _ string) {
			swap(t, &supervisorArgv, func() ([]string, string, error) { return nil, "", lookup })
		},
		"the config does not load": func(t *testing.T, cfg string) {
			writeFile(t, cfg, "spec: [", 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := rollbackWithConfig(t, "spec: {}\n")
			breakIt(t, cfg)
			refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{SoakSec: 1}), "cannot tell", "nothing was changed")
		})
	}
}

// tabled swaps in a table whose one key is the spec.vip.bgp block, first read
// by the releases in since.
func tabled(t *testing.T, since ...string) {
	t.Helper()
	swap(t, &restartConfigKeys, func(path string) ([]cluster.ConfigKey, error) {
		cfg, err := cluster.LoadConfig(path)
		if err != nil {
			return nil, err
		}
		if !cfg.Spec.VIP.HasBGPBlock() {
			return nil, nil
		}
		return []cluster.ConfigKey{{Key: "spec.vip.bgp", Since: since, Without: "the VIP is announced over ARP"}}, nil
	})
}

// recorded writes resumeTS's record of the build it restores.
func recorded(t *testing.T, engineVersion string) {
	t.Helper()
	writeFile(t, restoredBuildPath(resumeTS), `{"engineVersion":"`+engineVersion+`"}`, 0o600)
}

func refusedUntouched(t *testing.T, err error, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if got, err := os.ReadFile(stratumInstallPath); err != nil || string(got) != "installed" {
		t.Errorf("installed stratum after the refusal = %q, %v; want it untouched", got, err)
	}
}

// With the table as it ships, a control plane whose config has a spec.vip.bgp
// block is not rolled back onto a stratum that refuses the block: it would
// never start again. The refusal comes before anything is restored, and names
// the key, what reads it and the fix; without the block the rollback goes
// ahead.
func TestRollbackRefusesAControlPlaneWithABGPBlock(t *testing.T) {
	cfg := rollbackWithConfig(t, bgpBlockConfig)

	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		"--config "+cfg, "sets spec.vip.bgp (", "Remove spec.vip.bgp from the file",
		"until spec.vip.bgp is added back, the VIP is announced over ARP", "nothing was changed")

	writeFile(t, cfg, "spec:\n  vip:\n    address: 10.0.0.20\n", 0o600)
	if err := RollbackNode(io.Discard, RollbackOptions{DryRun: true}); err != nil && strings.Contains(err.Error(), "spec.vip.bgp") {
		t.Errorf("without the block the rollback is not refused for it: %v", err)
	}
}

// spec.networkPolicy is in the table too: with no record of the build the
// set restores, a config that sets it in any form is refused, a null or bare key included,
// which this build loads as no block and an earlier one refuses all the same,
// and a config with both keys names both, with what removing each does.
// firstRead is the real table's wording of which releases first read key.
func firstRead(key string) string {
	for _, k := range cluster.ConfigKeys() {
		if k.Key == key {
			return k.FirstRead()
		}
	}
	panic("no config key " + key)
}

func TestRollbackRefusesAControlPlaneWithANetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want         []string
	}{
		{"network policy", "spec:\n  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n",
			[]string{"sets spec.networkPolicy (" + firstRead("spec.networkPolicy") + ")", "Remove spec.networkPolicy from the file",
				"until spec.networkPolicy is added back, nothing is denied between the namespaces"}},
		{"an empty network policy block", "spec:\n  networkPolicy: {}\n",
			[]string{"sets spec.networkPolicy (", "Remove spec.networkPolicy from the file"}},
		{"a null network policy", "spec:\n  networkPolicy: null\n",
			[]string{"sets spec.networkPolicy (", "Remove spec.networkPolicy from the file"}},
		{"a bare network policy key", "spec:\n  networkPolicy:\n",
			[]string{"sets spec.networkPolicy (", "Remove spec.networkPolicy from the file"}},
		{"both keys", bgpBlockConfig + "  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n",
			[]string{"sets spec.vip.bgp (" + firstRead("spec.vip.bgp") + "), spec.networkPolicy (" + firstRead("spec.networkPolicy") + "),",
				"Remove spec.vip.bgp, spec.networkPolicy from the file", "announced over ARP",
				"nothing is denied between the namespaces"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := rollbackWithConfig(t, tc.config)
			refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
				append(tc.want, "--config "+cfg, "nothing was changed")...)
		})
	}
}

// A set that records a build older than the key's first release is refused,
// and the refusal names the key, its first release and the restored build.
func TestRollbackRefusesABuildOlderThanAConfigKey(t *testing.T) {
	cfg := rollbackWithConfig(t, bgpBlockConfig)
	tabled(t, "v1.37.3-stratum.0-rc.2")
	recorded(t, "v1.37.3-stratum.0-rc.1")

	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		"--config "+cfg, "sets spec.vip.bgp (first read by v1.37.3-stratum.0-rc.2)",
		"the build this rollback restores, v1.37.3-stratum.0-rc.1, does not read that",
		"Remove spec.vip.bgp from the file", "nothing was changed")
}

// A set that records a build new enough to read the key is rolled back: a
// candidate of the first release's own number, a later candidate that sorts
// before it as text, the release, and a later release line.
func TestRollbackAllowsABuildThatReadsTheConfigKey(t *testing.T) {
	for _, restored := range []string{
		"v1.37.3-stratum.0-rc.2", "v1.37.3-stratum.0-rc.10", "v1.37.3-stratum.0", "v1.37.4-stratum.0-rc.1", "v1.38.0-stratum.0-rc.1",
	} {
		t.Run(restored, func(t *testing.T) {
			rollbackWithConfig(t, bgpBlockConfig)
			tabled(t, "v1.37.3-stratum.0-rc.2")
			recorded(t, restored)
			if err := RollbackNode(io.Discard, RollbackOptions{DryRun: true}); err != nil {
				t.Errorf("rollback onto %s, which reads the key: %v", restored, err)
			}
		})
	}
}

// A key no release reads yet is refused whatever build the set records.
func TestRollbackRefusesAKeyNoReleaseReads(t *testing.T) {
	rollbackWithConfig(t, bgpBlockConfig)
	tabled(t)
	recorded(t, "v1.99.0-stratum.0")

	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		"sets spec.vip.bgp (read by no release yet)", "v1.99.0-stratum.0, does not read that", "nothing was changed")
}

// A set with no record was made by a build that predates the record, or backs
// up one that cannot say what it is. It is taken to restore a build that reads
// no key in the table, and the refusal says the version is not recorded rather
// than naming one.
func TestRollbackRefusesAKeyWhenTheSetRecordsNoBuild(t *testing.T) {
	rollbackWithConfig(t, bgpBlockConfig)
	tabled(t, "v1.37.3-stratum.0-rc.2")

	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		"sets spec.vip.bgp (first read by v1.37.3-stratum.0-rc.2)",
		"backup set "+resumeTS+" does not record which build this rollback restores",
		"Remove spec.vip.bgp from the file", "nothing was changed")
}

// A record that is not a release version (an unstamped build's, a torn file)
// is no better than none.
func TestRollbackRefusesAKeyWhenTheRecordIsNotARelease(t *testing.T) {
	rollbackWithConfig(t, bgpBlockConfig)
	tabled(t, "v1.37.3-stratum.0-rc.2")
	recorded(t, "v0.0.0-dev")
	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		`records the build this rollback restores as "v0.0.0-dev", which is not a release version`, "nothing was changed")

	writeFile(t, restoredBuildPath(resumeTS), `{"engineVersion":`, 0o600)
	refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
		"does not record which build this rollback restores", "nothing was changed")
}

// A config without the key is rolled back whatever the set records, and so is
// a worker, which loads no cluster config.
func TestRollbackIgnoresTheRecordWithoutAConfigKey(t *testing.T) {
	rollbackWithConfig(t, "spec:\n  vip:\n    address: 10.0.0.20\n    bgp: false\n")
	tabled(t, "v1.37.3-stratum.0-rc.2")
	if err := RollbackNode(io.Discard, RollbackOptions{DryRun: true}); err != nil {
		t.Errorf("rollback of a config without the key, with no record: %v", err)
	}
	recorded(t, "v1.36.6-stratum.0")
	if err := RollbackNode(io.Discard, RollbackOptions{DryRun: true}); err != nil {
		t.Errorf("rollback of a config without the key, onto an older build: %v", err)
	}
	if err := rollbackConfigKeys(&nodestate.NodeState{Role: "worker"}, resumeTS, false); err != nil {
		t.Errorf("a worker is refused: %v", err)
	}
}

// Every key the restored build does not read is named, with its own first
// release and what removing it costs; one it does read is left out.
func TestRollbackNamesEveryUnreadKey(t *testing.T) {
	rollbackWithConfig(t, "")
	swap(t, &restartConfigKeys, func(string) ([]cluster.ConfigKey, error) {
		return []cluster.ConfigKey{
			{Key: "spec.a", Since: []string{"v1.37.3-stratum.0"}, Without: "a is off"},
			{Key: "spec.b", Since: []string{"v1.37.1-stratum.0"}, Without: "b is off"},
			{Key: "spec.c", Since: []string{"v1.38.0-stratum.0", "v1.37.4-stratum.0"}, Without: "c is off"},
		}, nil
	})
	recorded(t, "v1.37.2-stratum.0")

	err := RollbackNode(io.Discard, RollbackOptions{})
	refusedUntouched(t, err,
		"sets spec.a (first read by v1.37.3-stratum.0), spec.c (first read by v1.38.0-stratum.0, v1.37.4-stratum.0), and the build",
		"Remove spec.a, spec.c from the file", "until spec.a is added back, a is off; until spec.c is added back, c is off")
	if err != nil && strings.Contains(err.Error(), "spec.b") {
		t.Errorf("the refusal names spec.b, which the restored build reads: %v", err)
	}
}

// An upgrade records the engine release of the stratum it is about to back
// up, asking the installed binary, and a rollback reads it back.
func TestRecordRestoredBuild(t *testing.T) {
	backupFixture(t)
	var asked string
	swap(t, &engineVersionOf, func(path string) string {
		asked = path
		return "v1.37.2-stratum.0"
	})
	recordRestoredBuild(io.Discard, resumeTS)
	if asked != stratumInstallPath {
		t.Errorf("asked %q for its version, want the installed %q", asked, stratumInstallPath)
	}
	if got := readRestoredBuild(resumeTS); got != "v1.37.2-stratum.0" {
		t.Errorf("recorded build = %q, want v1.37.2-stratum.0", got)
	}
	if fi, err := os.Stat(restoredBuildPath(resumeTS)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("record = %v, %v; want a 0600 file", fi, err)
	}
	// The record is not a restorable item: the set is still empty.
	if sets, err := scanBackupSets(); err != nil || len(sets) != 0 {
		t.Errorf("backup sets with only a record = %v, %v; want none", sets, err)
	}
}

// Once the set holds a stratum backup the installed binary may be the new
// build, so a resume asks nothing and keeps what the first run recorded. A
// stamp that is not a backup stamp names no set, and is not recorded either.
func TestRecordRestoredBuildAsksOnlyBeforeTheBackupIsTaken(t *testing.T) {
	backupFixture(t)
	asked := false
	swap(t, &engineVersionOf, func(string) string {
		asked = true
		return "v1.37.9-stratum.0"
	})
	recordRestoredBuild(io.Discard, "../x")
	recordRestoredBuild(io.Discard, resumeTS+"; true")
	writeFile(t, stratumInstallPath+".bak-"+resumeTS, "original", 0o755)
	writeFile(t, restoredBuildPath(resumeTS), `{"engineVersion":"v1.37.2-stratum.0"}`, 0o600)
	recordRestoredBuild(io.Discard, resumeTS)
	if asked {
		t.Error("a stratum was asked for its version for a bad stamp, or after the set's backup was taken")
	}
	if got := readRestoredBuild(resumeTS); got != "v1.37.2-stratum.0" {
		t.Errorf("recorded build = %q, want the first run's v1.37.2-stratum.0", got)
	}
}

// A build that does not report an engine release, as one from before
// `version --engine` does not, leaves no record: the set then reads as one
// that restores a build predating every key.
func TestRecordRestoredBuildLeavesNoRecordForABuildThatDoesNotSay(t *testing.T) {
	backupFixture(t)
	swap(t, &engineVersionOf, func(string) string { return "" })
	recordRestoredBuild(io.Discard, resumeTS)
	if _, err := os.Lstat(restoredBuildPath(resumeTS)); !os.IsNotExist(err) {
		t.Errorf("record after a build that does not say = %v, want none", err)
	}
	if got := readRestoredBuild(resumeTS); got != "" {
		t.Errorf("recorded build = %q, want none", got)
	}
}

// The record is pruned with its set, and the newest sets keep theirs.
func TestPruneRemovesAnOldSetsBuildRecord(t *testing.T) {
	_, _, dataDir := backupFixture(t)
	stamps := []string{"20260101-000000", "20260201-000000", "20260301-000000"}
	for _, ts := range stamps {
		writeFile(t, restoredBuildPath(ts), `{"engineVersion":"v1.37.2-stratum.0"}`, 0o600)
	}
	if err := pruneOldBackups(filepath.Join(dataDir, "upgrade"), keepBackupSets, upgradeDirBackups...); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(restoredBuildPath(stamps[0])); !os.IsNotExist(err) {
		t.Errorf("the oldest set's record survived the prune: %v", err)
	}
	for _, ts := range stamps[1:] {
		if _, err := os.Lstat(restoredBuildPath(ts)); err != nil {
			t.Errorf("the record of kept set %s: %v", ts, err)
		}
	}
}

// An upgrade that backs up the installed stratum records, under the same
// stamp, the engine release that binary reported while it was still installed:
// once the upgrade replaces it, the installed binary is this build, and is
// not the one a rollback restores.
func TestUpgradeNodeRecordsTheBuildItBacksUp(t *testing.T) {
	controllerUpgradeFixture(t, "v1.37.9", 0)
	writeFile(t, stratumInstallPath, "installed", 0o755)
	swap(t, &restartUnit, func(string) error { return nil })
	swap(t, &reloadUnit, func(string, supervisor.ProcSpec) error { return nil })
	var asked []string
	swap(t, &engineVersionOf, func(path string) string {
		asked = append(asked, path)
		return "v1.37.2-stratum.0"
	})
	if _, err := runWriter(t, func(w io.Writer) error { return UpgradeNode(w, NodeOptions{SkipSnapshot: true}) }); err != nil {
		t.Fatalf("UpgradeNode: %v", err)
	}
	baks, err := filepath.Glob(stratumInstallPath + ".bak-*")
	if err != nil || len(baks) != 1 {
		t.Fatalf("stratum backups = %v, %v; want one", baks, err)
	}
	if len(asked) != 1 || asked[0] != stratumInstallPath {
		t.Errorf("asked %v for a version, want the installed %s alone, once", asked, stratumInstallPath)
	}
	if got, err := os.ReadFile(baks[0]); err != nil || string(got) != "installed" {
		t.Errorf("backup = %q, %v; want the binary that was asked", got, err)
	}
	ts := strings.TrimPrefix(baks[0], stratumInstallPath+".bak-")
	if got := readRestoredBuild(ts); got != "v1.37.2-stratum.0" {
		t.Errorf("set %s records %q, want v1.37.2-stratum.0", ts, got)
	}
}

// A stratum is asked with `version --engine`, and only one word on a clean
// exit is an answer: a build from before the flag refuses it, and nothing it
// prints on the way out is a version.
func TestAskEngineVersion(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) string {
		path := filepath.Join(dir, name)
		writeFile(t, path, "#!/bin/sh\n"+body, 0o755)
		return path
	}
	answers := script("answers", `[ "$1 $2" = "version --engine" ] && echo v1.37.2-stratum.0`+"\n")
	if got := askEngineVersion(answers); got != "v1.37.2-stratum.0" {
		t.Errorf("a build that answers = %q, want its release", got)
	}
	for name, body := range map[string]string{
		"refuses":   "echo v1.37.2-stratum.0\nexit 2\n",
		"two-words": "echo v1.37.2-stratum.0 linux/amd64\n",
		"silent":    "exit 0\n",
	} {
		if got := askEngineVersion(script(name, body)); got != "" {
			t.Errorf("a build that %s = %q, want no answer", name, got)
		}
	}
	if got := askEngineVersion(filepath.Join(dir, "absent")); got != "" {
		t.Errorf("a missing binary = %q, want no answer", got)
	}
}

// Every build starts on a --config that is not there, so it is no reason to
// refuse.
func TestRollbackAllowsAMissingConfig(t *testing.T) {
	cfg := rollbackWithConfig(t, bgpBlockConfig)
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := rollbackConfigKeys(&nodestate.NodeState{Role: "controller"}, resumeTS, false); err != nil {
		t.Errorf("err = %v, want a missing --config let through", err)
	}
}

// A supervisor that cannot be read is not one that is not there, and only a
// dry run may go on without one.
func TestRollbackConfigKeysWithoutTheSupervisor(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		dryRun  bool
		refused bool
	}{
		"rollback, no socket":          {err: syscall.ENOENT, refused: true},
		"rollback, connection refused": {err: syscall.ECONNREFUSED, refused: true},
		"rollback, lookup failed":      {err: errors.New("lookup failed"), refused: true},
		"dry run, no socket":           {err: syscall.ENOENT, dryRun: true},
		"dry run, connection refused":  {err: syscall.ECONNREFUSED, dryRun: true},
		"dry run, lookup failed":       {err: errors.New("lookup failed"), dryRun: true, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			rollbackWithConfig(t, "spec: {}\n")
			swap(t, &supervisorArgv, func() ([]string, string, error) {
				return nil, "", &net.OpError{Op: "dial", Err: tc.err}
			})
			// A second probe that fails too must not read as "no supervisor".
			swap(t, &supervisorRunning, func() bool { return false })
			err := rollbackConfigKeys(&nodestate.NodeState{Role: "controller"}, resumeTS, tc.dryRun)
			if tc.refused != (err != nil) {
				t.Fatalf("err = %v, want refused = %v", err, tc.refused)
			}
			if err != nil && !strings.Contains(err.Error(), "run `stratum rollback` again") {
				t.Errorf("err = %v, want it to say what to do next", err)
			}
		})
	}
}

// With the table as it ships, a config with spec.snapshots.nodeState is rolled
// back onto a release that reads the key, and onto no earlier one.
func TestRollbackChecksTheNodeStateKey(t *testing.T) {
	for build, refused := range map[string]bool{
		"v1.35.10-stratum.0":      true,
		"v1.35.11-stratum.0-rc.1": false,
		"v1.36.6-stratum.0":       true,
		"v1.36.7-stratum.0-rc.1":  false,
		"v1.37.2-stratum.0":       true,
		"v1.37.3-stratum.0-rc.1":  false,
	} {
		t.Run(build, func(t *testing.T) {
			rollbackWithConfig(t, "spec:\n  snapshots:\n    nodeState: {}\n")
			recorded(t, build)
			if refused {
				refusedUntouched(t, RollbackNode(io.Discard, RollbackOptions{}),
					"sets spec.snapshots.nodeState (first read by ", "Remove spec.snapshots.nodeState from the file",
					"snapshots are taken without a node-state bundle", "nothing was changed")
				return
			}
			if err := RollbackNode(io.Discard, RollbackOptions{DryRun: true}); err != nil {
				t.Errorf("rollback onto a release that reads the key: %v", err)
			}
		})
	}
}
