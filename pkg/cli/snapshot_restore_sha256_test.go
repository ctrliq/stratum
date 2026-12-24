package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/objstore"
)

// The bucket holds object where the admin saved "saved". The download is the
// real one, over HTTP; only the restore, which would stop the control plane, is
// replaced.
func TestSnapshotRestoreS3ChecksTheDigest(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("saved")))
	for _, tc := range []struct {
		name, object string
		args         []string
		wantErr      string // empty: restored
		requests     bool
	}{
		{"swapped object", "swapped", []string{"--sha256", digest}, "nothing was stopped", true},
		{"saved object", "saved", []string{"--sha256", digest}, "", true},
		{"upper-case digest", "saved", []string{"--sha256", strings.ToUpper(digest)}, "", true},
		{"prefixed digest", "saved", []string{"--sha256", "sha256:" + digest}, "", true},
		{"no digest", "saved", nil, "--sha256", false},
		{"empty digest", "saved", []string{"--sha256", ""}, "not a SHA-256 digest", false},
		{"short digest", "saved", []string{"--sha256", digest[:62]}, "not a SHA-256 digest", false},
		{"not hex", "saved", []string{"--sha256", strings.Repeat("z", 64)}, "not a SHA-256 digest", false},
		{"both flags", "saved", []string{"--sha256", digest, "--no-sha256"}, "none of the others can be", false},
		{"--no-sha256", "swapped", []string{"--no-sha256"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = io.WriteString(w, tc.object)
			}))
			defer srv.Close()
			dir := useSnapshotDir(t)
			loadSnapshotConfig = func() (etcdsnap.Config, error) {
				return etcdsnap.Config{S3: objstore.Target{Endpoint: srv.URL, Bucket: "b", AccessKey: "k", SecretKey: "s", PathStyle: true}}, nil
			}
			local := filepath.Join(dir, "x.db")
			if err := os.WriteFile(local, []byte("local copy"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldRestore := restoreLocalSeed
			t.Cleanup(func() { restoreLocalSeed = oldRestore })
			restored := ""
			restoreLocalSeed = func(_ io.Writer, p string) error {
				b, err := os.ReadFile(p)
				restored = string(b)
				return err
			}

			var stderr bytes.Buffer
			cmd := newSnapshotRestoreCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{"s3://b/x.db", "--yes"}, tc.args...))
			err := cmd.Execute()
			if (requests.Load() > 0) != tc.requests {
				t.Errorf("%d requests to the bucket, want any = %v", requests.Load(), tc.requests)
			}
			if tc.wantErr == "" {
				if err != nil || restored != tc.object {
					t.Fatalf("err = %v, restored %q; want %q restored", err, restored, tc.object)
				}
				if warned := strings.Contains(stderr.String(), "without checking"); warned != (tc.args[0] == "--no-sha256") {
					t.Errorf("warned = %v:\n%s", warned, stderr.String())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || restored != "" {
				t.Fatalf("err = %v, restored %q; want a refusal with %q and no restore", err, restored, tc.wantErr)
			}
			if b, _ := os.ReadFile(local); string(b) != "local copy" {
				t.Errorf("the local snapshot of that name now holds %q", b)
			}
			if es, _ := os.ReadDir(dir); len(es) != 1 {
				t.Errorf("the snapshot dir holds %d entries, want only x.db", len(es))
			}
		})
	}
}

// A local file is checked only when a digest is given: it is on this node's
// disk, not in the bucket, unless the admin copied it from there.
func TestSnapshotRestoreLocalFileChecksTheDigestGiven(t *testing.T) {
	dir := useSnapshotDir(t)
	if err := os.WriteFile(filepath.Join(dir, "x.db"), []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRestore := restoreLocalSeed
	t.Cleanup(func() { restoreLocalSeed = oldRestore })
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no digest", []string{"x.db"}, ""},
		{"its digest", []string{"x.db", "--sha256", fmt.Sprintf("%x", sha256.Sum256([]byte("saved")))}, ""},
		{"another digest", []string{"x.db", "--sha256", strings.Repeat("ab", 32)}, "not the --sha256 given"},
		{"a missing file", []string{"y.db", "--sha256", strings.Repeat("ab", 32)}, "no such file"},
		{"a directory", []string{dir, "--sha256", strings.Repeat("ab", 32)}, "not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restored := false
			restoreLocalSeed = func(io.Writer, string) error { restored = true; return nil }
			cmd := newSnapshotRestoreCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append(tc.args, "--yes"))
			err := cmd.Execute()
			if tc.wantErr == "" {
				if err != nil || !restored {
					t.Fatalf("err = %v, restored = %v; want it restored", err, restored)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || restored {
				t.Fatalf("err = %v, restored = %v; want a refusal with %q", err, restored, tc.wantErr)
			}
		})
	}
}
