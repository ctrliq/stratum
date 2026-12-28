package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/objstore"
)

// saveJSONWire states the `snapshot save -o json` contract field by field, apart from the code.
type saveJSONWire struct {
	SchemaVersion int    `json:"schemaVersion"`
	Outcome       string `json:"outcome"`
	Dir           string `json:"dir"`
	Snapshot      *struct {
		Path   string `json:"path"`
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
	} `json:"snapshot"`
	Uploads []struct {
		Artifact  string `json:"artifact"`
		Bucket    string `json:"bucket"`
		Prefix    string `json:"prefix"`
		Key       string `json:"key"`
		Result    string `json:"result"`
		Condition string `json:"condition"`
		Reason    string `json:"reason"`
	} `json:"uploads"`
	NodeState struct {
		Result    string `json:"result"`
		Path      string `json:"path"`
		Condition string `json:"condition"`
		Reason    string `json:"reason"`
	} `json:"nodeState"`
	Failure *struct {
		Condition string `json:"condition"`
		Reason    string `json:"reason"`
	} `json:"failure"`
	PruneWarnings int `json:"pruneWarnings"`
}

func decodeSaveJSON(data []byte) (saveJSONWire, error) {
	var doc saveJSONWire
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	err := dec.Decode(&doc)
	return doc, err
}

const (
	saveDir       = "/var/backups/etcd"
	saveSnap      = saveDir + "/x.db"
	saveSHA256    = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	saveBundle    = saveDir + "/node-state/node-state-cp1--x.bundle"
	saveRaw       = "RAW-STORE-ERROR-TEXT"
	saveProgress  = "etcdctl: snapshot progress\n"
	saveStopLine  = "stratum: snapshot save stopped (signal received)\n"
	saveWarn      = "  WARN: S3 snapshot prune: denied\n"
	savedLine     = "snapshot saved: " + saveSnap + "\n"
	uploadedLines = "uploaded to s3 bucket \"b\" (prefix \"snaps\")\nnode state uploaded to s3 bucket \"b\" (prefix \"snaps/node-state\")\n"
)

func snapUpload(cond string) *etcdsnap.UploadResult {
	return &etcdsnap.UploadResult{Bucket: "b", Prefix: "snaps", Key: "snaps/x.db", Condition: cond}
}

func bundleUpload(cond string) *etcdsnap.UploadResult {
	return &etcdsnap.UploadResult{Bucket: "b", Prefix: "snaps/node-state",
		Key: "snaps/node-state/" + filepath.Base(saveBundle), Condition: cond}
}

func savedBundle(up *etcdsnap.UploadResult) *etcdsnap.NodeStateResult {
	return &etcdsnap.NodeStateResult{Path: saveBundle, Result: etcdsnap.NodeStateSaved, Upload: up}
}

func uploadFailed(ctxErr error) error {
	if ctxErr == nil {
		ctxErr = errors.New(saveRaw)
	}
	return fmt.Errorf("snapshot saved locally (%s) but S3 upload failed: %w", saveSnap, ctxErr)
}

type saveRow struct {
	name          string
	args          []string
	s3            bool
	cfgErr        bool
	recipientsErr bool
	noRecipients  bool
	signal        bool
	brokenStdout  bool
	closedPipe    bool
	// save fills the result as the engine does; stop is the save's own context error after a signal.
	save      func(r *etcdsnap.SaveResult, stop error) (string, error)
	text      string
	exit      int
	outcome   string
	nodeState string
}

var saveRows = []saveRow{
	{
		name: "saved-uploaded", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload, r.NodeState = saveSnap, snapUpload(""), savedBundle(bundleUpload(""))
			return saveSnap, nil
		},
		text: saveProgress + savedLine + uploadedLines, outcome: "saved", nodeState: "saved",
	},
	{
		name: "saved-prune-warnings", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload, r.NodeState = saveSnap, snapUpload(""), savedBundle(bundleUpload(""))
			r.PruneWarnings = 2
			return saveSnap, nil
		},
		text: saveProgress + saveWarn + saveWarn + savedLine + uploadedLines, outcome: "saved", nodeState: "saved",
	},
	{
		name: "saved-local-only",
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.NodeState = saveSnap, savedBundle(nil)
			return saveSnap, nil
		},
		text: saveProgress + savedLine, outcome: "saved", nodeState: "saved",
	},
	{
		name: "saved-without-bundle", args: []string{"--no-node-state"},
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path = saveSnap
			return saveSnap, nil
		},
		text: saveProgress + savedLine, outcome: "saved", nodeState: "skipped",
	},
	{
		name: "saved-no-recipients", noRecipients: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path = saveSnap
			return saveSnap, nil
		},
		text: saveProgress + savedLine, outcome: "saved", nodeState: "not-configured",
	},
	{
		name: "upload-denied", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload, r.NodeState = saveSnap, snapUpload("denied"), savedBundle(bundleUpload(""))
			return saveSnap, uploadFailed(nil)
		},
		text: saveProgress, exit: 1, outcome: "incomplete", nodeState: "saved",
	},
	{
		name: "upload-timeout", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload, r.NodeState = saveSnap, snapUpload("timeout"), savedBundle(bundleUpload(""))
			return saveSnap, uploadFailed(nil)
		},
		text: saveProgress, exit: 1, outcome: "incomplete", nodeState: "saved",
	},
	{
		name: "upload-failed", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload, r.NodeState = saveSnap, snapUpload("failed"), savedBundle(bundleUpload(""))
			return saveSnap, uploadFailed(nil)
		},
		text: saveProgress, exit: 1, outcome: "incomplete", nodeState: "saved",
	},
	{
		name: "node-state-incomplete", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("")
			r.NodeState = &etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateFailed, Condition: etcdsnap.NodeStateSaveFailed}
			return saveSnap, etcdsnap.NodeStateIncomplete(errors.New(saveRaw))
		},
		text: saveProgress + savedLine, exit: 1, outcome: "incomplete", nodeState: "failed",
	},
	{
		name: "node-state-upload-failed", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("")
			r.NodeState = &etcdsnap.NodeStateResult{Path: saveBundle, Result: etcdsnap.NodeStateFailed,
				Condition: etcdsnap.NodeStateUploadFailed, Upload: bundleUpload("denied")}
			return saveSnap, etcdsnap.NodeStateIncomplete(errors.New(saveRaw))
		},
		text: saveProgress + savedLine, exit: 1, outcome: "incomplete", nodeState: "failed",
	},
	{
		name: "recipients-unreadable", recipientsErr: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path = saveSnap
			return saveSnap, nil
		},
		text: saveProgress + savedLine, exit: 1, outcome: "incomplete", nodeState: "failed",
	},
	{
		name: "upload-and-node-state-failed", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("denied")
			r.NodeState = &etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateFailed, Condition: etcdsnap.NodeStateSaveFailed}
			return saveSnap, errors.Join(uploadFailed(nil), etcdsnap.NodeStateIncomplete(errors.New(saveRaw)))
		},
		text: saveProgress + savedLine, exit: 1, outcome: "incomplete", nodeState: "failed",
	},
	{
		name: "save-failed", s3: true,
		save: func(r *etcdsnap.SaveResult, _ error) (string, error) {
			return "", errors.New("etcd snapshot save: " + saveRaw)
		},
		text: saveProgress, exit: 1, outcome: "failed", nodeState: "not-attempted",
	},
	{
		name: "config-unreadable", cfgErr: true,
		exit: 1, outcome: "failed", nodeState: "not-attempted",
	},
	{
		name: "stopped-before-snapshot", s3: true, signal: true,
		save: func(r *etcdsnap.SaveResult, stop error) (string, error) {
			return "", fmt.Errorf("etcd snapshot save: %w", stop)
		},
		text: saveProgress + saveStopLine, outcome: "stopped", nodeState: "not-attempted",
	},
	{
		name: "upload-cancelled-by-stop", s3: true, signal: true,
		save: func(r *etcdsnap.SaveResult, stop error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("cancelled")
			r.NodeState = &etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateStopped}
			return saveSnap, errors.Join(uploadFailed(stop), etcdsnap.NodeStateIncomplete(stop))
		},
		text: saveProgress + saveStopLine, outcome: "stopped", nodeState: "stopped",
	},
	{
		name: "upload-cancelled-by-stop-without-bundle", args: []string{"--no-node-state"}, s3: true, signal: true,
		save: func(r *etcdsnap.SaveResult, stop error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("cancelled")
			return saveSnap, uploadFailed(stop)
		},
		text: saveProgress + saveStopLine, outcome: "stopped", nodeState: "skipped",
	},
	{
		name: "stopped-after-snapshot", s3: true, signal: true,
		save: func(r *etcdsnap.SaveResult, stop error) (string, error) {
			r.Path, r.Upload = saveSnap, snapUpload("")
			r.NodeState = &etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateStopped}
			return saveSnap, etcdsnap.NodeStateIncomplete(stop)
		},
		text: saveProgress + saveStopLine, outcome: "stopped", nodeState: "stopped",
	},
}

type saveRun struct {
	Stdout, Stderr string
	Exit           int
	Saves          int
}

func runSaveRowHere(t *testing.T, row saveRow, asJSON bool) saveRun {
	oldCfg, oldSave, oldNS := loadSnapshotConfig, saveSnapshot, loadNodeStateBackup
	defer func() { loadSnapshotConfig, saveSnapshot, loadNodeStateBackup = oldCfg, oldSave, oldNS }()
	var run saveRun
	loadSnapshotConfig = func() (etcdsnap.Config, error) {
		c := etcdsnap.Config{Dir: saveDir, Retain: 5}
		if row.s3 {
			c.S3 = objstore.Target{Bucket: "b", Prefix: "snaps"}
		}
		if row.cfgErr {
			return c, errors.New(saveRaw)
		}
		return c, nil
	}
	loadNodeStateBackup = func() (*etcdsnap.NodeState, error) {
		switch {
		case row.recipientsErr:
			return nil, errors.New(saveRaw)
		case row.noRecipients:
			return nil, nil
		}
		return &etcdsnap.NodeState{NodeIP: "10.0.0.1"}, nil
	}
	saveSnapshot = func(ctx context.Context, w io.Writer, o etcdsnap.SaveOptions) (string, error) {
		run.Saves++
		fmt.Fprint(w, saveProgress)
		var stop error
		if row.signal {
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			stop = ctx.Err()
		}
		r := &etcdsnap.SaveResult{}
		if o.Result != nil {
			r = o.Result
		}
		*r = etcdsnap.SaveResult{Dir: o.Dir}
		p, err := row.save(r, stop)
		if r.Path != "" {
			r.SHA256 = saveSHA256
		}
		fmt.Fprint(w, strings.Repeat(saveWarn, r.PruneWarnings))
		return p, err
	}
	args := append([]string{"snapshot", "save"}, row.args...)
	if asJSON {
		args = append(args, "-o", "json")
	}
	execute := func() {
		run.Stderr = captureStderr(t, func() {
			if row.brokenStdout {
				f, err := os.Open(os.DevNull)
				if err != nil {
					t.Fatal(err)
				}
				old := os.Stdout
				os.Stdout = f
				defer func() { os.Stdout = old; _ = f.Close() }()
			}
			root := NewRootCommand()
			root.SetArgs(args)
			run.Exit = ExitCode(root.Execute(), os.Stderr)
		})
	}
	// A closed pipe has to be the real fd 1: Go only dies of SIGPIPE writing to fd 1 or 2.
	if row.closedPipe {
		execute()
	} else {
		run.Stdout = captureStdout(t, execute)
	}
	return run
}

// A signal is the stimulus for the stop rows, so they run in a child process.
func TestSnapshotSaveSignalChild(t *testing.T) {
	name, out := os.Getenv("STRATUM_SAVE_ROW"), os.Getenv("STRATUM_SAVE_ROW_OUT")
	if name == "" {
		t.Skip("child half of the stop rows")
	}
	i := slices.IndexFunc(saveRows, func(r saveRow) bool { return r.name == name })
	if i < 0 {
		t.Fatalf("no row %q", name)
	}
	row := saveRows[i]
	row.brokenStdout = os.Getenv("STRATUM_SAVE_ROW_BROKEN") != ""
	row.closedPipe = os.Getenv("STRATUM_SAVE_ROW_CLOSED_PIPE") != ""
	run := runSaveRowHere(t, row, os.Getenv("STRATUM_SAVE_ROW_JSON") != "")
	if row.closedPipe {
		// The test binary prints its own result to stdout after this; keep that off the closed pipe.
		f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = f
	}
	b, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runSaveRow(t *testing.T, row saveRow, asJSON bool) saveRun {
	t.Helper()
	if !row.signal && !row.closedPipe {
		return runSaveRowHere(t, row, asJSON)
	}
	out := filepath.Join(t.TempDir(), "run.json")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSnapshotSaveSignalChild$")
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "KUBEBUILDER_ASSETS=") {
			env = append(env, kv)
		}
	}
	env = append(env, "STRATUM_SAVE_ROW="+row.name, "STRATUM_SAVE_ROW_OUT="+out)
	if asJSON {
		env = append(env, "STRATUM_SAVE_ROW_JSON=1")
	}
	if row.brokenStdout {
		env = append(env, "STRATUM_SAVE_ROW_BROKEN=1")
	}
	cmd.Env = env
	if row.closedPipe {
		cmd.Env = append(cmd.Env, "STRATUM_SAVE_ROW_CLOSED_PIPE=1")
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		var stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = w, &stderr
		err = cmd.Run()
		_ = w.Close()
		if err != nil {
			t.Fatalf("child for %s failed: %v\n%s", row.name, err, stderr.Bytes())
		}
	} else if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child for %s failed: %v\n%s", row.name, err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var run saveRun
	if err := json.Unmarshal(b, &run); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestSnapshotSaveTextUnchanged(t *testing.T) {
	for _, row := range saveRows {
		t.Run(row.name, func(t *testing.T) {
			run := runSaveRow(t, row, false)
			if run.Stdout != row.text {
				t.Errorf("text stdout changed.\n got: %q\nwant: %q", run.Stdout, row.text)
			}
			if run.Exit != row.exit {
				t.Errorf("exit = %d, want %d", run.Exit, row.exit)
			}
		})
	}
}

func TestSnapshotSaveExitCodesMatchAcrossModes(t *testing.T) {
	for _, row := range saveRows {
		t.Run(row.name, func(t *testing.T) {
			text, js := runSaveRow(t, row, false), runSaveRow(t, row, true)
			if text.Exit != js.Exit || js.Exit != row.exit {
				t.Errorf("exit text=%d json=%d, want both %d", text.Exit, js.Exit, row.exit)
			}
			if text.Saves != js.Saves {
				t.Errorf("saves text=%d json=%d, want the same", text.Saves, js.Saves)
			}
		})
	}
}

func TestSnapshotSaveJSONEveryOutcome(t *testing.T) {
	for _, row := range saveRows {
		t.Run(row.name, func(t *testing.T) {
			run := runSaveRow(t, row, true)
			line, rest, _ := strings.Cut(run.Stdout, "\n")
			if rest != "" || !strings.HasSuffix(run.Stdout, "\n") {
				t.Fatalf("stdout is not exactly one line:\n%q", run.Stdout)
			}
			doc, err := decodeSaveJSON([]byte(line))
			if err != nil {
				t.Fatalf("stdout does not decode as the contract: %v\n%s", err, line)
			}
			if doc.SchemaVersion != 1 || doc.Outcome != row.outcome || doc.NodeState.Result != row.nodeState || doc.Dir != saveDir {
				t.Errorf("schemaVersion %d, outcome %q, nodeState %q, dir %q; want 1, %q, %q, %q",
					doc.SchemaVersion, doc.Outcome, doc.NodeState.Result, doc.Dir, row.outcome, row.nodeState, saveDir)
			}
			if doc.Uploads == nil {
				t.Error("uploads is null, want a list")
			}
			if (doc.Failure != nil) != (row.outcome == "failed") {
				t.Errorf("failure = %+v with outcome %q; want it set exactly when the outcome is failed", doc.Failure, row.outcome)
			}
			hasSnap := row.save != nil && row.outcome != "failed" && row.name != "stopped-before-snapshot"
			if (doc.Snapshot != nil) != hasSnap || (hasSnap && (doc.Snapshot.Path != saveSnap || doc.Snapshot.Name != "x.db" || doc.Snapshot.SHA256 != saveSHA256)) {
				t.Errorf("snapshot = %+v, want set = %v", doc.Snapshot, hasSnap)
			}
			if strings.Contains(run.Stdout, saveRaw) {
				t.Errorf("stdout carries raw error text:\n%s", run.Stdout)
			}
			for _, l := range strings.SplitAfter(row.text, "\n") {
				if l != "" && !strings.Contains(run.Stderr, l) {
					t.Errorf("stderr lacks the text-mode line %q:\n%s", l, run.Stderr)
				}
			}
			if row.exit != 0 && !strings.Contains(run.Stderr, saveRaw) {
				t.Errorf("stderr lacks the raw error, which still prints there:\n%s", run.Stderr)
			}
			want, err := os.ReadFile(filepath.Join(saveFixtureDir, row.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, want); err != nil {
				t.Fatal(err)
			}
			if compact.String() != line {
				var pretty bytes.Buffer
				_ = json.Indent(&pretty, []byte(line), "", "  ")
				t.Errorf("stdout differs from fixture %s.json; got:\n%s", row.name, pretty.String())
			}
		})
	}
}

func TestSnapshotSaveJSONFailsWhenTheDocumentCannotBeWritten(t *testing.T) {
	const writeErr = "write the snapshot save document: write "
	for _, name := range []string{"saved-uploaded", "stopped-after-snapshot", "upload-denied"} {
		t.Run(name, func(t *testing.T) {
			i := slices.IndexFunc(saveRows, func(r saveRow) bool { return r.name == name })
			row := saveRows[i]
			row.brokenStdout = true
			run := runSaveRow(t, row, true)
			if run.Exit != 1 || !strings.Contains(run.Stderr, "stratum: ") || !strings.Contains(run.Stderr, writeErr) {
				t.Errorf("exit %d, stderr %q; want exit 1 and %q on stderr", run.Exit, run.Stderr, writeErr)
			}
			if row.exit != 0 && !strings.Contains(run.Stderr, saveRaw) {
				t.Errorf("stderr %q lacks the save's own error beside the write error", run.Stderr)
			}
		})
	}
}

func TestSnapshotSaveJSONSurvivesAReaderThatClosedThePipe(t *testing.T) {
	for _, name := range []string{"saved-uploaded", "upload-denied"} {
		t.Run(name, func(t *testing.T) {
			i := slices.IndexFunc(saveRows, func(r saveRow) bool { return r.name == name })
			row := saveRows[i]
			row.closedPipe = true
			run := runSaveRow(t, row, true)
			if run.Exit != 1 || !strings.Contains(run.Stderr, "write the snapshot save document: ") || !strings.Contains(run.Stderr, "broken pipe") {
				t.Errorf("exit %d, stderr %q; want exit 1 and the broken pipe named as the save document's", run.Exit, run.Stderr)
			}
		})
	}
}

func TestEverySaveConditionHasAReason(t *testing.T) {
	conds := []string{
		string(objstore.ListEndedDenied), string(objstore.ListEndedTimeout),
		string(objstore.ListEndedCancelled), string(objstore.ListEndedFailed),
		objstore.Condition(context.Canceled), objstore.Condition(context.DeadlineExceeded), objstore.Condition(errors.New(saveRaw)),
		etcdsnap.NodeStateSaveFailed, etcdsnap.NodeStateUploadFailed,
		saveRecipientsUnreadable, saveConfigUnreadable, saveEtcdSaveFailed,
	}
	for _, c := range conds {
		if snapshotSaveReasons[c] == "" {
			t.Errorf("condition %q has no reason, so the document would drop it", c)
		}
	}
}

func TestSnapshotSaveRefusesAnUnknownOutput(t *testing.T) {
	oldCfg, oldSave := loadSnapshotConfig, saveSnapshot
	t.Cleanup(func() { loadSnapshotConfig, saveSnapshot = oldCfg, oldSave })
	touched := false
	loadSnapshotConfig = func() (etcdsnap.Config, error) { touched = true; return etcdsnap.Config{}, nil }
	saveSnapshot = func(context.Context, io.Writer, etcdsnap.SaveOptions) (string, error) { touched = true; return "", nil }
	var stderr bytes.Buffer
	var exit int
	out := captureStdout(t, func() {
		root := NewRootCommand()
		root.SetArgs([]string{"snapshot", "save", "-o", "yaml"})
		exit = ExitCode(root.Execute(), &stderr)
	})
	if exit != 1 || out != "" || touched || !strings.Contains(stderr.String(), `"json"`) {
		t.Errorf("exit %d, stdout %q, config or save touched %v, stderr %q; want a refusal naming json before any read",
			exit, out, touched, stderr.String())
	}
}

const saveFixtureDir = "../../docs/docs/appendices/snapshot-save-fixtures"

func TestShippedSaveFixturesMatchTheContract(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(saveFixtureDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for _, p := range paths {
		got = append(got, strings.TrimSuffix(filepath.Base(p), ".json"))
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := decodeSaveJSON(data)
		if err != nil {
			t.Errorf("%s does not decode as the contract: %v", p, err)
			continue
		}
		if doc.SchemaVersion != 1 {
			t.Errorf("%s: schemaVersion %d, want 1", p, doc.SchemaVersion)
		}
	}
	for _, row := range saveRows {
		want = append(want, row.name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("fixtures %v, want one per outcome row %v", got, want)
	}
}
