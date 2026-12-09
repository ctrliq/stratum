package objstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func uploadAgainst(t *testing.T, ctx context.Context, h http.HandlerFunc) error {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p := filepath.Join(t.TempDir(), "x.db")
	if err := os.WriteFile(p, []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	return targetAt(srv.URL).Upload(ctx, p, "x.db")
}

func TestConditionClassifiesUploadErrors(t *testing.T) {
	ok := func(w http.ResponseWriter, r *http.Request) { w.Header().Set("ETag", `"x"`) }
	if c := Condition(uploadAgainst(t, context.Background(), ok)); c != "" {
		t.Errorf("Condition of a successful upload = %q, want empty", c)
	}

	denied := func(w http.ResponseWriter, r *http.Request) { denyList(w) }
	if c := Condition(uploadAgainst(t, context.Background(), denied)); c != "denied" {
		t.Errorf("Condition of a 403 upload = %q, want denied", c)
	}

	broken := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	if c := Condition(uploadAgainst(t, context.Background(), broken)); c != "failed" {
		t.Errorf("Condition of a 400 upload = %q, want failed", c)
	}

	release := make(chan struct{})
	defer close(release)
	hang := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if c := Condition(uploadAgainst(t, ctx, hang)); c != "timeout" {
		t.Errorf("Condition of an upload past its deadline = %q, want timeout", c)
	}

	stopped, stop := context.WithCancel(context.Background())
	stop()
	if c := Condition(uploadAgainst(t, stopped, ok)); c != "cancelled" {
		t.Errorf("Condition of a cancelled upload = %q, want cancelled", c)
	}
}

func TestListEndKeepsItsClassification(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want ListEnd
	}{
		{nil, ListEndedComplete},
		{context.Canceled, ListEndedCancelled},
		{context.DeadlineExceeded, ListEndedTimeout},
		{os.ErrDeadlineExceeded, ListEndedTimeout},
		{errors.New("boom"), ListEndedFailed},
	} {
		if got := listEnd(tc.err); got != tc.want {
			t.Errorf("listEnd(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
