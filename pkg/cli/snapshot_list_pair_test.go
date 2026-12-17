package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/backupevidence"
	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/objstore"
)

// The JSON list holds .db snapshots only; the text table also lists bundles and every S3 object.
func TestSnapshotListTextAndJSONOverOneStore(t *testing.T) {
	dir := useSnapshotDir(t)
	stamp := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	snap := etcdsnap.ScheduledName("cp1", "20260304-050607")
	bundle := etcdsnap.NodeStateName("cp1", "20260304-050607")
	for _, p := range []string{
		filepath.Join(dir, snap),
		filepath.Join(dir, "stray.txt"),
		filepath.Join(dir, etcdsnap.NodeStateDir, bundle),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	listed := map[string][]string{
		"":            {snap, "other-cp2.db", "notes.txt"},
		"node-state/": {"node-state/" + bundle},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
		for _, k := range listed[r.URL.Query().Get("prefix")] {
			fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>1</Size><LastModified>2026-03-04T05:06:07.000Z</LastModified></Contents>`, k)
		}
		fmt.Fprint(w, `</ListBucketResult>`)
	}))
	t.Cleanup(srv.Close)
	target := objstore.Target{Endpoint: srv.URL, Bucket: "b", AccessKey: "k", SecretKey: "s", PathStyle: true}
	loadSnapshotConfig = func() (etcdsnap.Config, error) { return etcdsnap.Config{Retain: 5, Dir: dir, S3: target}, nil }
	useBackupEvidenceRead(t, func(ctx context.Context, _ backupevidence.EvidenceOptions) backupevidence.EvidenceResult {
		local := backupevidence.Local(ctx, backupevidence.LocalOptions{Dir: dir, Node: "cp1"})
		remote := backupevidence.Remote(ctx, backupevidence.RemoteOptions{Target: &target})
		return backupevidence.EvidenceResult{Node: "cp1", Local: local, Remote: remote, Backups: backupevidence.Union(local, remote)}
	})

	text, err := runSnapshotList(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	var textRows, wantRows []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n")[1:] {
		f := strings.Fields(line)
		row := f[1] + " " + f[0] + " " + f[3] + " " + f[4]
		textRows = append(textRows, row)
		if strings.HasSuffix(f[0], ".db") && !strings.HasPrefix(f[0], etcdsnap.NodeStateDir+"/") {
			wantRows = append(wantRows, row)
		}
	}
	for _, must := range []string{"local node-state/" + bundle, "s3 node-state/" + bundle, "s3 notes.txt"} {
		if !slices.ContainsFunc(textRows, func(r string) bool { return strings.HasPrefix(r, must+" ") }) {
			t.Fatalf("the text table lacks %q, so the pair proves nothing: %q", must, textRows)
		}
	}

	out, err := runSnapshotList(t, nil, "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var doc snapshotListJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	var jsonRows []string
	for _, a := range append(doc.Local.Artifacts, doc.Remote.Copies...) {
		where := map[string]string{"local": "local", "remote": "s3"}[a.Location]
		created, err := time.Parse(time.RFC3339, a.Created)
		if err != nil {
			t.Fatal(err)
		}
		jsonRows = append(jsonRows, where+" "+a.ID+" "+created.UTC().Format("2006-01-02 15:04"))
	}
	slices.Sort(jsonRows)
	slices.Sort(wantRows)
	if !slices.Equal(jsonRows, wantRows) {
		t.Errorf("JSON rows = %q, want the text rows less bundles and non-.db objects, equal to the minute: %q", jsonRows, wantRows)
	}
}
