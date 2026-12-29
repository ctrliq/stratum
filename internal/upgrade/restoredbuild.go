package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/version"
)

// restoredBuildPrefix names a backup set's record of the build it restores,
// DataDir/upgrade/build-bak-<ts>. It is part of the set and pruned with it,
// but is not a backupItem: a rollback reads it and restores nothing from it.
const restoredBuildPrefix = "build-bak-"

// restoredBuild is the record: the engine release of the stratum binary the
// set backs up, which is the build a rollback of the set puts back.
type restoredBuild struct {
	EngineVersion string `json:"engineVersion"`
}

func restoredBuildPath(ts string) string {
	return filepath.Join(version.DataDir, "upgrade", restoredBuildPrefix+ts)
}

// engineVersionWindow bounds asking a stratum binary for its version.
const engineVersionWindow = 30 * time.Second

// engineVersionOf is askEngineVersion; a var for tests.
var engineVersionOf = askEngineVersion

// askEngineVersion is the engine release the stratum binary at path reports
// with `version --engine`; "" when it does not answer with one word, as a
// build from before the flag does not. The engine release, not the `version`
// top line: an importer's build reports its own product version there.
func askEngineVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), engineVersionWindow)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version", "--engine").Output()
	if err != nil {
		return ""
	}
	if f := strings.Fields(string(out)); len(f) == 1 {
		return f[0]
	}
	return ""
}

// recordRestoredBuild records, in backup set ts, the engine release of the
// installed stratum, which the upgrade is about to back up and replace. It
// asks the installed binary, at its fixed path, before that happens. When the
// set already holds a stratum backup, a resume, the installed binary may be
// this build already, and the run that took the backup left the record or
// found a build that does not say: nothing is asked. Best-effort, and silent
// for a build that does not say: a set without the record is one a rollback
// treats as restoring a build that predates every key in cluster.ConfigKeys,
// so nothing is lost but precision.
func recordRestoredBuild(w io.Writer, ts string) {
	if !validStamp(ts) {
		return
	}
	if _, err := os.Lstat(stratumInstallPath + ".bak-" + ts); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	v := engineVersionOf(stratumInstallPath)
	if v == "" {
		return
	}
	err := func() error {
		data, err := json.Marshal(restoredBuild{EngineVersion: v})
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(restoredBuildPath(ts)), 0o700); err != nil {
			return err
		}
		return copyBytes(w, data, restoredBuildPath(ts), 0o600)
	}()
	if err != nil {
		fmt.Fprintf(w, "  WARN: record the stratum build backup set %s restores (%s): %v\n"+
			"         `stratum rollback` will refuse this set while the config has a key older builds do not read\n", ts, v, err)
	}
}

// readRestoredBuild is the engine release backup set ts records for the build
// it restores; "" when it records none, or the record cannot be read.
func readRestoredBuild(ts string) string {
	data, err := os.ReadFile(restoredBuildPath(ts))
	if err != nil {
		return ""
	}
	var b restoredBuild
	if err := json.Unmarshal(data, &b); err != nil {
		return ""
	}
	return b.EngineVersion
}

// rollbackConfigKeys refuses to roll a control plane back, with backup set ts,
// while a config it restarts with sets a key the restored build does not read.
// The config is strict, so that build refuses it at load: the node would come
// back on a unit that fails on every restart, with no supervisor left to run
// `stratum rollback` again. Without the key both builds load the config, so
// removing it is the fix. The config is read with this build's load, and a
// config that cannot be found out or does not load is refused, not guessed at.
//
// The restored build is the one the set records (recordRestoredBuild), and
// cluster.ConfigKeys says which releases read which key. A set with no record,
// or one that is not a release version (a build of no release tag's), is taken to
// restore a build that reads none of those keys. A stratum that cannot report
// its engine release predates every key added after it could; for a key added
// before, the refusal is wrong for the builds between the two, and removing
// the key is still a safe way through.
func rollbackConfigKeys(st *nodestate.NodeState, ts string, dryRun bool) error {
	if st == nil || st.Role != "controller" {
		return nil
	}
	type source struct{ path, dir, what string }
	var sources []source
	switch argv, err := unitArgv(); {
	case err == nil:
		path, _ := configFlag(argv)
		sources = append(sources, source{path, "/", "the unit's ExecStart"})
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("cannot tell which --config this control plane's unit restarts it with: %w. "+
			"`systemctl cat stratum` shows the unit and its drop-ins: remove a drop-in's ExecStart= override, or "+
			"correct a hand-edited or malformed ExecStart= in the unit itself, run `sudo systemctl daemon-reload`, "+
			"then run `stratum rollback` again", err)
	}
	switch argv, cwd, err := supervisorArgv(); {
	case err == nil:
		path, _ := configFlag(argv)
		sources = append(sources, source{path, cwd, "the running supervisor"})
	case dryRun && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)):
		// A dry run also works without a supervisor; a real run has one.
	default:
		return fmt.Errorf("cannot tell which --config the running supervisor was started with: %w. Check that "+
			"`stratum up` is still running on this node, then run `stratum rollback` again", err)
	}
	if len(sources) == 0 {
		sources = append(sources, source{st.ConfigPath, "/", "the node state"})
	}
	recorded := readRestoredBuild(ts)
	restored, known := version.ParseRelease(recorded)
	for _, s := range sources {
		path := resolveRestartConfig(s.path, s.dir)
		keys, err := restartConfigKeys(path)
		if err != nil {
			return fmt.Errorf("cannot tell whether the restored build loads --config %s (from %s): %w. Correct the "+
				"file, then run `stratum rollback` again", path, s.what, err)
		}
		var unread, names, costs []string
		for _, k := range keys {
			if known && k.ReadBy(restored) {
				continue
			}
			unread = append(unread, fmt.Sprintf("%s (%s)", k.Key, k.FirstRead()))
			names = append(names, k.Key)
			costs = append(costs, fmt.Sprintf("until %s is added back, %s", k.Key, k.Without))
		}
		if len(unread) == 0 {
			continue
		}
		var build string
		switch {
		case known:
			build = fmt.Sprintf("the build this rollback restores, %s, does not read that", recorded)
		case recorded != "":
			build = fmt.Sprintf("backup set %s records the build this rollback restores as %q, which is not a release "+
				"version, so it is taken to read no key a later release added", ts, recorded)
		default:
			build = fmt.Sprintf("backup set %s does not record which build this rollback restores (an upgrade records it "+
				"only when the stratum it replaces can report its engine release), so it is taken to read no key a later release added", ts)
		}
		return fmt.Errorf("this control plane restarts with --config %s (from %s), which sets %s, and %s: the restored "+
			"build would refuse the config at load, so the node would not start again. Remove %s from the file, which "+
			"both builds then load (%s), then run `stratum rollback` again",
			path, s.what, strings.Join(unread, ", "), build, strings.Join(names, ", "), strings.Join(costs, "; "))
	}
	return nil
}

// restartConfigKeys is the keys of cluster.ConfigKeys the config at path sets.
// A var so a test can keep it off the host's default config.
var restartConfigKeys = func(path string) ([]cluster.ConfigKey, error) {
	cfg, err := cluster.LoadConfig(path)
	if err != nil {
		return nil, err
	}
	return cluster.ConfigKeysIn(cfg), nil
}
