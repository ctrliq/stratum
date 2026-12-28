package etcdsnap_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/objstore"
)

const deniedXML = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`

func deny(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, deniedXML)
}

// acceptS3 answers a single PUT, a multipart upload, an empty listing and a delete as S3 does.
func acceptS3(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, _ = io.Copy(io.Discard, r.Body)
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><ETag>"x"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodPut:
		w.Header().Set("ETag", `"x"`)
	case r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// uploadTimeout passes its deadline only when expired, so the etcdctl run's speed cannot matter.
type uploadTimeout struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func (c *uploadTimeout) Done() <-chan struct{} { return c.done }

func (c *uploadTimeout) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *uploadTimeout) expire() { c.once.Do(func() { close(c.done) }) }

func stubTarget(t *testing.T, prefix string, h http.HandlerFunc) *objstore.Target {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &objstore.Target{Endpoint: srv.URL, Bucket: "b", Prefix: prefix, AccessKey: "k", SecretKey: "s", PathStyle: true}
}

func TestSaveContextFillsResult(t *testing.T) {
	type tc struct {
		name    string
		etcdctl string
		noState bool
		breakNS bool
		retain  int
		prefix  string
		handler func(cancel context.CancelFunc) http.HandlerFunc
		timeout bool
		check   func(t *testing.T, dir, path string, r etcdsnap.SaveResult)
	}
	snapshotUpload := func(t *testing.T, r etcdsnap.SaveResult, path, prefix, cond string) {
		t.Helper()
		key := filepath.Base(path)
		if prefix != "" {
			key = prefix + "/" + key
		}
		want := etcdsnap.UploadResult{Bucket: "b", Prefix: prefix, Key: key, Condition: cond}
		if r.Upload == nil || *r.Upload != want {
			t.Errorf("Upload = %+v, want %+v", r.Upload, want)
		}
	}
	for _, c := range []tc{
		{
			name: "uploaded with its bundle", prefix: "clusters/a",
			handler: func(context.CancelFunc) http.HandlerFunc { return acceptS3 },
			check: func(t *testing.T, dir, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "clusters/a", "")
				ns := r.NodeState
				if ns == nil || ns.Result != etcdsnap.NodeStateSaved || ns.Condition != "" ||
					filepath.Dir(ns.Path) != filepath.Join(dir, etcdsnap.NodeStateDir) {
					t.Fatalf("NodeState = %+v, want the saved bundle", ns)
				}
				want := etcdsnap.UploadResult{Bucket: "b", Prefix: "clusters/a/node-state",
					Key: "clusters/a/node-state/" + filepath.Base(ns.Path)}
				if ns.Upload == nil || *ns.Upload != want {
					t.Errorf("NodeState.Upload = %+v, want %+v", ns.Upload, want)
				}
			},
		},
		{
			name: "multipart upload", noState: true, etcdctl: "head -c 6291456 /dev/zero > \"$3\"",
			handler: func(context.CancelFunc) http.HandlerFunc { return acceptS3 },
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "")
			},
		},
		{
			name: "multipart part denied", noState: true, etcdctl: "head -c 6291456 /dev/zero > \"$3\"",
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("partNumber") {
						_, _ = io.Copy(io.Discard, r.Body)
						deny(w)
						return
					}
					acceptS3(w, r)
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "denied")
			},
		},
		{
			name: "upload denied", noState: true,
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { deny(w) }
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "denied")
				if r.NodeState != nil {
					t.Errorf("NodeState = %+v, want none: no bundle was asked for", r.NodeState)
				}
			},
		},
		{
			name: "upload refused", noState: true,
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) }
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "failed")
			},
		},
		{
			name: "upload timed out", noState: true, timeout: true,
			handler: func(expire context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					expire()
					<-r.Context().Done()
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "timeout")
			},
		},
		{
			name: "stopped during the upload",
			handler: func(cancel context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					cancel()
					<-r.Context().Done()
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "cancelled")
				if r.NodeState == nil || *r.NodeState != (etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateStopped}) {
					t.Errorf("NodeState = %+v, want stopped", r.NodeState)
				}
			},
		},
		{
			name: "deadline passed during the upload", timeout: true,
			handler: func(expire context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					expire()
					<-r.Context().Done()
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "timeout")
				want := etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateFailed, Condition: etcdsnap.NodeStateSaveFailed}
				if r.NodeState == nil || *r.NodeState != want {
					t.Errorf("NodeState = %+v, want %+v: a deadline is a failure, not a stop", r.NodeState, want)
				}
			},
		},
		{
			name: "bundle not saved", breakNS: true,
			check: func(t *testing.T, _, _ string, r etcdsnap.SaveResult) {
				want := etcdsnap.NodeStateResult{Result: etcdsnap.NodeStateFailed, Condition: etcdsnap.NodeStateSaveFailed}
				if r.Upload != nil || r.NodeState == nil || *r.NodeState != want {
					t.Errorf("Upload = %+v, NodeState = %+v; want no upload and %+v", r.Upload, r.NodeState, want)
				}
			},
		},
		{
			name: "bundle upload denied",
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "/node-state/") {
						_, _ = io.Copy(io.Discard, r.Body)
						deny(w)
						return
					}
					acceptS3(w, r)
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "")
				ns := r.NodeState
				if ns == nil || ns.Result != etcdsnap.NodeStateFailed || ns.Condition != etcdsnap.NodeStateUploadFailed ||
					ns.Path == "" || ns.Upload == nil || ns.Upload.Condition != "denied" {
					t.Errorf("NodeState = %+v, want the saved bundle whose upload was denied", ns)
				}
			},
		},
		{
			name: "prune warnings", retain: 1,
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						deny(w)
						return
					}
					acceptS3(w, r)
				}
			},
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				snapshotUpload(t, r, path, "", "")
				if r.PruneWarnings != 2 {
					t.Errorf("PruneWarnings = %d, want 2: the snapshot's and the bundle's S3 prunes", r.PruneWarnings)
				}
			},
		},
		{
			name: "etcd save failed", etcdctl: "exit 1",
			check: func(t *testing.T, _, path string, r etcdsnap.SaveResult) {
				if path != "" || r.Path != "" || r.Upload != nil || r.NodeState != nil {
					t.Errorf("path %q, Result = %+v; want no snapshot and nothing after it", path, r)
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			redirectEvidence(t)
			dir := t.TempDir()
			body := c.etcdctl
			if body == "" {
				body = "printf snapshot > \"$3\""
			}
			fakeEtcdctl(t, body)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if c.timeout {
				ut := &uploadTimeout{Context: context.Background(), done: make(chan struct{})}
				ctx, cancel = ut, ut.expire
				defer cancel()
			}
			opts := etcdsnap.SaveOptions{Dir: dir, Host: "cp1", Retain: c.retain}
			if c.handler != nil {
				opts.S3 = stubTarget(t, c.prefix, c.handler(cancel))
			}
			if !c.noState {
				ns, _ := nodeStateFixture(t)
				if c.breakNS {
					if err := os.RemoveAll(ns.Sources.PKIDir); err != nil {
						t.Fatal(err)
					}
				}
				opts.NodeState = ns
			}
			var res etcdsnap.SaveResult
			opts.Result = &res
			path, _ := etcdsnap.SaveContext(ctx, io.Discard, opts)
			if res.Dir != dir || res.Path != path {
				t.Errorf("Result.Dir, Path = %q, %q; want %q, %q", res.Dir, res.Path, dir, path)
			}
			c.check(t, dir, path, res)
		})
	}
}

// A save that cannot hash its snapshot keeps it and says so: an upload nobody
// has a digest for cannot be checked at a restore.
func TestSaveReportsASnapshotItCannotHash(t *testing.T) {
	fakeEtcdctl(t, "mkdir \"$3\"")
	var res etcdsnap.SaveResult
	path, err := etcdsnap.SaveContext(context.Background(), io.Discard, etcdsnap.SaveOptions{Dir: t.TempDir(), Host: "cp1", Result: &res})
	if path == "" || err == nil || !strings.Contains(err.Error(), "SHA-256") || res.SHA256 != "" {
		t.Errorf("path %q, err = %v, digest %q; want the path, an error naming the SHA-256 and no digest", path, err, res.SHA256)
	}
}

func TestFileSHA256StopsWithItsContext(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.db")
	if err := os.WriteFile(p, []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sum, err := etcdsnap.FileSHA256(ctx, p); !errors.Is(err, context.Canceled) || sum != "" {
		t.Errorf("FileSHA256 = %q, %v; want the cancellation and no digest", sum, err)
	}
}
