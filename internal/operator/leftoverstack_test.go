package operator

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ctrliq/stratum/internal/stackpath"
)

// captureLog sends the log to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// A newer build staged a stack directory this build does not stage, and the
// rollback left it. The record keeps every stack name, so the gate refuses
// every pass; the refusal names the directory and `rm -r`, not `stratum up`,
// which would change nothing. An importer's stack, listed in its index, is
// not named. Once the directory is gone the next pass applies.
func TestDesiredRefusalNamesALeftoverNewerStack(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	dir := r.dir
	if _, err := r.fakeCs.CoreV1().Nodes().Create(ctx, cpNode("cp1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dns := configMap("a", "kube-system")
	leftover := configMap("b", "kube-system")
	importer := configMap("c", "kube-system")
	in := ClusterInputs{DNSAddress: "10.43.0.10", ClusterDomain: "cluster.local"}

	writeManifest(t, filepath.Join(dir, "coredns", "coredns.yaml"), dns)
	writeManifest(t, filepath.Join(dir, "newstack", "newstack.yaml"), leftover)
	writeManifest(t, filepath.Join(dir, "addon", "addon.yaml"), importer)
	if err := os.WriteFile(filepath.Join(dir, stackpath.ImporterIndex), []byte(`["addon/addon.yaml"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	newer := StagedGeneration{PublicationID: "n1", Inputs: in, Stacks: []string{"addon", "coredns", "newstack"},
		Digest: DigestBundles(map[string][]byte{"coredns/coredns.yaml": []byte(dns), "newstack/newstack.yaml": []byte(leftover),
			"addon/addon.yaml": []byte(importer)})}
	pub, err := RecordStagedGeneration(ctx, r.fakeCs, newer, "")
	if err != nil {
		t.Fatal(err)
	}
	older := StagedGeneration{PublicationID: "n0", Inputs: in, Stacks: []string{"addon", "coredns"},
		Digest: DigestBundles(map[string][]byte{"coredns/coredns.yaml": []byte(dns), "addon/addon.yaml": []byte(importer)})}
	if _, err := RecordStagedGeneration(ctx, r.fakeCs, older, pub.ID); err != nil {
		t.Fatal(err)
	}

	buf := captureLog(t)
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	logs := buf.String()
	if len(r.patches) != 0 {
		t.Fatalf("patched %v with a leftover stack in the tree", r.patchNames())
	}
	for _, want := range []string{"does not match the recorded desired generation", "rm -r " + filepath.Join(dir, "newstack"), "every control plane"} {
		if !strings.Contains(logs, want) {
			t.Errorf("refusal log missing %q: %s", want, logs)
		}
	}
	for _, unwanted := range []string{"run `stratum up`", filepath.Join(dir, "addon"), filepath.Join(dir, "coredns")} {
		if strings.Contains(logs, unwanted) {
			t.Errorf("refusal log names %q: %s", unwanted, logs)
		}
	}

	if err := os.RemoveAll(filepath.Join(dir, "newstack")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	r.reset()
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	if strings.Contains(buf.String(), "does not match the recorded desired generation") || len(r.patches) == 0 {
		t.Errorf("still refused after removing the leftover (patches %v): %s", r.patchNames(), buf.String())
	}
}

// An importer index that cannot be read, or does not parse, may list the
// recorded stack that this build does not stage, so the refusal names no
// `rm -r` and says `stratum up`.
func TestDesiredRefusalWithAnUnreadableIndexSaysStratumUp(t *testing.T) {
	for _, index := range []string{"fifo", "oversized", "bad json"} {
		t.Run(index, func(t *testing.T) {
			ctx := context.Background()
			r := deployFixture(t)
			dir := r.dir
			indexPath := filepath.Join(dir, stackpath.ImporterIndex)
			switch index {
			case "fifo":
				if err := syscall.Mkfifo(indexPath, 0o600); err != nil {
					t.Skipf("mkfifo: %v", err)
				}
			case "oversized":
				pad := `["addon/addon.yaml","` + strings.Repeat("a", 1<<20) + `/x.yaml"]`
				if err := os.WriteFile(indexPath, []byte(pad), 0o644); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(indexPath, []byte(`["addon/addon.yaml"`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeManifest(t, filepath.Join(dir, "coredns", "coredns.yaml"), configMap("a", "kube-system"))
			writeManifest(t, filepath.Join(dir, "addon", "addon.yaml"), configMap("c", "kube-system"))
			if _, err := RecordDesiredGeneration(ctx, r.fakeCs, "sha256:not-the-staged-tree", "stratum up on cp2", []string{"addon", "coredns"}); err != nil {
				t.Fatal(err)
			}
			buf := captureLog(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("reconcile blocked on the index")
			}
			logs := buf.String()
			if !strings.Contains(logs, "run `stratum up` on this node") {
				t.Errorf("refusal log does not say `stratum up`: %s", logs)
			}
			if strings.Contains(logs, "rm -r") {
				t.Errorf("refusal log offers to remove a stack the index may list: %s", logs)
			}
		})
	}
}

// A mismatch inside a stack this build stages is the staging's to repair:
// the refusal still says `stratum up`, under its fixed wording.
func TestDesiredRefusalInABundledStackSaysStratumUp(t *testing.T) {
	ctx := context.Background()
	r := deployFixture(t)
	writeManifest(t, filepath.Join(r.dir, "coredns", "coredns.yaml"), configMap("a", "kube-system"))
	if _, err := RecordDesiredGeneration(ctx, r.fakeCs, "sha256:not-the-staged-tree", "stratum up on cp2", []string{"coredns"}); err != nil {
		t.Fatal(err)
	}
	buf := captureLog(t)
	r.reconcile(ctx, "10.0.0.1", "10.0.0.11")
	for _, want := range []string{"does not match the recorded desired generation", "run `stratum up` on this node"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("refusal log missing %q: %s", want, buf.String())
		}
	}
	if strings.Contains(buf.String(), "rm -r") {
		t.Errorf("refusal log offers to remove a bundled stack: %s", buf.String())
	}
}

// The importer index lists files; each entry's first path part is its stack.
func TestImporterStacksFromTheIndex(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stackpath.ImporterIndex), []byte(`["stack/file.yaml","other/a.yml"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := importerStacks(context.Background(), dir)
	if !ok || !got["stack"] || !got["other"] || len(got) != 2 {
		t.Errorf("importerStacks = %v, %v; want stack and other", got, ok)
	}
	if got, ok := importerStacks(context.Background(), t.TempDir()); !ok || len(got) != 0 {
		t.Errorf("importerStacks with no index = %v, %v; want none", got, ok)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, d := range map[string]string{"index": dir, "no index": t.TempDir()} {
		if got, ok := importerStacks(canceled, d); ok {
			t.Errorf("importerStacks with a canceled context and %s = %v, want not read", name, got)
		}
	}
}

// An index that is a FIFO, or over 1 MiB, is not read, and a FIFO does not
// block the pass.
func TestImporterStacksRefusesAFIFOOrAnOversizedIndex(t *testing.T) {
	fifo := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(fifo, stackpath.ImporterIndex), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	big := t.TempDir()
	pad := `["stack/file.yaml","` + strings.Repeat("a", 1<<20) + `/x.yaml"]`
	if err := os.WriteFile(filepath.Join(big, stackpath.ImporterIndex), []byte(pad), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"fifo": fifo, "oversized": big} {
		done := make(chan bool, 1)
		go func() {
			_, ok := importerStacks(context.Background(), dir)
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Errorf("%s index: importerStacks read it", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s index: importerStacks blocked", name)
		}
	}
}
