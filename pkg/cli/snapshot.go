package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/ha"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/interrupt"
	mcpsrv "github.com/ctrliq/stratum/internal/mcp"
	"github.com/ctrliq/stratum/internal/objstore"
)

func newSnapshotCommand() *cobra.Command {
	return newGroupCommand("snapshot", "Scheduled etcd snapshots, S3 offload, and full-cluster restore",
		newSnapshotSaveCommand(),
		newSnapshotListCommand(),
		newSnapshotPruneCommand(),
		newSnapshotRestoreCommand(),
		newSnapshotPruneRestoresCommand(),
		newSnapshotRejoinCommand(),
		newSnapshotScheduleCommand(),
		newSnapshotKeygenCommand(),
		newSnapshotRestoreNodeStateCommand(),
	)
}

// snapshotDir is the directory a bare snapshot name resolves in
// (spec.snapshots.dir), a seam so tests need not touch /etc/stratum. Restore
// resolves names through it; save, list and prune instead take the directory
// from the resolved snapshot settings, so they cannot drift from the scheduled
// loop that owns the place.
var snapshotDir = cluster.LoadSnapshotDir

// loadSnapshotConfig and saveSnapshot are the config read and the etcd save
// behind seams, so tests reach neither the host's snapshot.conf (and its S3
// target) nor etcd. The settings carry the directory (Dir) the save, list and
// prune commands act in.
var (
	loadSnapshotConfig = cluster.LoadSnapshotConfig
	saveSnapshot       = etcdsnap.SaveContext
	s3Download         = (*objstore.Target).Download
	s3DownloadSHA256   = (*objstore.Target).DownloadSHA256
)

func newSnapshotSaveCommand() *cobra.Command {
	var name, output string
	var scheduled, noNodeState bool
	cmd := &cobra.Command{
		Use:   "save",
		Short: "Take an etcd snapshot now, with the node-state bundle when one is configured",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if output != "" && output != snapshotJSONOutput {
				return fmt.Errorf("unknown output format %q: %q or the default text table", output, snapshotJSONOutput)
			}
			stdout := io.Writer(os.Stdout)
			var res *etcdsnap.SaveResult
			var cfg etcdsnap.Config
			var cfgErr, recipientsErr error
			if output == snapshotJSONOutput {
				stdout, res = os.Stderr, &etcdsnap.SaveResult{}
				defer func() {
					doc := snapshotSaveDocument(cfg.Dir, res, noNodeState, cfgErr, recipientsErr, err)
					var stop *cleanStopExit
					if eerr := writeJSONDocument(cmd.OutOrStdout(), doc); eerr != nil {
						werr := fmt.Errorf("write the snapshot save document: %w", eerr)
						if err == nil || errors.As(err, &stop) {
							err = werr // replacing, not joining: a joined *cleanStopExit would let ExitCode find exit 0
						} else {
							err = errors.Join(err, werr)
						}
					}
				}()
			}
			cfg, cfgErr = loadSnapshotConfig()
			if cfgErr != nil {
				return cfgErr
			}
			// The save owns the shared interrupt context: cmd.Context() is
			// Background for every stratum invocation, so on the raw command
			// context a first Ctrl-C killed the etcdctl run mid-snapshot. On
			// this context the first signal stops the save at its next step
			// boundary (the etcdctl run, the digest, then the S3 upload) and a second
			// kills, the same contract the scheduled loop and the MCP tool run
			// under. A signal-asked stop exits 0; the partial snapshot the
			// etcdctl run leaves is the shape the scheduled loop already
			// tolerates and prune removes.
			ctx, stop := interrupt.DerivedContext(cmd.Context())
			defer stop()
			opts := etcdsnap.SaveOptions{Dir: cfg.Dir, Name: name, Retain: cfg.Retain, S3: cfg.S3Target(), Result: res}
			// A config that cannot say whether a bundle is wanted is not a
			// config that wants none: the snapshot is still taken, and the
			// save reports the backup set incomplete.
			var nodeStateErr error
			if !noNodeState {
				ns, nerr := loadNodeStateBackup()
				switch {
				case nerr != nil:
					recipientsErr = nerr
					nodeStateErr = etcdsnap.NodeStateIncomplete(
						fmt.Errorf("no bundle was taken, because the cluster config could not be read for its recipients: %w", nerr))
				case ns == nil:
					fmt.Fprintln(os.Stderr, "note: no node-state bundle is taken with this snapshot: spec.snapshots.nodeState names no recipient")
				}
				opts.NodeState = ns
			}
			p, err := saveSnapshot(ctx, stdout, opts)
			// A snapshot that exists is reported with the reason it has no
			// bundle, whatever else went wrong with it: a failed upload
			// beside it must not hide that the backup set is incomplete.
			if p != "" {
				err = errors.Join(err, nodeStateErr)
			}
			if err != nil && interrupt.ExpectedStop(ctx, err) {
				fmt.Fprintln(stdout, "stratum: snapshot save stopped (signal received)")
				return &cleanStopExit{stop: err}
			}
			if err != nil && !(p != "" && errors.Is(err, etcdsnap.ErrNodeStateIncomplete)) {
				return err
			}
			fmt.Fprintf(stdout, "snapshot saved: %s\n", p)
			if err != nil {
				return err
			}
			if t := cfg.S3Target(); t != nil {
				fmt.Fprintf(stdout, "uploaded to s3 bucket %q (prefix %q)\n", t.Bucket, t.Prefix)
				if opts.NodeState != nil {
					fmt.Fprintf(stdout, "node state uploaded to s3 bucket %q (prefix %q)\n", t.Bucket, etcdsnap.NodeStateTarget(t).Prefix)
				}
			}
			return nil
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&name, "name", "", "snapshot file name (default etcd-snapshot-<host>-<ts>.db)")
	fs.BoolVar(&scheduled, "scheduled", false, "(internal) invoked by the snapshot timer")
	fs.BoolVar(&noNodeState, "no-node-state", false, "take the etcd snapshot alone, without the node-state bundle")
	fs.StringVarP(&output, "output", "o", "",
		"output format: json emits one machine-readable document describing the save (outcome, snapshot, uploads, node-state bundle); the default text output is unchanged")
	return cmd
}

// Go kills a process with SIGPIPE when fd 1 is a pipe whose reader has gone,
// unless SIGPIPE is being received; receiving it makes the write return EPIPE.
func writeJSONDocument(w io.Writer, v any) error {
	sigpipe := make(chan os.Signal, 1)
	signal.Notify(sigpipe, syscall.SIGPIPE)
	defer signal.Stop(sigpipe)
	return json.NewEncoder(w).Encode(v)
}

// One format name for save and list, so callers ask both commands for JSON the same way.
const snapshotJSONOutput = "json"

// A schema version changes only for a removed or renamed field or a changed
// meaning. New fields, and new values of an enum field such as outcome,
// nodeState.result or an upload's result or condition, keep it, so a reader
// treats an unknown value as unknown rather than failing.
const (
	snapshotListSchemaVersion = 1
	snapshotSaveSchemaVersion = 1
)

type snapshotSaveJSON struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Outcome       string                     `json:"outcome"`
	Dir           string                     `json:"dir"`
	Snapshot      *snapshotSaveSnapshotJSON  `json:"snapshot"`
	Uploads       []snapshotSaveUploadJSON   `json:"uploads"`
	NodeState     snapshotSaveNodeStateJSON  `json:"nodeState"`
	Failure       *snapshotSaveConditionJSON `json:"failure"`
	PruneWarnings int                        `json:"pruneWarnings"`
}

type snapshotSaveSnapshotJSON struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256,omitempty"`
}

type snapshotSaveUploadJSON struct {
	Artifact  string `json:"artifact"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	Key       string `json:"key"`
	Result    string `json:"result"`
	Condition string `json:"condition,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type snapshotSaveNodeStateJSON struct {
	Result    string `json:"result"`
	Path      string `json:"path,omitempty"`
	Condition string `json:"condition,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type snapshotSaveConditionJSON struct {
	Condition string `json:"condition"`
	Reason    string `json:"reason"`
}

const (
	saveRecipientsUnreadable = "recipients-unreadable"
	saveConfigUnreadable     = "config-unreadable"
	saveEtcdSaveFailed       = "etcd-save-failed"
)

// snapshotSaveReasons are fixed phrases, so the document never carries a raw error.
var snapshotSaveReasons = map[string]string{
	string(objstore.ListEndedDenied):    "the object store refused the request (access denied)",
	string(objstore.ListEndedTimeout):   "the request to the object store timed out",
	string(objstore.ListEndedCancelled): "the request to the object store was cancelled",
	string(objstore.ListEndedFailed):    "the request to the object store failed",
	etcdsnap.NodeStateSaveFailed:        "the node-state bundle was not saved",
	etcdsnap.NodeStateUploadFailed:      "the node-state bundle was saved locally but not uploaded",
	saveRecipientsUnreadable:            "no bundle was taken: the cluster config could not be read for its recipients",
	saveConfigUnreadable:                "the snapshot config could not be read",
	saveEtcdSaveFailed:                  "the etcd snapshot was not taken",
}

func snapshotSaveUpload(artifact string, u *etcdsnap.UploadResult) snapshotSaveUploadJSON {
	out := snapshotSaveUploadJSON{Artifact: artifact, Bucket: u.Bucket, Prefix: u.Prefix, Key: u.Key, Result: "succeeded"}
	if u.Condition != "" {
		out.Result, out.Condition, out.Reason = "failed", u.Condition, snapshotSaveReasons[u.Condition]
	}
	return out
}

// Takes the command's returned err, so the outcome follows the same paths as the exit code.
func snapshotSaveDocument(dir string, res *etcdsnap.SaveResult, noNodeState bool, cfgErr, recipientsErr, err error) snapshotSaveJSON {
	doc := snapshotSaveJSON{SchemaVersion: snapshotSaveSchemaVersion, Dir: dir, Uploads: []snapshotSaveUploadJSON{},
		PruneWarnings: res.PruneWarnings}
	if res.Dir != "" {
		doc.Dir = res.Dir
	}
	if res.Path != "" {
		doc.Snapshot = &snapshotSaveSnapshotJSON{Path: res.Path, Name: filepath.Base(res.Path), SHA256: res.SHA256}
	}
	if res.Upload != nil {
		doc.Uploads = append(doc.Uploads, snapshotSaveUpload("snapshot", res.Upload))
	}
	if ns := res.NodeState; ns != nil && ns.Upload != nil {
		doc.Uploads = append(doc.Uploads, snapshotSaveUpload("node-state", ns.Upload))
	}
	switch ns := res.NodeState; {
	case res.Path == "":
		doc.NodeState.Result = "not-attempted"
	case recipientsErr != nil:
		doc.NodeState = snapshotSaveNodeStateJSON{Result: etcdsnap.NodeStateFailed, Condition: saveRecipientsUnreadable}
	case ns != nil:
		doc.NodeState = snapshotSaveNodeStateJSON{Result: ns.Result, Path: ns.Path, Condition: ns.Condition}
	case noNodeState:
		doc.NodeState.Result = "skipped"
	default:
		doc.NodeState.Result = "not-configured"
	}
	doc.NodeState.Reason = snapshotSaveReasons[doc.NodeState.Condition]
	var stop *cleanStopExit
	switch {
	case errors.As(err, &stop):
		doc.Outcome = "stopped"
	case res.Path == "":
		cond := saveEtcdSaveFailed
		if cfgErr != nil {
			cond = saveConfigUnreadable
		}
		doc.Outcome, doc.Failure = "failed", &snapshotSaveConditionJSON{Condition: cond, Reason: snapshotSaveReasons[cond]}
	case err != nil:
		doc.Outcome = "incomplete"
	default:
		doc.Outcome = "saved"
	}
	return doc
}

func newSnapshotListCommand() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List local + S3 snapshots",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "" {
				if output != snapshotJSONOutput {
					return fmt.Errorf("unknown output format %q: %q or the default text table", output, snapshotJSONOutput)
				}
				// One bounded read through the supported surface — the same
				// rows the backup_evidence tool serves, so the two surfaces
				// cannot drift.
				out := struct {
					SchemaVersion int `json:"schemaVersion"`
					mcpsrv.BackupEvidenceOut
				}{snapshotListSchemaVersion, backupEvidenceRows(cmd.Context(), mcpsrv.BackupEvidenceIn{})}
				if err := writeJSONDocument(cmd.OutOrStdout(), out); err != nil {
					return fmt.Errorf("write the snapshot list document: %w", err)
				}
				return nil
			}
			cfg, _ := loadSnapshotConfig()
			items, err := etcdsnap.List(cfg.Dir, cfg.S3Target())
			if err != nil {
				fmt.Fprintln(os.Stderr, "WARN:", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "%-46s %-6s %-10s %s\n", "NAME", "WHERE", "SIZE", "MODIFIED (UTC)")
			bundles, berr := etcdsnap.ListNodeState(cfg.Dir, cfg.S3Target())
			if berr != nil {
				fmt.Fprintln(os.Stderr, "WARN:", berr)
			}
			for _, it := range append(items, bundles...) {
				fmt.Fprintf(out, "%-46s %-6s %-10d %s\n", it.Name, it.Location, it.Size, it.Modified.UTC().Format("2006-01-02 15:04"))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "",
		"output format: json emits the engine's backup evidence as machine-readable rows (policy, local and remote catalogs, deduplicated census, maintenance); the default text table is unchanged")
	return cmd
}

func newSnapshotPruneCommand() *cobra.Command {
	var retain int
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Prune snapshots to the retention policy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadSnapshotConfig()
			if err != nil {
				// An unreadable config would leave the built-in defaults in
				// effect (retain 5, no S3), so pruning on it would delete
				// snapshots the operator's retention kept. Refuse, unless the
				// operator gave an explicit --retain: then prune locally to
				// exactly that, leaving S3 retention untouched.
				if retain <= 0 {
					return fmt.Errorf("read snapshot config (pass --retain N to prune to an explicit retention): %w", err)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "WARN: %v; pruning local snapshots to the --retain %d you passed, leaving S3 retention alone\n", err, retain)
				// No S3 target: the config the S3 settings came from is unreadable.
				// The directory does not come from snapshot.conf, so it still
				// resolves to the one the scheduled loop writes.
				cfg = etcdsnap.DefaultConfig()
				cfg.Dir = snapshotDir()
			}
			keep := cfg.Retain
			if retain > 0 {
				keep = retain
			}
			h, err := host.ShortName()
			if err != nil {
				return fmt.Errorf("snapshot prune: resolve host name: %w", err)
			}
			// PruneScheduled returns its failures instead of printing them;
			// the command keeps reporting them as WARN lines with exit status
			// 0 — a failed prune is a warning, not a command failure, since a
			// snapshot already succeeded.
			for _, perr := range etcdsnap.PruneScheduled(cfg.Dir, h, keep, cfg.S3Target()) {
				fmt.Printf("  WARN: %v\n", perr)
			}
			fmt.Printf("pruned to newest %d snapshot(s) for %s\n", keep, h)
			return nil
		},
	}
	cmd.Flags().IntVar(&retain, "retain", 0, "keep newest N (default: the configured retention)")
	return cmd
}

// resolveSnapshotArg maps the bare NAME `snapshot list` prints to its file
// under the snapshot dir. Anything with a path separator, and s3://
// keys, pass through unchanged, so full paths keep working. A file in the
// working directory needs ./NAME. A relative path is made absolute so one
// that starts with "-" cannot reach etcdutl as a flag. It is prefixed with the
// working directory, not cleaned: Clean folds ".." lexically, which past a
// symlink names a different file.
func resolveSnapshotArg(arg string) (string, error) {
	if arg == "." || arg == ".." || strings.HasPrefix(arg, "s3://") {
		return arg, nil
	}
	if filepath.Base(arg) != arg {
		if filepath.IsAbs(arg) {
			return arg, nil
		}
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return strings.TrimRight(wd, "/") + "/" + arg, nil
	}
	return filepath.Join(snapshotDir(), arg), nil
}

// The restore's own watchers are its restart set (etcdsnap.RestoreRestartSet):
// the host-side watchers and in-cluster workloads the restore restarts because
// they hold watches, or start-up state, from before it. What is left for the
// operator is the same whether or not every one of those restarts worked.
var restoreStillToDo = etcdsnap.StillToDo(true)

var restoreNextSteps = "\nseed restored. " + etcdsnap.RestoreRestartSet().RestartedProse() +
	"\n\n" + restoreStillToDo

// restoreIncompleteNextSteps is for a restore whose data is in place but that
// could not restart every watcher. The error names the ones it could not.
//
// The in-cluster workloads are restarted through the seed's own apiserver, and on
// the seed: before the other control planes rejoin, admin.conf's server may be
// the VIP, which can lead to a member that still holds the old datastore.
var restoreIncompleteNextSteps = `
seed restored, but NOT every component holding a pre-restore watch or start-up
state was restarted (the error below names them). Do not run the restore again. Restart
them by hand — the host-side watchers by killing the process, which restarts it,
and the in-cluster workloads, on this seed node, with
` + etcdsnap.CommandLines(etcdsnap.SeedRolloutRestartCommands()) + `

` + restoreStillToDo

// restoreLocalSeed is etcdsnap.RestoreLocalSeed, indirected for tests.
var restoreLocalSeed = etcdsnap.RestoreLocalSeed

// staleTempAge is how old a download temp file in the snapshot dir must be
// before restore removes it: a live download rewrites its file continuously.
const staleTempAge = 15 * time.Minute

// openSnapshotDir opens dir, creating it 0700 if it is missing, and returns a
// handle to it. It refuses a download dir other users could swap files in: the
// snapshot holds every Secret. Each component is opened without following
// symlinks, so a symlink anywhere in the path is refused, and the checks are
// made on the opened directory, which the caller then writes through: swapping
// the path for a symlink afterwards redirects nothing. An existing dir is
// checked, never chmodded, so a misconfigured spec.snapshots.dir (/) is not
// changed as root.
func openSnapshotDir(dir string) (_ *os.Root, err error) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("snapshot dir %s is not an absolute path", dir)
	}
	root, err := os.OpenRoot(string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = root.Close() // root is the deepest handle opened so far
		}
	}()
	for _, comp := range strings.Split(dir, string(filepath.Separator)) {
		if comp == "" {
			continue
		}
		fi, err := root.Lstat(comp)
		if errors.Is(err, fs.ErrNotExist) {
			if err = root.Mkdir(comp, 0o700); err == nil {
				fi, err = root.Lstat(comp)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot dir %s: %w", dir, err)
		}
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			return nil, fmt.Errorf("snapshot dir %s has a symlink at %q; refusing to download into it", dir, comp)
		case !fi.IsDir():
			return nil, fmt.Errorf("snapshot dir %s: %q is not a directory", dir, comp)
		}
		next, err := root.OpenRoot(comp)
		if err != nil {
			return nil, fmt.Errorf("snapshot dir %s: %w", dir, err)
		}
		_ = root.Close()
		root = next
		// comp may have been swapped for a symlink between the Lstat and the open.
		if st, err := root.Stat("."); err != nil || !os.SameFile(fi, st) {
			return nil, fmt.Errorf("snapshot dir %s: %q changed while it was being opened", dir, comp)
		}
	}
	fi, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("snapshot dir %s is writable by group or others (%04o); chmod it to 0700 or pick another spec.snapshots.dir", dir, fi.Mode().Perm())
	}
	// The owner can swap files in a dir whatever its mode.
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != geteuid() {
		return nil, fmt.Errorf("snapshot dir %s is owned by uid %d, not by the user running restore (uid %d)", dir, st.Uid, geteuid())
	}
	return root, nil
}

// geteuid is os.Geteuid, indirected for tests.
var geteuid = func() uint32 { return uint32(os.Geteuid()) }

// s3RestoreName returns the object name src asks for under the configured
// target t. Restore only has t's credentials, so a URL naming another bucket,
// or a key directory other than t's prefix, is refused rather than served from
// t: the admin would restore a different snapshot from the one they named. A
// bare key (no directory part) is the name under t's prefix.
func s3RestoreName(src string, t *objstore.Target) (string, error) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(src, "s3://"), "/")
	if bucket != t.Bucket {
		return "", fmt.Errorf("%s names bucket %q, but restore uses the configured S3 target, bucket %q", src, bucket, t.Bucket)
	}
	name := path.Base(key)
	if key == "" || strings.HasSuffix(key, "/") || name == "." || name == ".." {
		return "", fmt.Errorf("%s names no snapshot object", src)
	}
	// Compare the literal key: path.Dir would clean dot segments and repeated
	// slashes that S3 keeps, so "other/../x.db" would pass as "x.db".
	if want := t.Key(name); strings.Contains(key, "/") && key != want {
		return "", fmt.Errorf("%s is outside the configured S3 target's prefix, and restore uses the configured target, which would fetch %q from bucket %q", src, want, t.Bucket)
	}
	return name, nil
}

// parseSnapshotSHA256 returns s, the digest a snapshot save prints or its
// sha256:<hex> form, as lowercase hex.
func parseSnapshotSHA256(s string) (string, error) {
	digest := strings.ToLower(strings.TrimPrefix(s, "sha256:"))
	if b, err := hex.DecodeString(digest); err != nil || len(b) != 32 {
		return "", fmt.Errorf("--sha256 %q is not a SHA-256 digest: want the 64 hex digits `stratum snapshot save` printed", s)
	}
	return digest, nil
}

func newSnapshotRestoreCommand() *cobra.Command {
	var yes, noSHA256 bool
	var wantSHA256 string
	cmd := &cobra.Command{
		Use:   "restore <NAME|FILE|s3://bucket/key>",
		Short: "Restore etcd from a snapshot on this seed node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("stratum snapshot restore is disruptive (resets etcd on this seed node); re-run with --yes")
			}
			// Changed, not non-empty: --sha256 "$UNSET" must not drop the check.
			if cmd.Flags().Changed("sha256") {
				var err error
				if wantSHA256, err = parseSnapshotSHA256(wantSHA256); err != nil {
					return err
				}
			}
			src := args[0]
			local, err := resolveSnapshotArg(src)
			if err != nil {
				return fmt.Errorf("resolve snapshot %q: %w", src, err)
			}
			if strings.HasPrefix(src, "s3://") {
				// An unreadable config falls back to the defaults (no S3), whose
				// "needs an S3 target" would misname the problem.
				cfg, err := loadSnapshotConfig()
				if err != nil {
					return fmt.Errorf("read snapshot config: %w", err)
				}
				t := cfg.S3Target()
				if t == nil {
					return fmt.Errorf("s3:// restore needs an S3 target (configure it with `stratum snapshot schedule --s3-bucket …`)")
				}
				name, err := s3RestoreName(src, t)
				if err != nil {
					return err
				}
				// Whoever can write the bucket chooses what this downloads, and
				// the restored datastore decides who is cluster-admin.
				if wantSHA256 == "" && !noSHA256 {
					return fmt.Errorf("pass --sha256 with the digest `stratum snapshot save` printed for %s, so an object "+
						"replaced in the bucket is refused. If you have no record of it and trust everyone who can write "+
						"the bucket, pass --no-sha256 instead. Nothing was downloaded or stopped", name)
				}
				dir := snapshotDir()
				root, err := openSnapshotDir(dir)
				if err != nil {
					return err
				}
				defer root.Close()
				if err := objstore.RemoveStaleTemps(root, name, staleTempAge); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: removing stale download temp files in %s: %v\n", dir, err)
				}
				local = filepath.Join(dir, name)
				fmt.Printf("downloading %s -> %s\n", src, local)
				if wantSHA256 != "" {
					if err := s3DownloadSHA256(t, context.Background(), root, name, wantSHA256); err != nil {
						return fmt.Errorf("%w (nothing was stopped)", err)
					}
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: --no-sha256: %s is restored without checking that it is the snapshot that was saved\n", src)
					if err := s3Download(t, context.Background(), root, name); err != nil {
						return err
					}
				}
			} else if wantSHA256 != "" {
				got, err := etcdsnap.FileSHA256(context.Background(), local)
				if err != nil {
					return fmt.Errorf("check the snapshot's SHA-256: %w (nothing was stopped)", err)
				}
				if got != wantSHA256 {
					return fmt.Errorf("snapshot %s has SHA-256 %s, not the --sha256 given (nothing was stopped)", local, got)
				}
			}
			if err := restoreLocalSeed(os.Stdout, local); err != nil {
				if errors.Is(err, etcdsnap.ErrWatchersNotRestarted) {
					fmt.Fprint(cmd.OutOrStdout(), restoreIncompleteNextSteps)
				}
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), restoreNextSteps)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "proceed (restore stops apiserver+etcd and resets etcd to a new single-member cluster)")
	cmd.Flags().StringVar(&wantSHA256, "sha256", "", "refuse a snapshot that does not have this SHA-256, as printed by snapshot save (required for s3:// unless --no-sha256)")
	cmd.Flags().BoolVar(&noSHA256, "no-sha256", false, "restore an s3:// snapshot without --sha256, trusting everyone who can write the bucket")
	cmd.MarkFlagsMutuallyExclusive("sha256", "no-sha256")
	return cmd
}

// newSnapshotPruneRestoresCommand lists, and with --yes removes, the etcd data
// copies snapshot restore keeps beside the data dir. Listing is the
// default: a pre-restore copy can be the only copy of the data from before a
// restore, so nothing removes one without being asked.
func newSnapshotPruneRestoresCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "prune-restores",
		Short: "List, or with --yes remove, the etcd data copies snapshot restore keeps",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			copies, err := etcdsnap.RestoreCopies()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(copies) == 0 {
				fmt.Fprintln(out, "no restore copies to remove")
				return nil
			}
			var total int64
			fmt.Fprintf(out, "%-15s %-10s %-17s %s\n", "KIND", "SIZE", "MODIFIED (UTC)", "PATH")
			for _, c := range copies {
				total += c.Bytes
				fmt.Fprintf(out, "%-15s %-10s %-17s %s\n", c.Kind, etcdsnap.HumanBytes(c.Bytes),
					c.Modified.UTC().Format("2006-01-02 15:04"), c.Path)
			}
			if !yes {
				fmt.Fprintf(out, "\n%d restore copies, %s. Nothing was removed; once the cluster is verified, "+
					"re-run with --yes to remove them.\n", len(copies), etcdsnap.HumanBytes(total))
				return nil
			}
			removed, err := etcdsnap.RemoveRestoreCopies(copies)
			for _, c := range removed {
				fmt.Fprintf(out, "removed %s\n", c.Path)
			}
			if kept := len(copies) - len(removed); err == nil && kept > 0 {
				fmt.Fprintf(out, "left %d copies that changed after they were listed; re-run to review them\n", kept)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "remove them (each is a full copy of etcd's data; a pre-restore copy may be the only copy of the data from before a restore)")
	return cmd
}

func newSnapshotRejoinCommand() *cobra.Command {
	var server string
	var yes, force bool
	cmd := &cobra.Command{
		Use:   "rejoin",
		Short: "Rejoin a restored cluster (wipes this node's etcd unless it can resume)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if server == "" {
				return fmt.Errorf("stratum snapshot rejoin requires --server https://<seed-ip>:6443")
			}
			if !yes {
				return fmt.Errorf("stratum snapshot rejoin is disruptive (wipes this node's etcd data unless it finds a member it can resume); re-run with --yes")
			}
			u, err := url.Parse(server)
			if err != nil || u.Hostname() == "" {
				return fmt.Errorf("invalid --server %q: %v", server, err)
			}
			return ha.RejoinEtcd(cmd.Context(), os.Stdout, u.Hostname(), force)
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&server, "server", "", "the restored seed control-plane URL, e.g. https://<cp1-ip>:6443")
	fs.BoolVar(&yes, "yes", false, "proceed (rejoins the restored cluster; wipes this node's etcd unless it can resume an existing member)")
	fs.BoolVar(&force, "force", false, "wipe even though this node's etcd still has quorum with its own cluster (its data is discarded)")
	return cmd
}

// scheduleLoadConfig and scheduleSaveConfig are `snapshot schedule`'s config
// read and write behind seams: the real ones use the fixed /etc/stratum paths,
// which a test must not touch.
var (
	scheduleLoadConfig = cluster.LoadSnapshotConfig
	scheduleSaveConfig = etcdsnap.SaveConfig
)

func newSnapshotScheduleCommand() *cobra.Command {
	var (
		retain    int
		bucket    string
		endpoint  string
		region    string
		prefix    string
		pathStyle bool
		snaps     bool
	)
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Configure the snapshot retention/S3-offload schedule",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Seed from what is in effect: the existing conf, else config.yaml, plus
			// env creds. Seeding from the defaults would write a conf that drops
			// config.yaml's S3 target, and the file then wins.
			// An unreadable snapshot.conf is an error, not "no file": saving over it
			// from the defaults would silently replace what the operator configured.
			cfg, err := scheduleLoadConfig()
			if err != nil {
				return fmt.Errorf("read snapshot config (not overwriting it): %w", err)
			}
			// Each S3 flag applies only when it was passed: an unset flag means
			// "not stated", not "set to empty", so a lone --s3-bucket must not wipe
			// the configured endpoint/region/prefix/path-style. Key on Changed, not
			// on values: an explicit --s3-path-style=false must override a
			// configured true even though false is also the flag's default.
			var detailFlags []string
			if cmd.Flags().Changed("s3-endpoint") {
				detailFlags = append(detailFlags, "--s3-endpoint")
			}
			if cmd.Flags().Changed("s3-region") {
				detailFlags = append(detailFlags, "--s3-region")
			}
			if cmd.Flags().Changed("s3-prefix") {
				detailFlags = append(detailFlags, "--s3-prefix")
			}
			if cmd.Flags().Changed("s3-path-style") {
				detailFlags = append(detailFlags, "--s3-path-style")
			}
			// An explicitly empty --s3-bucket is refused before anything is
			// saved: saving it would clear the configured bucket and with it the
			// omitted S3 details (SaveConfig writes the S3_* keys only while a
			// bucket is set), while the way to stop S3 uploads is to drop the
			// S3 target from the snapshot config file.
			if cmd.Flags().Changed("s3-bucket") && strings.TrimSpace(bucket) == "" {
				return fmt.Errorf("snapshot schedule: --s3-bucket was passed empty: an empty bucket is refused; to stop S3 uploads instead, remove the S3_BUCKET line from %s", etcdsnap.ConfigPath)
			}
			// An S3 detail flag configures nothing without a bucket: refuse rather
			// than silently save a no-op. Either --s3-bucket in this call or a
			// bucket already in the loaded config is enough; the empty value above
			// is already refused, so the passed bucket is a real target.
			effectiveBucket := cfg.S3.Bucket
			if cmd.Flags().Changed("s3-bucket") {
				effectiveBucket = bucket
			}
			if len(detailFlags) > 0 && effectiveBucket == "" {
				verb := "needs"
				if len(detailFlags) > 1 {
					verb = "need"
				}
				return fmt.Errorf("snapshot schedule: %s %s an S3 bucket: pass --s3-bucket (no bucket is configured)", strings.Join(detailFlags, ", "), verb)
			}
			if retain > 0 {
				cfg.Retain = retain
			}
			if cmd.Flags().Changed("s3-bucket") {
				cfg.S3.Bucket = bucket
			}
			if cmd.Flags().Changed("s3-endpoint") {
				cfg.S3.Endpoint = endpoint
			}
			if cmd.Flags().Changed("s3-region") {
				cfg.S3.Region = region
			}
			if cmd.Flags().Changed("s3-prefix") {
				cfg.S3.Prefix = prefix
			}
			if cmd.Flags().Changed("s3-path-style") {
				cfg.S3.PathStyle = pathStyle
			}
			// credentials come from the environment (STRATUM_S3_*/AWS_*) — never
			// argv; LoadConfig already overlaid them onto cfg.S3. SaveConfig
			// will not write them back out.
			if err := scheduleSaveConfig(os.Stdout, cfg); err != nil {
				return err
			}
			if cfg.HasPersistedCredentials() {
				fmt.Printf("note: %s holds S3 credentials on disk (left unchanged); to migrate them off disk, first configure STRATUM_S3_*/AWS_* in the snapshot process environment, then remove S3_ACCESS_KEY/S3_SECRET_KEY from this file and verify S3 uploads\n", etcdsnap.ConfigPath)
			}
			// No timer units under the supervisor: the controller's snapshot loop
			// reads this config on every tick, so saving it IS the schedule change.
			// Disabling still goes through the cluster config (spec.snapshots).
			if snaps {
				fmt.Printf("snapshot schedule updated (retain=%d, s3-bucket=%q); the running controller's snapshot loop picks it up on its next tick\n", cfg.Retain, cfg.S3.Bucket)
			} else {
				fmt.Println("note: to disable scheduled snapshots set spec.snapshots.disabled=true in /etc/stratum/config.yaml and restart the controller (config kept)")
			}
			return nil
		},
	}
	fs := cmd.Flags()
	fs.IntVar(&retain, "retain", 0, "snapshots to keep per node (0 = leave unchanged)")
	fs.StringVar(&bucket, "s3-bucket", "", "S3 bucket for off-box copies (enables S3 offload)")
	fs.StringVar(&endpoint, "s3-endpoint", "", "custom S3 endpoint (for MinIO/Ceph/etc.)")
	fs.StringVar(&region, "s3-region", "", "S3 region (default us-east-1)")
	fs.StringVar(&prefix, "s3-prefix", "", "key prefix within the bucket")
	fs.BoolVar(&pathStyle, "s3-path-style", false, "path-style addressing (typical for non-AWS)")
	fs.BoolVar(&snaps, "snapshots", true, "false prints how to disable scheduled snapshots instead of the update confirmation; it does not disable them, and the config is saved either way")
	return cmd
}

// ------------------------------------------------------------ backup evidence

func init() {
	// The engine's MCP package cannot import this one — this one imports it —
	// so the backup_evidence tool gets its evidence reader the same way the
	// controller gets its evidence sampler: a seam wired from here, at
	// startup, never an import. What it serves is the supported surface, the
	// same BackupEvidence read an external pinned binary calls.
	mcpsrv.BackupEvidenceRead = backupEvidenceRows
}

// backupEvidenceRows restates one bounded read from the supported surface —
// BackupEvidence, the same call an external pinned binary makes — as the
// shared machine-readable rows: the document `snapshot list -o json` prints
// and the backup_evidence tool serves, so the two surfaces cannot drift.
// Stamps are RFC 3339 UTC and durations whole seconds; nil lists become
// empty ones so the document's shape never moves.
func backupEvidenceRows(ctx context.Context, in mcpsrv.BackupEvidenceIn) mcpsrv.BackupEvidenceOut {
	res := BackupEvidence(ctx,
		WithBackupEvidenceMaxEntries(in.MaxEntries),
		WithBackupEvidenceMaxBytes(in.MaxBytes),
		WithBackupEvidenceMaxTime(time.Duration(in.MaxSeconds)*time.Second),
	)
	return mcpsrv.BackupEvidenceOut{
		Policy:      backupPolicyRow(res.Policy),
		Node:        res.Node,
		NodeUID:     res.NodeUID,
		Local:       backupLocalRow(res.Local),
		Remote:      backupRemoteRow(res.Remote),
		Backups:     backupCensusRow(res.Backups),
		Maintenance: backupMaintenanceRow(res.Maintenance),
		Complete:    res.Complete,
		Warnings:    backupRowStrings(res.Warnings),
	}
}

// backupEvidenceStamp renders one evidence timestamp: RFC 3339 UTC, empty for
// the zero time, which the contract reads as an absent value.
func backupEvidenceStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// backupRowStrings keeps the document's shape still: a nil list becomes an
// empty one, never JSON null.
func backupRowStrings(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

// backupPolicyRow restates the effective policy, pairing every value with its
// provenance as the stable strings the machine-readable contract pins.
func backupPolicyRow(p BackupPolicy) mcpsrv.BackupPolicyRow {
	return mcpsrv.BackupPolicyRow{
		State:           string(p.State),
		IntervalSeconds: int64(p.Interval / time.Second),
		IntervalFrom:    string(p.IntervalFrom),
		Retain:          p.Retain,
		RetainFrom:      string(p.RetainFrom),
		Copy:            string(p.Copy),
		CopyFrom:        string(p.CopyFrom),
		Dir:             p.Dir,
		DirFrom:         string(p.DirFrom),
		Warnings:        backupRowStrings(p.Warnings),
	}
}

// backupArtifactRow restates one enumerated artifact.
func backupArtifactRow(a BackupArtifact) mcpsrv.BackupArtifactRow {
	return mcpsrv.BackupArtifactRow{
		ID:         a.ID,
		Location:   a.Location,
		LocationID: a.LocationID,
		CopyID:     a.CopyID,
		Created:    backupEvidenceStamp(a.Created),
		Size:       a.Size,
		Digest:     a.Digest,
	}
}

// backupArtifactRows restates a catalog half's artifacts.
func backupArtifactRows(as []BackupArtifact) []mcpsrv.BackupArtifactRow {
	out := make([]mcpsrv.BackupArtifactRow, 0, len(as))
	for _, a := range as {
		out = append(out, backupArtifactRow(a))
	}
	return out
}

// backupLocalRow restates the bounded local catalog.
func backupLocalRow(l BackupLocalCatalog) mcpsrv.BackupLocalRow {
	return mcpsrv.BackupLocalRow{
		Node:      l.Node,
		Artifacts: backupArtifactRows(l.Artifacts),
		Complete:  l.Complete,
		Warnings:  backupRowStrings(l.Warnings),
	}
}

// backupRemoteRow restates the bounded remote catalog.
func backupRemoteRow(r BackupRemoteCatalog) mcpsrv.BackupRemoteRow {
	return mcpsrv.BackupRemoteRow{
		Copies:   backupArtifactRows(r.Copies),
		Old:      backupArtifactRows(r.Old),
		Complete: r.Complete,
		Warnings: backupRowStrings(r.Warnings),
	}
}

// backupCensusRow restates the deduplicated census, giving each entry its own
// artifact values so no pointer reaches back into the surface's result.
func backupCensusRow(c BackupCensus) mcpsrv.BackupCensusRow {
	entries := make([]mcpsrv.BackupCensusEntryRow, 0, len(c.Entries))
	for _, e := range c.Entries {
		row := mcpsrv.BackupCensusEntryRow{ID: e.ID, OldRemote: e.OldRemote}
		if e.Local != nil {
			local := backupArtifactRow(*e.Local)
			row.Local = &local
		}
		if e.Remote != nil {
			remote := backupArtifactRow(*e.Remote)
			row.Remote = &remote
		}
		entries = append(entries, row)
	}
	return mcpsrv.BackupCensusRow{
		Node:      c.Node,
		Entries:   entries,
		Complete:  c.Complete,
		Warnings:  backupRowStrings(c.Warnings),
		Retention: backupRowStrings(c.Retention),
	}
}

// backupMaintenanceRow restates the loop's durable maintenance state, with
// each attempt's typed outcome.
func backupMaintenanceRow(m BackupMaintenance) mcpsrv.BackupMaintenanceRow {
	return mcpsrv.BackupMaintenanceRow{
		Save:              backupAttemptRow(m.Save),
		Upload:            backupAttemptRow(m.Upload),
		Prune:             backupAttemptRow(m.Prune),
		LastSaveSuccess:   backupEvidenceStamp(m.LastSaveSuccess),
		LastUploadSuccess: backupEvidenceStamp(m.LastUploadSuccess),
		Warnings:          backupRowStrings(m.Warnings),
		AttemptsKnown:     m.AttemptsKnown,

		NodeState:                  backupAttemptRowOrNone(m.NodeState),
		NodeStateUpload:            backupAttemptRowOrNone(m.NodeStateUpload),
		LastNodeStateSuccess:       backupEvidenceStamp(m.LastNodeStateSuccess),
		LastNodeStateUploadSuccess: backupEvidenceStamp(m.LastNodeStateUploadSuccess),
	}
}

// backupAttemptRowOrNone is backupAttemptRow for an attempt a node may never
// make: nil when none is recorded, so the row is absent rather than empty.
func backupAttemptRowOrNone(a BackupAttempt) *mcpsrv.BackupAttemptRow {
	if a.AttemptedAt.IsZero() && a.Outcome == "" {
		return nil
	}
	row := backupAttemptRow(a)
	return &row
}

// backupAttemptRow restates one recorded attempt with its typed outcome.
func backupAttemptRow(a BackupAttempt) mcpsrv.BackupAttemptRow {
	return mcpsrv.BackupAttemptRow{
		AttemptedAt: backupEvidenceStamp(a.AttemptedAt),
		Outcome:     string(a.Outcome),
	}
}
