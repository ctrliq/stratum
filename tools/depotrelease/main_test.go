package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

func testAssets(t *testing.T, arches ...string) string {
	t.Helper()
	directory := t.TempDir()
	for _, arch := range arches {
		digest := sha256.Sum256([]byte("binary-" + arch))
		files := map[string]string{
			"stratum-linux-" + arch:                    "binary-" + arch,
			"stratum-linux-" + arch + ".sig":           "signature-" + arch,
			"stratum-linux-" + arch + ".pem":           "certificate-" + arch,
			"stratum-linux-" + arch + ".spdx.json":     `{"spdxVersion":"SPDX-2.3"}`,
			"stratum-linux-" + arch + ".spdx.json.sig": "sbom-signature-" + arch,
			"stratum-linux-" + arch + ".spdx.json.pem": "sbom-certificate-" + arch,
			"build-info-" + arch + ".json":             fmt.Sprintf(`{"target":{"os":"linux","arch":%q},"source":{"commit":"0123456789012345678901234567890123456789"},"components":{"kubernetes":{"version":"1.37.1"}},"artifacts":{"stratum":{"size":%d,"sha256":%q}}}`, arch, len("binary-"+arch), hex.EncodeToString(digest[:])),
		}
		for name, contents := range files {
			if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return directory
}

func TestManifestDescribesActualBytes(t *testing.T) {
	directory := testAssets(t, "amd64", "arm64")
	release, err := buildManifest(directory, "v1.37.1-stratum.0", "stable", []string{"amd64", "arm64"}, time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if release.ProductKey != "stratum" || release.RepositoryID != "stratum-binaries" || release.DefinitionID != "stratum-binaries" || release.DefinitionRevision != 1 || release.ReleaseAttributes["releaseLine"] != "1.37" {
		t.Fatalf("incorrect contract binding: %+v", release)
	}
	if _, err := manifestBytes(release); err != nil {
		t.Fatal(err)
	}
	for _, record := range manifestFiles(release) {
		contents, err := os.ReadFile(localFile(directory, record))
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(contents)
		if record.Size != int64(len(contents)) || record.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("incorrect metadata for %s", record.Path)
		}
	}
}

func TestDevManifestDoesNotClaimSignatures(t *testing.T) {
	directory := testAssets(t, "arm64")
	for _, suffix := range []string{".sig", ".pem", ".spdx.json"} {
		if err := os.Remove(filepath.Join(directory, "stratum-linux-arm64"+suffix)); err != nil {
			t.Fatal(err)
		}
	}
	release, err := buildManifest(directory, "dev-main-20261008-abcdef0", "dev", []string{"arm64"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(release.Variants) != 1 || release.Variants[0].Signature != nil || release.Variants[0].Certificate != nil || release.Variants[0].SBOM != nil {
		t.Fatal("dev manifest claims release signing guarantees")
	}
}

func TestManifestRejectsInvalidInputs(t *testing.T) {
	for _, releaseID := range []string{"", "../other", "release/path", "constructor"} {
		if _, err := buildManifest(testAssets(t, "amd64"), releaseID, "dev", []string{"amd64"}, time.Now()); err == nil {
			t.Fatalf("accepted unsafe release ID %q", releaseID)
		}
	}
	for _, arches := range [][]string{nil, {"amd64", "amd64"}, {"s390x"}} {
		if _, err := buildManifest(testAssets(t, "amd64"), "dev-test", "dev", arches, time.Now()); err == nil {
			t.Fatalf("accepted invalid architectures %v", arches)
		}
	}
	directory := testAssets(t, "amd64", "arm64")
	if err := os.WriteFile(filepath.Join(directory, "build-info-arm64.json"), []byte(`{"target":{"os":"linux","arch":"arm64"},"components":{"kubernetes":{"version":"1.36.4"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildManifest(directory, "dev-test", "dev", []string{"amd64", "arm64"}, time.Now()); err == nil {
		t.Fatal("accepted mixed Kubernetes minor releases")
	}
}

func TestDryRunAndDestinationBinding(t *testing.T) {
	directory := testAssets(t, "amd64")
	const commit = "0123456789012345678901234567890123456789"
	if err := run(directory, "dev-test", "dev", []string{"amd64"}, "dev", commit, false); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
	if err != nil || !bytes.Contains(body, []byte(`"schemaVersion": 1`)) {
		t.Fatalf("dry run did not produce a contract manifest: %v", err)
	}
	// Authentic sums, so only the destination rules can reject what follows.
	testReleaseChecksums(t, directory)
	for _, destination := range []struct{ release, channel, environment, source string }{
		{"dev-test", "dev", "prod", commit},
		{"dev-test", "rc", "dev", commit},
		{"dev-test", "stable", "prod", commit},
		{"dev-test", "dev", "dev", strings.Repeat("f", 40)},
	} {
		if err := run(directory, destination.release, destination.channel, []string{"amd64"}, destination.environment, destination.source, false); err == nil {
			t.Fatalf("accepted invalid destination/source %+v", destination)
		}
	}
}

func TestManifestRejectsAlteredBinary(t *testing.T) {
	directory := testAssets(t, "amd64")
	if err := os.WriteFile(filepath.Join(directory, "stratum-linux-amd64"), []byte("altered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildManifest(directory, "dev-test", "dev", []string{"amd64"}, time.Now()); err == nil {
		t.Fatal("accepted binary inconsistent with build-info")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPublicationUsesConfiguredHostname(t *testing.T) {
	for _, environment := range []string{"dev", "prod"} {
		t.Run(environment, func(t *testing.T) {
			t.Setenv("DEPOT_USERNAME", "test-publisher")
			t.Setenv("DEPOT_TOKEN", "test-token")
			wantHost := environment + ".mirror.example.invalid"
			t.Setenv("DEPOT_HOSTNAME", wantHost)
			stopped := errors.New("stop before publication")
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			requested := false
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requested = true
				if req.URL.Scheme != "https" || req.URL.Host != wantHost {
					t.Errorf("publication destination = %s; want https://%s", req.URL, wantHost)
				}
				return nil, stopped
			})
			directory := testAssets(t, "amd64")
			testReleaseChecksums(t, directory)
			err := run(directory, "v1.37.1-stratum.0", "stable", []string{"amd64"}, environment, "0123456789012345678901234567890123456789", true)
			if !requested || !errors.Is(err, stopped) {
				t.Fatalf("publication did not reach the configured hostname: %v", err)
			}
		})
	}
}

func TestPublicationRejectsInvalidHostname(t *testing.T) {
	for _, hostname := range []string{
		"", "http://mirror.example.invalid", "https://mirror.example.invalid",
		"//mirror.example.invalid", "mirror.example.invalid/", "mirror.example.invalid/path",
		"user@mirror.example.invalid", "mirror.example.invalid?x=1", "mirror.example.invalid#x",
		" mirror.example.invalid", "mirror.example.invalid\n", ":8443",
	} {
		t.Run(hostname, func(t *testing.T) {
			t.Setenv("DEPOT_USERNAME", "test-publisher")
			t.Setenv("DEPOT_TOKEN", "test-token")
			t.Setenv("DEPOT_HOSTNAME", hostname)
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("invalid hostname caused a publication request")
				return nil, errors.New("unexpected publication request")
			})
			err := run(testAssets(t, "amd64"), "dev-test", "dev", []string{"amd64"}, "dev", "0123456789012345678901234567890123456789", true)
			if err == nil || !strings.Contains(err.Error(), "DEPOT_HOSTNAME") {
				t.Fatalf("invalid hostname was not rejected: %v", err)
			}
		})
	}
}

func TestPublicationRequiresSecretCredentials(t *testing.T) {
	for _, missing := range []string{"DEPOT_USERNAME", "DEPOT_TOKEN"} {
		t.Run(missing, func(t *testing.T) {
			t.Setenv("DEPOT_USERNAME", "test-publisher")
			t.Setenv("DEPOT_TOKEN", "test-token")
			t.Setenv("DEPOT_HOSTNAME", "mirror.example.invalid")
			t.Setenv(missing, "")
			err := run(testAssets(t, "amd64"), "dev-test", "dev", []string{"amd64"}, "dev", "0123456789012345678901234567890123456789", true)
			if err == nil || !strings.Contains(err.Error(), "DEPOT_USERNAME and DEPOT_TOKEN are required") {
				t.Fatalf("accepted missing %s: %v", missing, err)
			}
		})
	}
}

func testReleaseChecksums(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, entry := range entries {
		if entry.Name() == "sha256sums.txt" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(body)
		lines = append(lines, hex.EncodeToString(digest[:])+"  "+entry.Name())
	}
	sort.Strings(lines)
	if err := os.WriteFile(filepath.Join(directory, "sha256sums.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseChecksumsAuthenticateAllDownloadedAssets(t *testing.T) {
	directory := testAssets(t, "amd64", "arm64")
	testReleaseChecksums(t, directory)
	if err := verifyReleaseChecksums(directory); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"build-info-amd64.json", "stratum-linux-arm64", "stratum-linux-amd64.pem", "stratum-linux-arm64.spdx.json"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(directory, name)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(append([]byte(nil), original...), '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := verifyReleaseChecksums(directory); err == nil {
				t.Fatalf("accepted modified %s", name)
			}
			if err := os.WriteFile(path, original, 0o644); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSignedReleaseAcceptsCoveredAssets(t *testing.T) {
	for _, environment := range []string{"prod", "dev"} {
		for _, channel := range []string{"stable", "rc"} {
			t.Run(environment+"/"+channel, func(t *testing.T) {
				directory := testAssets(t, "amd64", "arm64")
				testReleaseChecksums(t, directory)
				for attempt := 0; attempt < 2; attempt++ {
					if err := run(directory, "v1.37.1-stratum.0", channel, []string{"amd64", "arm64"}, environment, "0123456789012345678901234567890123456789", false); err != nil {
						t.Fatal(err)
					}
				}
				body, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
				if err != nil || !bytes.Contains(body, []byte(`"releaseLine": "1.37"`)) {
					t.Fatalf("covered %s assets did not generate a manifest: %v", environment, err)
				}
			})
		}
	}
}

func TestSignedReleaseRejectsUnauthenticatedBuildInfoBeforeManifestGeneration(t *testing.T) {
	for _, destination := range []struct{ environment, channel string }{{"prod", "stable"}, {"dev", "rc"}} {
		for _, failure := range []string{"tampered", "unlisted", "missing-index", "duplicate", "malformed"} {
			t.Run(destination.environment+"/"+destination.channel+"/"+failure, func(t *testing.T) {
				directory := testAssets(t, "amd64")
				testReleaseChecksums(t, directory)
				indexPath := filepath.Join(directory, "sha256sums.txt")
				index, err := os.ReadFile(indexPath)
				if err != nil {
					t.Fatal(err)
				}
				switch failure {
				case "tampered":
					infoPath := filepath.Join(directory, "build-info-amd64.json")
					info, err := os.ReadFile(infoPath)
					if err != nil {
						t.Fatal(err)
					}
					info = bytes.ReplaceAll(info, []byte("1.37.1"), []byte("1.36.4"))
					err = os.WriteFile(infoPath, info, 0o644)
				case "unlisted":
					var lines []string
					for _, line := range strings.Split(string(index), "\n") {
						if line != "" && !strings.HasSuffix(line, "  build-info-amd64.json") {
							lines = append(lines, line)
						}
					}
					err = os.WriteFile(indexPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
				case "missing-index":
					err = os.Remove(indexPath)
				case "duplicate":
					err = os.WriteFile(indexPath, append(index, index...), 0o644)
				case "malformed":
					err = os.WriteFile(indexPath, []byte("not-a-digest  build-info-amd64.json\n"), 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := run(directory, "v1.37.1-stratum.0", destination.channel, []string{"amd64"}, destination.environment, "0123456789012345678901234567890123456789", false); err == nil {
					t.Fatalf("accepted %s build info for %+v", failure, destination)
				}
				for _, name := range []string{"manifest.json", "stratum-linux-amd64.sha256"} {
					if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
						t.Fatalf("generated %s before authenticating metadata", name)
					}
				}
			})
		}
	}
}

func TestPublicationIsCreateOnlyManifestLastAndRetrySafe(t *testing.T) {
	directory := testAssets(t, "amd64", "arm64")
	release, err := buildManifest(directory, "dev-test", "dev", []string{"amd64", "arm64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string][]byte{}
	var created []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			t.Error("publisher did not use the scoped account")
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			if contents, exists := stored[key]; exists {
				writer.Write(contents)
			} else {
				writer.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			t.Errorf("unexpected write %s %s", req.Method, req.URL)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		digest := sha256.Sum256(contents)
		if req.ContentLength != int64(len(contents)) || req.Header.Get("X-Sha256") != hex.EncodeToString(digest[:]) {
			t.Error("upload was not bound to its exact size and SHA256")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		created = append(created, key)
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	files := manifestFiles(release)
	if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
		t.Fatal(err)
	}
	manifestPath := "releases/dev-test/manifest.json"
	if len(created) != len(files)+1 || created[len(created)-1] != manifestPath {
		t.Fatalf("manifest was not the final write: %v", created)
	}
	original := append([]byte(nil), stored[manifestPath]...)
	release.PublishedAt = time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
		t.Fatal(err)
	}
	if len(created) != len(files)+1 || !bytes.Equal(original, stored[manifestPath]) {
		t.Fatal("exact retry rewrote immutable content")
	}
	missing := stored[files[0].Path]
	delete(stored, files[0].Path)
	if err := publisher.publish(context.Background(), directory, &release, files); err == nil {
		t.Fatal("completed release with missing artifact was repaired silently")
	}
	if len(created) != len(files)+1 {
		t.Fatal("incomplete completed release caused writes")
	}
	stored[files[0].Path] = missing
	release.Channel = "rc"
	if err := publisher.publish(context.Background(), directory, &release, files); err == nil {
		t.Fatal("accepted conflicting manifest")
	}
	if len(created) != len(files)+1 {
		t.Fatal("conflicting manifest caused writes")
	}
}

// The admin tier's v4 upload writes S3 directly while /dlv2 reads an
// S3-Files mount, so a readback immediately after publication can 404
// until the mount imports the object (50-120+ seconds in production,
// handler_v4_upload.go). The publisher must poll through that window
// instead of failing the release.
func TestPublicationReadbackWaitsForS3FilesMountConvergence(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-converge", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 2*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	// The S3-Files mount is deterministic here: NOTHING is visible until
	// every artifact has been POSTed (the manifest is written after the
	// file readbacks, so it is excluded from the gate). A publisher that
	// serialised artifact uploads behind convergence waits would block
	// forever -- the second upload would never happen while the first
	// artifact's readback waited for a visibility the gate withholds
	// until all uploads arrive. A publisher that defers readbacks
	// uploads everything, then converges in one window and succeeds.
	files := manifestFiles(release)
	stored := map[string][]byte{}
	artifactUploads := 0
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			if artifactUploads < len(files) {
				// The mount has not imported the batch yet.
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			if contents, exists := stored[key]; exists {
				writer.Write(contents)
				return
			}
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		if !strings.HasSuffix(key, "/manifest.json") {
			artifactUploads++
		}
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
		t.Fatalf("publication failed while the mount was still converging: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if artifactUploads != len(files) {
		t.Fatalf("artifact uploads: got %d, want %d", artifactUploads, len(files))
	}
}

// A publish run that uploaded the manifest but exited before the S3-Files
// mount showed it leaves the next retry (inside the convergence window)
// unable to see it: the manifest lookup 404s, a fresh PublishedAt is
// minted, and the manifest upload then 409s against the stored object. The
// publisher must reconcile -- adopt the stored manifest's PublishedAt when
// it is the same release, not fail on the timestamp-only digest difference.
func TestRetriedPublishWithinConvergenceWindowAdoptsStoredManifest(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-interrupted", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 2*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	// The manifest a previous attempt uploaded moments ago -- not yet
	// /dlv2-visible (uploadedAt = now), while its artifacts are.
	previous := release
	previous.PublishedAt = time.Now().Add(-30 * time.Second).UTC().Format(time.RFC3339)
	storedManifest, err := manifestBytes(previous)
	if err != nil {
		t.Fatal(err)
	}
	const mountImportLag = 60 * time.Millisecond
	stored := map[string][]byte{}
	uploadedAt := map[string]time.Time{}
	var mu sync.Mutex
	for _, record := range manifestFiles(release) {
		contents, err := os.ReadFile(localFile(directory, record))
		if err != nil {
			t.Fatal(err)
		}
		stored[record.Path] = contents
		uploadedAt[record.Path] = time.Now().Add(-time.Minute)
	}
	manifestPath := "releases/dev-interrupted/manifest.json"
	stored[manifestPath] = storedManifest
	uploadedAt[manifestPath] = time.Now()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			uploaded, exists := stored[key]
			if !exists || time.Since(uploadedAt[key]) < mountImportLag {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writer.Write(uploaded)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		uploadedAt[key] = time.Now()
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	files := manifestFiles(release)
	if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
		t.Fatalf("retry inside the convergence window did not adopt the stored manifest: %v", err)
	}
	if release.PublishedAt != previous.PublishedAt {
		t.Fatalf("stored manifest's PublishedAt was not adopted: got %s, want %s", release.PublishedAt, previous.PublishedAt)
	}
}

// slowClient wraps a test server's client with a per-request delay, to
// stretch a publish's phases across a simulated S3-Files import window.
func slowClient(server *httptest.Server, delay time.Duration) *http.Client {
	inner := server.Client()
	return &http.Client{
		Timeout:   inner.Timeout,
		Transport: delayTransport{base: inner.Transport, delay: delay},
	}
}

type delayTransport struct {
	base  http.RoundTripper
	delay time.Duration
}

func (t delayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	time.Sleep(t.delay)
	return t.base.RoundTrip(req)
}

// Narrower race than the interrupted-retry test: the stored manifest
// becomes /dlv2-visible AFTER the lookup 404'd but BEFORE the manifest
// upload runs. A digest-checking preflight on the manifest POST would
// see the stored bytes, reject the freshly minted PublishedAt as an
// immutable-content conflict, and fail the retry before the 409 could
// trigger reconciliation -- so the manifest upload skips the preflight
// and lets the create-only POST (S3 is the truth) drive reconciliation.
func TestManifestBecomingVisibleMidPublishIsReconciled(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-midvisible", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 2*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	previous := release
	previous.PublishedAt = time.Now().Add(-30 * time.Second).UTC().Format(time.RFC3339)
	storedManifest, err := manifestBytes(previous)
	if err != nil {
		t.Fatal(err)
	}
	const mountImportLag = 60 * time.Millisecond
	stored := map[string][]byte{}
	uploadedAt := map[string]time.Time{}
	var mu sync.Mutex
	// Artifacts: stored and already visible -- but each request is
	// slowed so the manifest's import window expires mid-publish (the
	// manifest becomes visible before the manifest upload runs).
	for _, record := range manifestFiles(release) {
		contents, err := os.ReadFile(localFile(directory, record))
		if err != nil {
			t.Fatal(err)
		}
		stored[record.Path] = contents
		uploadedAt[record.Path] = time.Now().Add(-time.Minute)
	}
	manifestPath := "releases/dev-midvisible/manifest.json"
	stored[manifestPath] = storedManifest
	uploadedAt[manifestPath] = time.Now().Add(-40 * time.Millisecond) // visible ~20ms in, mid-artifact-phase

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			uploaded, exists := stored[key]
			if !exists || time.Since(uploadedAt[key]) < mountImportLag {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writer.Write(uploaded)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		uploadedAt[key] = time.Now()
	}))
	defer server.Close()
	// Slow every request just enough that the artifact phase outlasts
	// the manifest's import window (visible at ~20ms) before the
	// manifest upload runs.
	publisher := depotPublisher{client: slowClient(server, 8*time.Millisecond), origin: server.URL, username: "test-publisher", token: "test-token"}
	files := manifestFiles(release)
	if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
		t.Fatalf("retry whose stored manifest became visible mid-publish was not reconciled: %v", err)
	}
	if release.PublishedAt != previous.PublishedAt {
		t.Fatalf("stored manifest's PublishedAt was not adopted: got %s, want %s", release.PublishedAt, previous.PublishedAt)
	}
}

// The convergence budget bounds waiting for visibility, not reading the
// artifact back: a visible 200 whose body transfers slower than the
// budget (a gigabyte-scale archive part on a slow mount) must still
// verify under the client's transfer timeout, not be killed mid-copy.
func TestConvergenceBudgetDoesNotBoundTheBodyTransfer(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-slowbody", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 10*time.Millisecond, 100*time.Millisecond
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	const dripPause = 20 * time.Millisecond // ~9 pauses => transfer ~180ms > 100ms budget
	stored := map[string][]byte{}
	uploaded := map[string]bool{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
		isUploaded := uploaded[key]
		body, hasBody := stored[key]
		mu.Unlock()
		if req.Method == http.MethodGet && isUploaded && hasBody {
			// Visible immediately, but drip the body slower than the
			// convergence budget.
			chunks := 10
			chunk := len(body) / chunks
			if chunk == 0 {
				chunk = 1
			}
			for i := 0; i < len(body); i += chunk {
				end := i + chunk
				if end > len(body) {
					end = len(body)
				}
				writer.Write(body[i:end])
				if flusher, ok := writer.(http.Flusher); ok {
					flusher.Flush()
				}
				time.Sleep(dripPause)
			}
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			if body, exists := stored[key]; exists {
				writer.Write(body)
			} else {
				writer.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadKey := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[uploadKey]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[uploadKey] = body
		uploaded[uploadKey] = true
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	started := time.Now()
	if err := publisher.publish(context.Background(), directory, &release, manifestFiles(release)); err != nil {
		t.Fatalf("readback of a visible artifact transferring slower than the convergence budget was failed: %v", err)
	}
	if elapsed := time.Since(started); elapsed < 8*dripPause {
		t.Fatalf("test did not exercise a transfer slower than the budget: publish took only %s", elapsed)
	}
}

// An exact retry of a fully published release (manifest visible and
// byte-validated by the lookup, every artifact verified) must not POST
// anything: the retry succeeds against a write tier that is entirely
// unavailable (503 on every upload), because a completed release has
// no admin-tier dependency left.
func TestCompletedReleaseRetryNeedsNoWrites(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-done", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	release.PublishedAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	storedManifest, err := manifestBytes(release)
	if err != nil {
		t.Fatal(err)
	}

	stored := map[string][]byte{}
	var mu sync.Mutex
	for _, record := range manifestFiles(release) {
		contents, err := os.ReadFile(localFile(directory, record))
		if err != nil {
			t.Fatal(err)
		}
		stored[record.Path] = contents
	}
	manifestPath := "releases/dev-done/manifest.json"
	stored[manifestPath] = storedManifest
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			if contents, exists := stored[key]; exists {
				writer.Write(contents)
			} else {
				writer.WriteHeader(http.StatusNotFound)
			}
			return
		}
		// The write tier is down: every upload 503s.
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	if err := publisher.publish(context.Background(), directory, &release, manifestFiles(release)); err != nil {
		t.Fatalf("retry of a completed release failed although nothing needed writing: %v", err)
	}
}

// A readback whose HEADERS arrive in time but whose BODY transfer
// exceeds the client's own timeout is a transfer failure, not a
// convergence failure: the error must carry the Client.Timeout cause
// (operators diagnose transfer failures from it), never the
// "did not become visible" convergence message for an artifact that
// IS visible.
func TestBodyTransferTimeoutIsNotAMisreportedConvergenceFailure(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-slowtransfer", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 5*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	const transferStall = 2 * time.Second
	stored := map[string][]byte{}
	gets := map[string]int{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
		count := gets[key]
		gets[key] = count + 1
		contents, exists := stored[key]
		mu.Unlock()
		if req.Method == http.MethodGet && exists {
			if count <= 1 {
				// Preflight and probe: headers AND body arrive in time.
				writer.Write(contents)
				return
			}
			// The digest readback: headers 200 immediately, then the
			// body stalls past the client's transfer timeout.
			writer.WriteHeader(http.StatusOK)
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(transferStall)
			writer.Write(contents)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadKey := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[uploadKey]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[uploadKey] = body
	}))
	defer server.Close()
	// The client's transfer timeout is far below the stall and far
	// below the 3s convergence budget, so the budget can be blamed only
	// by misclassification.
	client := server.Client()
	client.Timeout = 150 * time.Millisecond
	publisher := depotPublisher{client: client, origin: server.URL, username: "test-publisher", token: "test-token"}
	err = publisher.publish(context.Background(), directory, &release, manifestFiles(release))
	if err == nil {
		t.Fatal("a readback exceeding the transfer timeout was reported as a success")
	}
	if strings.Contains(err.Error(), "did not become visible on /dlv2") {
		t.Fatalf("a transfer timeout was misreported as a convergence failure: %v", err)
	}
	if !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("the transfer failure's Client.Timeout cause was lost: %v", err)
	}
}

// A readback whose response HEADERS stall past the convergence budget
// must be killed by the budget -- the publish fails on schedule, it
// never waits out the 20-minute client timeout. The visibility probe
// succeeds (200); the subsequent digest GET hangs before writing
// anything. Copilot regression case.
func TestStalledReadbackHeadersAreBoundedByTheConvergenceBudget(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-stallhdr", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 10*time.Millisecond, 150*time.Millisecond
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	const stall = 2 * time.Second // >> the 150ms budget; a header-stalled response
	stored := map[string][]byte{}
	gets := map[string]int{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
		count := gets[key]
		gets[key] = count + 1
		contents, exists := stored[key]
		mu.Unlock()
		if req.Method == http.MethodGet && exists {
			// GET sequence per artifact: preflight (pre-upload, 404 via
			// the not-exists branch), visibility probe, digest readback.
			// The probe answers promptly; the DIGEST readback (count>=2)
			// stalls before writing a single header byte.
			if count <= 1 {
				writer.Write(contents)
				return
			}
			time.Sleep(stall)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadKey := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[uploadKey]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[uploadKey] = body
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	started := time.Now()
	err = publisher.publish(context.Background(), directory, &release, manifestFiles(release))
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("stalled readback headers were not reported as a failure")
	}
	if !strings.Contains(err.Error(), "did not become visible on /dlv2 within") {
		t.Fatalf("stalled readback did not fail as a convergence-budget error: %v", err)
	}
	if elapsed >= stall {
		t.Fatalf("convergence budget did not bound the stalled readback headers: publish took %s (stall is %s, budget 150ms)", elapsed, stall)
	}
}

// A retry of an interrupted publish (manifest missing, artifacts already
// stored and visible) must not repeat the full readback of artifacts the
// preflight already verified: create's verify IS the readback, so
// enqueuing verified artifacts into the deferred poll would download and
// hash every gigabyte-scale artifact a second time.
func TestRetryDoesNotRepeatVerifiedReadbacks(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-redigest", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 2*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	// Artifacts stored and visible; manifest absent (interrupted before
	// the manifest write) so the retry path is taken.
	stored := map[string][]byte{}
	uploadedAt := map[string]time.Time{}
	gets := map[string]int{}
	var mu sync.Mutex
	for _, record := range manifestFiles(release) {
		contents, err := os.ReadFile(localFile(directory, record))
		if err != nil {
			t.Fatal(err)
		}
		stored[record.Path] = contents
		uploadedAt[record.Path] = time.Now().Add(-time.Minute)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			gets[key]++
			if contents, exists := stored[key]; exists {
				writer.Write(contents)
			} else {
				writer.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		uploadedAt[key] = time.Now()
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	if err := publisher.publish(context.Background(), directory, &release, manifestFiles(release)); err != nil {
		t.Fatalf("retry publish failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, record := range manifestFiles(release) {
		if gets[record.Path] != 1 {
			t.Fatalf("artifact %s was read back %d times (want exactly 1: the create preflight)", record.Path, gets[record.Path])
		}
	}
}

// Reads (/dlv2 GETs: manifest lookup, visibility probe, digest readback,
// preflight verify) go to the CDN read tier; writes (v4 upload POSTs) go
// to the admin tier. Two fake servers prove the split: the read server
// must see every GET and the write server every POST -- any read landing
// on the write tier (or write on the read tier) fails the test.
func TestReadsUseTheCDNTierWhileWritesUseTheAdminTier(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-tiersplit", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 2*time.Millisecond, 3*time.Second
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	stored := map[string][]byte{}
	uploadedAt := map[string]time.Time{}
	var mu sync.Mutex
	readTier := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Method != http.MethodGet {
			t.Errorf("write-tier request landed on the read tier: %s %s", req.Method, req.URL.Path)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
		uploaded, exists := stored[key]
		if !exists || time.Since(uploadedAt[key]) < 40*time.Millisecond {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writer.Write(uploaded)
	}))
	defer readTier.Close()
	writeTier := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Method == http.MethodGet {
			t.Errorf("read-tier request landed on the write tier: %s %s", req.Method, req.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		uploadedAt[key] = time.Now()
	}))
	defer writeTier.Close()
	publisher := depotPublisher{client: readTier.Client(), origin: writeTier.URL, readOrigin: readTier.URL, username: "test-publisher", token: "test-token"}
	if err := publisher.publish(context.Background(), directory, &release, manifestFiles(release)); err != nil {
		t.Fatalf("tier-split publication failed: %v", err)
	}
}

// A visibility probe that returns 200 followed by a digest readback that
// 404s (the mount flapped, or the probe raced ahead of the import) is
// NOT a verified publication: the poll must keep going and ultimately
// fail within the budget -- never report success for an unverified
// artifact.
func TestProbeVisibleButReadbackMissingFailsPublication(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-flap", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 5*time.Millisecond, 150*time.Millisecond
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	stored := map[string][]byte{}
	getCount := map[string]int{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
			getCount[key]++
			// The first GET after upload serves 200 (the probe
			// succeeds); every later GET 404s (the readback and all
			// further probes see nothing -- the mount flapped away).
			if contents, exists := stored[key]; exists && getCount[key] == 1 {
				writer.Write(contents)
				return
			}
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		key := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[key]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[key] = contents
		getCount[key] = 0 // the flap window starts at the upload
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	err = publisher.publish(context.Background(), directory, &release, manifestFiles(release))
	if err == nil {
		t.Fatal("probe-200-then-readback-404 was reported as a successful publication")
	}
	if !strings.Contains(err.Error(), "did not become visible on /dlv2 within") {
		t.Fatalf("flapping readback did not fail as a convergence error: %v", err)
	}
}

// A readback request stalled past the convergence budget must be killed by
// the budget -- the publish fails on schedule, it never waits out a hung
// response on the client's 20-minute timeout.
func TestReadbackBudgetBoundsStalledRequests(t *testing.T) {
	directory := testAssets(t, "amd64")
	release, err := buildManifest(directory, "dev-stalled", "dev", []string{"amd64"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	oldInterval, oldBudget := readbackConvergeInterval, readbackConvergeBudget
	readbackConvergeInterval, readbackConvergeBudget = 10*time.Millisecond, 100*time.Millisecond
	defer func() { readbackConvergeInterval, readbackConvergeBudget = oldInterval, oldBudget }()

	const stall = 150 * time.Millisecond // > the 100ms budget
	stored := map[string][]byte{}
	uploaded := map[string]bool{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		username, token, ok := req.BasicAuth()
		if !ok || username != "test-publisher" || token != "test-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
		wasUploaded := uploaded[key]
		mu.Unlock()
		if req.Method == http.MethodGet && wasUploaded {
			time.Sleep(stall) // a stalled response outliving the budget
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodGet {
			if contents, exists := stored[key]; exists {
				writer.Write(contents)
			} else {
				writer.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if req.Method != http.MethodPost || !strings.HasPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/") || req.URL.Query().Get("skip_post_upload") != "true" {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadKey := strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")
		if _, exists := stored[uploadKey]; exists {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		contents, err := io.ReadAll(req.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		stored[uploadKey] = contents
		uploaded[uploadKey] = true
	}))
	defer server.Close()
	publisher := depotPublisher{client: server.Client(), origin: server.URL, username: "test-publisher", token: "test-token"}
	files := manifestFiles(release)
	started := time.Now()
	err = publisher.publish(context.Background(), directory, &release, files)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("stalled readback was not reported as a failure")
	}
	if !strings.Contains(err.Error(), "did not become visible on /dlv2 within") {
		t.Fatalf("stalled readback did not fail as a convergence-budget error: %v", err)
	}
	if elapsed >= stall {
		t.Fatalf("budget did not bound the stalled request: publish took %s (stall is %s, budget 100ms)", elapsed, stall)
	}
}

func TestDepotClientRequestBudgetAndCancellation(t *testing.T) {
	client := newDepotHTTPClient()
	if client.Timeout != 20*time.Minute {
		t.Fatalf("request timeout is %s, want 20m", client.Timeout)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	publisher := depotPublisher{client: client, origin: "https://example.invalid", username: "test-publisher", token: "test-token"}
	if _, err := publisher.verify(ctx, fileRecord{Path: "releases/dev-test/artifact", Size: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled transfer did not preserve its error: %v", err)
	}
}

// A dial timeout also matches context.DeadlineExceeded, but it is not the
// client's 20-minute transfer timeout and must not be reported as one.
func TestDialTimeoutIsNotReportedAsClientTimeout(t *testing.T) {
	client := newDepotHTTPClient()
	// An already expired dial deadline times out without touching the network.
	client.Transport = &http.Transport{DialContext: (&net.Dialer{Deadline: time.Now().Add(-time.Second)}).DialContext}
	publisher := depotPublisher{client: client, origin: "http://127.0.0.1:1", username: "test-publisher", token: "test-token"}
	_, err := publisher.verifyBoundedHeaders(context.Background(), fileRecord{Path: "releases/dev-test/artifact", Size: 1}, time.Minute)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a dial timeout matching context.DeadlineExceeded, got: %v", err)
	}
	if !strings.Contains(err.Error(), "dial tcp") || strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("dial timeout lost its own error: %v", err)
	}
}

func TestDepotClientRejectsHTTPRedirect(t *testing.T) {
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		t.Error("publisher followed a redirect to HTTP")
		writer.WriteHeader(http.StatusOK)
	}))
	defer plainHTTP.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, plainHTTP.URL, http.StatusTemporaryRedirect)
	}))
	defer secure.Close()
	client := newDepotHTTPClient()
	client.Transport = secure.Client().Transport
	response, err := client.Get(secure.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("HTTPS redirect was followed: HTTP %d", response.StatusCode)
	}
}

func TestIndependentDevAttemptsDoNotConflict(t *testing.T) {
	directory := testAssets(t, "amd64")
	first, err := buildManifest(directory, "dev-12345-1", "dev", []string{"amd64"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "stratum-linux-amd64"), []byte("rebuilt-binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	infoPath := filepath.Join(directory, "build-info-amd64.json")
	info, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("rebuilt-binary"))
	var buildInfo map[string]any
	if err := json.Unmarshal(info, &buildInfo); err != nil {
		t.Fatal(err)
	}
	buildInfo["artifacts"] = map[string]any{"stratum": map[string]any{"size": len("rebuilt-binary"), "sha256": hex.EncodeToString(digest[:])}}
	info, err = json.Marshal(buildInfo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(infoPath, info, 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := buildManifest(directory, "dev-12345-2", "dev", []string{"amd64"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	firstPaths := map[string]bool{}
	for _, record := range manifestFiles(first) {
		firstPaths[record.Path] = true
	}
	for _, record := range manifestFiles(second) {
		if firstPaths[record.Path] {
			t.Fatalf("rebuilt attempt reused immutable path %s", record.Path)
		}
	}
}

func TestFailedPublicationDoesNotCreateManifest(t *testing.T) {
	for _, failure := range []string{"unauthorized", "upload", "corrupt", "conflict", "redirect"} {
		t.Run(failure, func(t *testing.T) {
			directory := testAssets(t, "amd64")
			release, err := buildManifest(directory, "dev-test", "dev", []string{"amd64"}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var writes []string
			stored := map[string][]byte{}
			if failure == "conflict" {
				stored[release.Variants[0].Artifact.Path] = []byte("different-existing-content")
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				if failure == "unauthorized" {
					writer.WriteHeader(http.StatusUnauthorized)
					return
				}
				if failure == "redirect" {
					writer.Header().Set("Location", "/redirect-target")
					writer.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				if req.Method == http.MethodGet {
					key := strings.TrimPrefix(req.URL.Path, "/dlv2/stratum-binaries/")
					if contents, exists := stored[key]; exists {
						writer.Write(contents)
					} else {
						writer.WriteHeader(http.StatusNotFound)
					}
					return
				}
				writes = append(writes, req.URL.Path)
				if failure == "upload" {
					writer.WriteHeader(http.StatusInternalServerError)
					return
				}
				stored[strings.TrimPrefix(req.URL.Path, "/api/v4/upload/stratum-binaries/")] = []byte("corrupt-readback")
			}))
			defer server.Close()
			client := server.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			publisher := depotPublisher{client: client, origin: server.URL, username: "test-publisher", token: "test-token"}
			if err := publisher.publish(context.Background(), directory, &release, manifestFiles(release)); err == nil {
				t.Fatal("publication accepted a failed or conflicting upload")
			}
			for _, destination := range writes {
				if strings.HasSuffix(destination, "/manifest.json") {
					t.Fatal("failed release acquired a completion manifest")
				}
			}
		})
	}
}

func TestDepotWorkflowConfigurationLint(t *testing.T) {
	for _, name := range []string{"dev-release", "release-publish"} {
		contents, err := os.ReadFile(filepath.Join("../../.github/workflows", name+".yml"))
		if err != nil {
			t.Fatal(err)
		}
		converted, err := yaml.YAMLToJSON(contents)
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				Needs          json.RawMessage
				If             string
				Env            map[string]string
				TimeoutMinutes int `json:"timeout-minutes"`
				Strategy       struct {
					FailFast *bool `json:"fail-fast"`
					Matrix   struct {
						Include json.RawMessage
					}
				}
				Steps []struct {
					Run string
					Env map[string]string
				}
			}
		}
		if err := json.Unmarshal(converted, &workflow); err != nil {
			t.Fatal(err)
		}
		depot, exists := workflow.Jobs["depot"]
		if !exists {
			t.Fatalf("%s has no Depot target", name)
		}
		if depot.TimeoutMinutes != 60 {
			t.Fatal("Depot job timeout must remain 60 minutes pending real throughput measurements")
		}
		expectedSecret := "${{ secrets.DEPOT_DEV_TOKEN }}"
		expectedHostname := "admin.depot.ciq.dev"
		expectedReadHostname := "cdn.depot.ciq.dev"
		expectedDestination := "--environment dev"
		if name == "dev-release" {
			for _, job := range []string{"meta", "release", "build", "images"} {
				if _, exists := workflow.Jobs[job]; !exists {
					t.Fatalf("dev target removed %s", job)
				}
			}
			if !bytes.Contains(depot.Needs, []byte("build")) {
				t.Fatal("dev publication is not gated on completed builds")
			}
			if depot.Env["DEPOT_RELEASE_ID"] != "dev-${{ github.run_id }}-${{ github.run_attempt }}" {
				t.Fatal("dev Depot release ID is not unique per workflow run attempt")
			}
		} else {
			expectedSecret = "${{ secrets[matrix.token] }}"
			expectedHostname = "${{ matrix.hostname }}"
			expectedReadHostname = "${{ matrix.read_hostname }}"
			expectedDestination = `--environment "$DEPOT_ENVIRONMENT"`
			var include []map[string]string
			if err := json.Unmarshal(depot.Strategy.Matrix.Include, &include); err != nil {
				t.Fatal(err)
			}
			legs := map[string][3]string{}
			for _, leg := range include {
				legs[leg["environment"]] = [3]string{leg["token"], leg["hostname"], leg["read_hostname"]}
			}
			if len(legs) != 2 || legs["prod"] != [3]string{"DEPOT_PROD_TOKEN", "admin.depot.ciq.com", "cdn.depot.ciq.com"} || legs["dev"] != [3]string{"DEPOT_DEV_TOKEN", "admin.depot.ciq.dev", "cdn.depot.ciq.dev"} {
				t.Fatalf("release Depot legs are not prod and dev bound to their own token, admin write tier and CDN read tier: %v", legs)
			}
			if depot.Strategy.FailFast == nil || *depot.Strategy.FailFast {
				t.Fatal("a failing Depot leg would cancel the other")
			}
			if string(depot.Needs) != `"conformance-guard"` || !strings.Contains(depot.If, "startsWith(github.event.release.tag_name, 'v')") {
				t.Fatal("prod publication bypasses conformance or accepts dev prereleases")
			}
			if _, ok := workflow.Jobs["channels"]; ok {
				t.Fatal("release-publish runs a channels job again")
			}
			if depot.Env["RELEASE_CHANNEL"] != "${{ needs.conformance-guard.outputs.final == 'true' && 'stable' || 'rc' }}" {
				t.Fatal("Depot release channel disagrees with conformance classifier")
			}
			downloadedIndex, authenticatedIndex := false, false
			for _, step := range depot.Steps {
				if strings.Contains(step.Run, "gh release download") {
					downloadedIndex = strings.Contains(step.Run, "--pattern 'sha256sums.txt'") && strings.Contains(step.Run, "--pattern 'sha256sums.txt.sig'") && strings.Contains(step.Run, "--pattern 'sha256sums.txt.pem'")
				}
				if strings.Contains(step.Run, "cosign verify-blob dist/sha256sums.txt") {
					authenticatedIndex = downloadedIndex && strings.Contains(step.Run, "--signature dist/sha256sums.txt.sig --certificate dist/sha256sums.txt.pem") && strings.Contains(step.Run, `--certificate-identity "https://github.com/$GITHUB_REPOSITORY/.github/workflows/release.yml@refs/tags/$TAG"`) && strings.Contains(step.Run, "--certificate-oidc-issuer https://token.actions.githubusercontent.com") && strings.Contains(step.Run, "set -euo pipefail")
				}
				if strings.Contains(step.Run, "go run ./tools/depotrelease") && !authenticatedIndex {
					t.Fatal("production generator runs before authenticating the release checksum index")
				}
			}
		}
		found := false
		for _, step := range depot.Steps {
			if strings.Contains(step.Run, expectedDestination) && step.Env["DEPOT_TOKEN"] == expectedSecret && step.Env["DEPOT_HOSTNAME"] == expectedHostname && step.Env["DEPOT_READ_HOSTNAME"] == expectedReadHostname && step.Env["DEPOT_USERNAME"] == "${{ secrets.DEPOT_USERNAME }}" {
				if name == "release-publish" && step.Env["DEPOT_ENVIRONMENT"] != "${{ matrix.environment }}" {
					t.Fatal("release Depot leg does not publish to its own environment")
				}
				if name == "dev-release" && !strings.Contains(step.Run, `--release "$DEPOT_RELEASE_ID"`) {
					t.Fatal("dev publisher still uses the mutable GitHub tag as its release ID")
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("%s is not bound to its secret username, token and hostname variable", name)
		}
	}
}
