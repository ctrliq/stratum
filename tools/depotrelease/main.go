package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed binary-release-manifest.schema.json
var manifestSchema []byte

const schemaDigest = "71a967fe0e765a703854302e08163478ccda203dea6dcb3d74b221b7826441c8"

func main() {
	directory := flag.String("assets", "dist", "directory containing the release assets")
	releaseID := flag.String("release", "", "immutable release identifier")
	channel := flag.String("channel", "", "dev, rc or stable")
	arches := flag.String("arches", "amd64,arm64", "comma-separated architectures")
	environment := flag.String("environment", "", "Depot destination: dev or prod")
	source := flag.String("source", "", "expected build source commit")
	publish := flag.Bool("publish", false, "publish over HTTPS using DEPOT_HOSTNAME, DEPOT_USERNAME and DEPOT_TOKEN from the environment; reads use DEPOT_READ_HOSTNAME when set (CDN tier)")
	flag.Parse()
	if err := run(*directory, *releaseID, *channel, strings.Split(*arches, ","), *environment, *source, *publish); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(directory, releaseID, channel string, arches []string, environment, source string, publish bool) error {
	if (environment != "dev" && environment != "prod") || (environment == "prod" && channel == "dev") {
		return fmt.Errorf("dev builds must target dev; rc/stable releases may target dev or prod")
	}
	// An rc/stable release is the same signed release wherever it lands, so the
	// tag and checksum checks follow the channel, not the destination.
	if channel != "dev" && !strings.HasPrefix(releaseID, "v") {
		return fmt.Errorf("rc/stable publication requires a release tag")
	}
	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(source) {
		return fmt.Errorf("a full source commit is required")
	}
	if channel != "dev" {
		if err := verifyReleaseChecksums(directory); err != nil {
			return err
		}
	}
	release, err := buildManifest(directory, releaseID, channel, arches, time.Now())
	if err != nil {
		return err
	}
	if release.ReleaseAttributes["sourceCommit"] != source {
		return fmt.Errorf("build assets do not match the expected source commit")
	}
	files := manifestFiles(release)
	for _, build := range release.Variants {
		names := []string{"build-info-" + build.Architecture + ".json"}
		if channel != "dev" {
			names = append(names, "stratum-linux-"+build.Architecture+".spdx.json.sig", "stratum-linux-"+build.Architecture+".spdx.json.pem")
		}
		for _, name := range names {
			record, err := describeFile(directory, releaseID, name)
			if err != nil {
				return err
			}
			files = append(files, record)
		}
	}
	if publish {
		username := os.Getenv("DEPOT_USERNAME")
		token := os.Getenv("DEPOT_TOKEN")
		if username == "" || token == "" {
			return fmt.Errorf("DEPOT_USERNAME and DEPOT_TOKEN are required for publication")
		}
		// CI supplies a bare hostname; the publisher always uses HTTPS.
		hostname := os.Getenv("DEPOT_HOSTNAME")
		origin, err := url.Parse("https://" + hostname)
		if err != nil || origin.Host != hostname || origin.Hostname() == "" {
			return fmt.Errorf("DEPOT_HOSTNAME must be a bare host name without a scheme, credentials, path, query or fragment")
		}
		readHostname := os.Getenv("DEPOT_READ_HOSTNAME")
		if readHostname == "" {
			readHostname = hostname
		}
		readOrigin, err := url.Parse("https://" + readHostname)
		if err != nil || readOrigin.Host != readHostname || readOrigin.Hostname() == "" {
			return fmt.Errorf("DEPOT_READ_HOSTNAME must be a bare host name without a scheme, credentials, path, query or fragment")
		}
		client := newDepotHTTPClient()
		publisher := depotPublisher{client: client, origin: origin.String(), readOrigin: readOrigin.String(), username: username, token: token}
		if err := publisher.publish(context.Background(), directory, &release, files); err != nil {
			return err
		}
	}
	body, err := manifestBytes(release)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, "manifest.json"), body, 0o644); err != nil {
		return err
	}
	fmt.Printf("validated %s manifest for %s (%d variants)\n", environment, releaseID, len(release.Variants))
	return nil
}

type fileRecord struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type variant struct {
	ID           string      `json:"variantId"`
	Architecture string      `json:"architecture"`
	OS           string      `json:"os"`
	Artifact     fileRecord  `json:"artifact"`
	Checksum     fileRecord  `json:"checksum"`
	Signature    *fileRecord `json:"signature,omitempty"`
	Certificate  *fileRecord `json:"certificate,omitempty"`
	SBOM         *fileRecord `json:"sbom,omitempty"`
}

type manifest struct {
	Kind               string            `json:"kind"`
	SchemaVersion      int               `json:"schemaVersion"`
	ProductKey         string            `json:"productKey"`
	RepositoryID       string            `json:"repositoryId"`
	DefinitionID       string            `json:"definitionId"`
	DefinitionRevision int               `json:"definitionRevision"`
	ReleaseID          string            `json:"releaseId"`
	PublishedAt        string            `json:"publishedAt"`
	Channel            string            `json:"channel"`
	ReleaseAttributes  map[string]string `json:"releaseAttributes"`
	Variants           []variant         `json:"variants"`
}

var safeSegment = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var kubernetesVersion = regexp.MustCompile(`^(1\.[0-9]+)\.[0-9]+$`)

func buildManifest(directory, releaseID, channel string, arches []string, publishedAt time.Time) (manifest, error) {
	result := manifest{
		Kind: "binary-release-manifest", SchemaVersion: 1,
		ProductKey: "stratum", RepositoryID: "stratum-binaries",
		DefinitionID: "stratum-binaries", DefinitionRevision: 1,
		ReleaseID: releaseID, PublishedAt: publishedAt.UTC().Format(time.RFC3339),
		Channel: channel, ReleaseAttributes: map[string]string{},
	}
	if !safeSegment.MatchString(releaseID) || releaseID == "prototype" || releaseID == "constructor" {
		return result, fmt.Errorf("release ID is not a safe contract segment")
	}
	if channel != "dev" && channel != "rc" && channel != "stable" {
		return result, fmt.Errorf("unsupported release channel %q", channel)
	}
	if len(arches) == 0 || len(arches) > 2 {
		return result, fmt.Errorf("one or two architectures are required")
	}
	seen := map[string]bool{}
	for _, arch := range arches {
		if (arch != "amd64" && arch != "arm64") || seen[arch] {
			return result, fmt.Errorf("invalid or duplicate architecture %q", arch)
		}
		seen[arch] = true
		var info struct {
			Target     struct{ OS, Arch string }
			Source     struct{ Commit string }
			Components map[string]struct{ Version string }
			Artifacts  map[string]struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			}
		}
		infoBytes, err := os.ReadFile(filepath.Join(directory, "build-info-"+arch+".json"))
		if err != nil {
			return result, err
		}
		if err := json.Unmarshal(infoBytes, &info); err != nil {
			return result, fmt.Errorf("invalid build info: %w", err)
		}
		version := kubernetesVersion.FindStringSubmatch(info.Components["kubernetes"].Version)
		if info.Target.OS != "linux" || info.Target.Arch != arch || version == nil {
			return result, fmt.Errorf("build info does not identify Linux %s and a Kubernetes patch version", arch)
		}
		if previous := result.ReleaseAttributes["releaseLine"]; previous != "" && previous != version[1] {
			return result, fmt.Errorf("architectures disagree on Kubernetes minor")
		}
		result.ReleaseAttributes["releaseLine"] = version[1]
		for key, value := range map[string]string{"sourceCommit": info.Source.Commit, "kubernetesVersion": info.Components["kubernetes"].Version} {
			if value == "" || (result.ReleaseAttributes[key] != "" && result.ReleaseAttributes[key] != value) {
				return result, fmt.Errorf("architectures disagree on %s or it is missing", key)
			}
			result.ReleaseAttributes[key] = value
		}
		name := "stratum-linux-" + arch
		artifact, err := describeFile(directory, releaseID, name)
		if err != nil {
			return result, err
		}
		if expected := info.Artifacts["stratum"]; expected.SHA256 != artifact.SHA256 || expected.Size != artifact.Size {
			return result, fmt.Errorf("%s does not match its build-info digest/size", name)
		}
		checksumName := name + ".sha256"
		if err := os.WriteFile(filepath.Join(directory, checksumName), []byte(artifact.SHA256+"  "+name+"\n"), 0o644); err != nil {
			return result, err
		}
		checksum, err := describeFile(directory, releaseID, checksumName)
		if err != nil {
			return result, err
		}
		build := variant{ID: "linux-" + arch, Architecture: arch, OS: "linux", Artifact: artifact, Checksum: checksum}
		if channel != "dev" {
			for suffix, target := range map[string]**fileRecord{".sig": &build.Signature, ".pem": &build.Certificate, ".spdx.json": &build.SBOM} {
				record, err := describeFile(directory, releaseID, name+suffix)
				if err != nil {
					return result, err
				}
				*target = &record
			}
		}
		result.Variants = append(result.Variants, build)
	}
	return result, nil
}

func describeFile(directory, releaseID, name string) (fileRecord, error) {
	file, err := os.Open(filepath.Join(directory, name))
	if err != nil {
		return fileRecord{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fileRecord{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 9007199254740991 {
		return fileRecord{}, fmt.Errorf("%s is not a nonempty regular file within the contract size limit", name)
	}
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil {
		return fileRecord{}, err
	}
	if size != info.Size() {
		return fileRecord{}, fmt.Errorf("%s changed while hashing", name)
	}
	return fileRecord{Path: "releases/" + releaseID + "/" + name, Size: size, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

func verifyReleaseChecksums(directory string) error {
	index, err := os.Open(filepath.Join(directory, "sha256sums.txt"))
	if err != nil {
		return fmt.Errorf("reading authenticated release checksums: %w", err)
	}
	defer index.Close()
	checksums := map[string]string{}
	validDigest := regexp.MustCompile(`^[a-f0-9]{64}$`)
	scanner := bufio.NewScanner(index)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 || !validDigest.MatchString(fields[0]) || !safeSegment.MatchString(fields[1]) {
			return fmt.Errorf("release checksum index has a malformed entry")
		}
		name := fields[1]
		if _, duplicate := checksums[name]; duplicate {
			return fmt.Errorf("release checksum index repeats %s", name)
		}
		record, err := describeFile(directory, "verification", name)
		if err != nil {
			return err
		}
		if record.SHA256 != fields[0] {
			return fmt.Errorf("%s does not match the authenticated release checksum", name)
		}
		checksums[name] = fields[0]
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "stratum-linux-amd64.sha256" || name == "stratum-linux-arm64.sha256" {
			continue
		}
		if strings.HasPrefix(name, "stratum-linux-") || (strings.HasPrefix(name, "build-info-") && strings.HasSuffix(name, ".json")) {
			if _, covered := checksums[name]; !covered {
				return fmt.Errorf("%s is not covered by the authenticated release checksums", name)
			}
		}
	}
	return nil
}

func manifestBytes(release manifest) ([]byte, error) {
	encoded, err := json.MarshalIndent(release, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(encoded)+1 > 128*1024 {
		return nil, fmt.Errorf("manifest exceeds the contract size limit")
	}
	digest := sha256.Sum256(manifestSchema)
	if hex.EncodeToString(digest[:]) != schemaDigest {
		return nil, fmt.Errorf("canonical manifest schema digest mismatch")
	}
	resource, err := jsonschema.UnmarshalJSON(bytes.NewReader(manifestSchema))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("manifest-schema.json", resource); err != nil {
		return nil, err
	}
	schema, err := compiler.Compile("manifest-schema.json")
	if err != nil {
		return nil, err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	if err := schema.Validate(value); err != nil {
		return nil, fmt.Errorf("manifest violates the Depot contract: %w", err)
	}
	return append(encoded, '\n'), nil
}

func manifestFiles(release manifest) []fileRecord {
	var files []fileRecord
	for _, build := range release.Variants {
		files = append(files, build.Artifact, build.Checksum)
		for _, record := range []*fileRecord{build.Signature, build.Certificate, build.SBOM} {
			if record != nil {
				files = append(files, *record)
			}
		}
	}
	return files
}

func localFile(directory string, record fileRecord) string {
	return filepath.Join(directory, record.Path[strings.LastIndex(record.Path, "/")+1:])
}

type depotPublisher struct {
	client     *http.Client
	origin     string // write tier (admin.depot.ciq.*): the v4 upload API
	readOrigin string // read tier (cdn.depot.ciq.*): /dlv2; empty = origin
	username   string
	token      string
}

// readBase is where every /dlv2 GET goes: the CDN read tier once
// DEPOT_READ_HOSTNAME is set, the write tier otherwise (back-compat).
func (publisher depotPublisher) readBase() string {
	if publisher.readOrigin != "" {
		return publisher.readOrigin
	}
	return publisher.origin
}

func newDepotHTTPClient() *http.Client {
	return &http.Client{Timeout: 20 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func reportTransfer(operation, path string, size int64, started time.Time, statusCode int) {
	elapsed := time.Since(started)
	fmt.Printf("%s %s: bytes=%d elapsed=%s throughput=%.2f MB/s HTTP=%d\n", operation, path, size, elapsed.Round(time.Millisecond), float64(size)/elapsed.Seconds()/1e6, statusCode)
}

// read sends a GET to the read tier (the CDN once DEPOT_READ_HOSTNAME is
// set, the write tier otherwise): every /dlv2 visibility probe, digest
// readback, preflight verify and manifest lookup.
func (publisher depotPublisher) read(ctx context.Context, endpoint string) (*http.Response, error) {
	return publisher.requestFrom(ctx, http.MethodGet, publisher.readBase(), endpoint, nil, fileRecord{})
}

func (publisher depotPublisher) request(ctx context.Context, method, endpoint string, body io.Reader, record fileRecord) (*http.Response, error) {
	return publisher.requestFrom(ctx, method, publisher.origin, endpoint, body, record)
}

func (publisher depotPublisher) requestFrom(ctx context.Context, method, base, endpoint string, body io.Reader, record fileRecord) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(publisher.username, publisher.token)
	if method == http.MethodPost {
		req.ContentLength = record.Size
		req.Header.Set("X-Sha256", record.SHA256)
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return publisher.client.Do(req)
}

func (publisher depotPublisher) verify(ctx context.Context, record fileRecord) (bool, error) {
	started := time.Now()
	var size int64
	statusCode := 0
	fmt.Printf("readback %s: expected_bytes=%d starting\n", record.Path, record.Size)
	defer func() { reportTransfer("readback", record.Path, size, started, statusCode) }()
	response, err := publisher.read(ctx, "/dlv2/stratum-binaries/"+record.Path)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	statusCode = response.StatusCode
	if response.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("readback of %s returned HTTP %d", record.Path, response.StatusCode)
	}
	digest := sha256.New()
	size, err = io.Copy(digest, io.LimitReader(response.Body, record.Size+1))
	if err != nil {
		return false, err
	}
	if size != record.Size || hex.EncodeToString(digest.Sum(nil)) != record.SHA256 {
		return false, fmt.Errorf("immutable content conflict or corrupt readback at %s", record.Path)
	}
	return true, nil
}

// verifyBoundedHeaders runs the digest-verifying readback with its
// response-HEADER wait bounded by the remaining convergence budget: a
// stalled or delayed readback fails within the budget instead of holding
// publication for the client's 20-minute timeout, while a readback
// whose headers arrived in time transfers its body under the client
// timeout (large artifacts legitimately outlive the convergence window).
func (publisher depotPublisher) verifyBoundedHeaders(ctx context.Context, record fileRecord, headerWait time.Duration) (bool, error) {
	bounded := publisher
	bounded.client = &http.Client{
		Timeout:       publisher.client.Timeout,
		Transport:     headerBoundedTransport{base: publisher.client.Transport, wait: headerWait},
		CheckRedirect: publisher.client.CheckRedirect,
	}
	verified, err := bounded.verify(ctx, record)
	// With a custom transport net/http enforces Client.Timeout through a
	// context deadline and a separate timer, and labels the error
	// "Client.Timeout" only if that timer ran first: under load the label
	// is lost. The outer ctx is still live, so the deadline was the client's.
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("readback of %s exceeded the %s Client.Timeout: %w", record.Path, publisher.client.Timeout, err)
	}
	return verified, err
}

// errHeaderBudgetElapsed is returned by headerBoundedTransport when a
// request's response headers did not arrive within the convergence
// budget. It is deliberately NOT context.DeadlineExceeded: the client's
// own body-transfer timeout (Client.Timeout) also surfaces as
// context.DeadlineExceeded, and conflating the two would misreport an
// already-visible artifact's slow transfer as a convergence failure.
var errHeaderBudgetElapsed = errors.New("response headers exceeded the convergence budget")

// headerBoundedTransport bounds how long one request may wait for its
// response headers. Past the bound it returns errHeaderBudgetElapsed
// and abandons the in-flight request outright (the server sees the
// client go away). A response whose headers arrived in time is NOT
// bounded by the wait -- its body transfers under the http.Client's
// own timeout.
type headerBoundedTransport struct {
	base http.RoundTripper
	wait time.Duration
}

// cancelOnCloseBody runs cancel when the response body is closed, so a
// request context created by headerBoundedTransport is always cleaned
// up without ever killing a body the caller is still reading.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func (t headerBoundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	abortCtx, cancel := context.WithCancel(req.Context())
	type outcome struct {
		response *http.Response
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		response, err := base.RoundTrip(req.WithContext(abortCtx))
		done <- outcome{response, err}
	}()
	timer := time.NewTimer(t.wait)
	defer timer.Stop()
	select {
	case result := <-done:
		if result.response == nil || result.response.Body == nil {
			cancel()
			return result.response, result.err
		}
		// The response's lifetime now belongs to the caller: cancel
		// when they close the body, so the context tree is always
		// cleaned up but a valid body is never killed mid-read.
		result.response.Body = cancelOnCloseBody{ReadCloser: result.response.Body, cancel: cancel}
		return result.response, result.err
	case <-timer.C:
		// Abort the in-flight request outright: the server sees the
		// client go away immediately instead of holding the
		// connection open for a response that would only be drained
		// and discarded.
		cancel()
		go func() {
			if result := <-done; result.response != nil {
				io.Copy(io.Discard, io.LimitReader(result.response.Body, 64<<10))
				result.response.Body.Close()
			}
		}()
		return nil, errHeaderBudgetElapsed
	}
}

// The admin tier's /dlv2 reads through an S3-Files mount while its v4 upload
// API writes S3 directly, so a freshly uploaded artifact becomes
// /dlv2-visible only once the mount imports it -- depot measures that at
// 50-120+ seconds against real S3 Files import latency
// (cmd/depot-server/handler_v4_upload.go). stratum-binaries carries no
// PostUpload script, so no server-side request ever waits for that
// convergence; the publisher polls for it here instead. The droplet's v1 API
// wrote local disk, which is why the readback used to be instant.
var (
	readbackConvergeInterval = 10 * time.Second
	readbackConvergeBudget   = 5 * time.Minute
)

// verifyEventually is the post-publication readback: it polls the
// S3-Files mount until the artifact is /dlv2-visible, within the
// convergence budget, then performs the digest-verifying readback
// under the publisher's client timeout. The budget bounds waiting for
// visibility, not transferring the bytes -- release archives are
// gigabytes and a valid readback legitimately takes longer than the
// convergence window to download and hash.
func (publisher depotPublisher) verifyEventually(ctx context.Context, record fileRecord) error {
	deadline := time.Now().Add(readbackConvergeBudget)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%s did not become visible on /dlv2 within %s of publication (S3-Files mount convergence)", record.Path, readbackConvergeBudget)
		}
		requestCtx, cancel := context.WithTimeout(ctx, remaining)
		visible, err := publisher.visible(requestCtx, record)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return fmt.Errorf("%s did not become visible on /dlv2 within %s of publication (S3-Files mount convergence)", record.Path, readbackConvergeBudget)
			}
			return err
		}
		if visible {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return fmt.Errorf("%s did not become visible on /dlv2 within %s of publication (S3-Files mount convergence)", record.Path, readbackConvergeBudget)
			}
			// Digest-verifying readback: header wait bounded by the
			// remaining convergence budget, body transfer under the
			// client's transfer timeout (see verifyBoundedHeaders).
			verified, err := publisher.verifyBoundedHeaders(ctx, record, remaining)
			if err != nil {
				// Only the header-budget expiry (or an outer
				// cancellation) is a convergence failure. A
				// body-transfer timeout is a transfer failure and
				// propagates raw -- operators must see the real
				// 20-minute Client.Timeout, not a five-minute
				// visibility error for an artifact that IS visible.
				if errors.Is(err, errHeaderBudgetElapsed) || ctx.Err() != nil {
					return fmt.Errorf("%s did not become visible on /dlv2 within %s of publication (S3-Files mount convergence)", record.Path, readbackConvergeBudget)
				}
				return err
			}
			if verified {
				return nil
			}
			// Visible probe but missing readback (the mount flapped):
			// fall back into the poll, never report success unverified.
		}
		wait := readbackConvergeInterval
		if remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// visible reports whether the artifact is readable on /dlv2 without
// reading or verifying its contents -- the cheap probe the
// convergence poll is bounded by. A 200 only says the mount shows the
// object; the digest check happens in the full verify afterwards.
func (publisher depotPublisher) visible(ctx context.Context, record fileRecord) (bool, error) {
	response, err := publisher.read(ctx, "/dlv2/stratum-binaries/"+record.Path)
	if err != nil {
		return false, err
	}
	response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("visibility probe of %s returned HTTP %d", record.Path, response.StatusCode)
	}
}

// fetchEventually polls the S3-Files mount until path returns 200 and
// yields the stored bytes -- the read counterpart of verifyEventually,
// for content the caller has no digest to check against (the manifest
// reconciliation in publish).
func (publisher depotPublisher) fetchEventually(ctx context.Context, path string) ([]byte, error) {
	deadline := time.Now().Add(readbackConvergeBudget)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("%s did not become visible on /dlv2 within %s of upload (S3-Files mount convergence)", path, readbackConvergeBudget)
		}
		requestCtx, cancel := context.WithTimeout(ctx, remaining)
		response, err := publisher.read(requestCtx, "/dlv2/stratum-binaries/"+path)
		if err == nil {
			code := response.StatusCode
			switch code {
			case http.StatusOK:
				stored, readErr := io.ReadAll(io.LimitReader(response.Body, 128*1024+1))
				response.Body.Close()
				cancel()
				if readErr != nil {
					return nil, readErr
				}
				return stored, nil
			case http.StatusNotFound:
				response.Body.Close()
			default:
				response.Body.Close()
				cancel()
				return nil, fmt.Errorf("fetch of %s returned HTTP %d", path, code)
			}
		}
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return nil, fmt.Errorf("%s did not become visible on /dlv2 within %s of upload (S3-Files mount convergence)", path, readbackConvergeBudget)
			}
			return nil, err
		}
		wait := readbackConvergeInterval
		if remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// create uploads one artifact and reports whether its deferred /dlv2
// readback is still needed: false when the preflight verify already
// confirmed the stored bytes (a retry of an interrupted publish --
// re-verifying would repeat a full gigabyte-scale download), true when
// the POST ran (fresh 200, or 409 against an object the preflight could
// not see). It deliberately does NOT wait for the S3-Files mount to
// converge: publish defers every readback until all uploads have been
// sent, so a release pays the 50-120s convergence window once instead of
// once per artifact -- serial per-file waits would exhaust the release
// job's timeout on larger releases.
func (publisher depotPublisher) create(ctx context.Context, record fileRecord, open func() (io.ReadCloser, error)) (bool, error) {
	exists, err := publisher.verify(ctx, record)
	if err != nil {
		return false, err
	}
	if exists {
		// Already uploaded AND already digest-verified by the
		// preflight -- no deferred readback needed.
		return false, nil
	}
	body, err := open()
	if err != nil {
		return false, err
	}
	defer body.Close()
	started := time.Now()
	fmt.Printf("upload %s: size_bytes=%d starting\n", record.Path, record.Size)
	response, err := publisher.request(ctx, http.MethodPost, "/api/v4/upload/stratum-binaries/"+record.Path+"?skip_post_upload=true", body, record)
	if err != nil {
		reportTransfer("upload", record.Path, 0, started, 0)
		return false, err
	}
	response.Body.Close()
	var uploaded int64
	if response.StatusCode == http.StatusOK {
		uploaded = record.Size
	}
	reportTransfer("upload", record.Path, uploaded, started, response.StatusCode)
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusConflict {
		return false, fmt.Errorf("create of %s returned HTTP %d", record.Path, response.StatusCode)
	}
	// The POST ran (200 fresh write, or 409 against an object the
	// preflight could not see): the deferred readback must still
	// confirm the stored bytes.
	return true, nil
}

// createManifest uploads the completion manifest. Unlike create it
// skips the digest-checking preflight: an interrupted attempt's
// manifest can become /dlv2-visible between publish's lookup and this
// call, and a preflight digest check would reject the fresh
// PublishedAt as an immutable-content conflict before the POST's 409
// can trigger timestamp reconciliation in publish. The POST is
// create-only, so S3 holds the truth: 200 is a fresh write, 409 means
// a stored object the caller must reconcile against. Artifacts keep
// the strict preflight -- for them a stored byte difference is genuine
// immutable-content corruption, not a minted timestamp.
func (publisher depotPublisher) createManifest(ctx context.Context, record fileRecord, open func() (io.ReadCloser, error)) (bool, error) {
	body, err := open()
	if err != nil {
		return false, err
	}
	defer body.Close()
	started := time.Now()
	fmt.Printf("upload %s: size_bytes=%d starting\n", record.Path, record.Size)
	response, err := publisher.request(ctx, http.MethodPost, "/api/v4/upload/stratum-binaries/"+record.Path+"?skip_post_upload=true", body, record)
	if err != nil {
		reportTransfer("upload", record.Path, 0, started, 0)
		return false, err
	}
	response.Body.Close()
	var uploaded int64
	if response.StatusCode == http.StatusOK {
		uploaded = record.Size
	}
	reportTransfer("upload", record.Path, uploaded, started, response.StatusCode)
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusConflict {
		return false, fmt.Errorf("create of %s returned HTTP %d", record.Path, response.StatusCode)
	}
	return response.StatusCode == http.StatusConflict, nil
}

func (publisher depotPublisher) publish(ctx context.Context, directory string, release *manifest, files []fileRecord) error {
	manifestPath := "releases/" + release.ReleaseID + "/manifest.json"
	started := time.Now()
	fmt.Printf("manifest lookup %s: starting\n", manifestPath)
	response, err := publisher.read(ctx, "/dlv2/stratum-binaries/"+manifestPath)
	if err != nil {
		reportTransfer("manifest lookup", manifestPath, 0, started, 0)
		return err
	}
	existing, readErr := io.ReadAll(io.LimitReader(response.Body, 128*1024+1))
	response.Body.Close()
	reportTransfer("manifest lookup", manifestPath, int64(len(existing)), started, response.StatusCode)
	if readErr != nil {
		return readErr
	}
	if response.StatusCode == http.StatusOK {
		var previous manifest
		decoder := json.NewDecoder(bytes.NewReader(existing))
		decoder.DisallowUnknownFields()
		if len(existing) > 128*1024 || decoder.Decode(&previous) != nil {
			return fmt.Errorf("existing release manifest is invalid")
		}
		publishedAt, err := time.Parse(time.RFC3339, previous.PublishedAt)
		if err != nil || publishedAt.After(time.Now()) {
			return fmt.Errorf("existing release publication timestamp is invalid")
		}
		release.PublishedAt = previous.PublishedAt
		candidate, err := manifestBytes(*release)
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, candidate) {
			return fmt.Errorf("immutable release manifest conflict at %s", manifestPath)
		}
	} else if response.StatusCode != http.StatusNotFound {
		return fmt.Errorf("manifest lookup returned HTTP %d", response.StatusCode)
	}
	if _, err := manifestBytes(*release); err != nil {
		return err
	}
	// Deferred file readbacks: every artifact is uploaded first (no
	// convergence waits serialized in front of the next upload -- a
	// 50-120s window per artifact would exhaust the release job's
	// timeout on larger releases), then each artifact's /dlv2 visibility
	// is polled, paying the window once collectively. Only after every
	// artifact is verified does the manifest -- the completion marker --
	// get written.
	pending := make([]fileRecord, 0, len(files))
	for _, record := range files {
		if response.StatusCode == http.StatusOK {
			exists, err := publisher.verify(ctx, record)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("completed release is missing %s", record.Path)
			}
			continue
		}
		needsReadback, err := publisher.create(ctx, record, func() (io.ReadCloser, error) { return os.Open(localFile(directory, record)) })
		if err != nil {
			return err
		}
		if needsReadback {
			pending = append(pending, record)
		}
	}
	for _, pendingRecord := range pending {
		if err := publisher.verifyEventually(ctx, pendingRecord); err != nil {
			return err
		}
	}
	if response.StatusCode == http.StatusNotFound {
		release.PublishedAt = time.Now().UTC().Format(time.RFC3339)
	}
	body, err := manifestBytes(*release)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	record := fileRecord{Path: manifestPath, Size: int64(len(body)), SHA256: hex.EncodeToString(digest[:])}
	if response.StatusCode == http.StatusOK {
		// The manifest was already visible and the lookup above
		// byte-validated it against this release: an exact retry needs
		// no upload and no re-read. POSTing anyway would add an
		// admin-tier dependency a completed release does not have
		// (a 503 on the pointless POST would fail an otherwise-done
		// retry).
		return nil
	}
	conflicted, err := publisher.createManifest(ctx, record, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil })
	if err != nil {
		return err
	}
	if conflicted {
		// S3 already holds a manifest at this path while the lookup
		// above 404'd: a previous attempt uploaded it inside the
		// S3-Files mount convergence window, so /dlv2 has not shown it
		// yet and the fresh PublishedAt minted above does not match the
		// stored bytes. Reconcile against the stored manifest -- adopt
		// its PublishedAt when it is the same release (identical bytes
		// once the timestamp is adopted), fail on anything genuinely
		// different, exactly like the visible-manifest path does.
		stored, err := publisher.fetchEventually(ctx, manifestPath)
		if err != nil {
			return err
		}
		var previous manifest
		decoder := json.NewDecoder(bytes.NewReader(stored))
		decoder.DisallowUnknownFields()
		if len(stored) > 128*1024 || decoder.Decode(&previous) != nil {
			return fmt.Errorf("existing release manifest is invalid")
		}
		publishedAt, err := time.Parse(time.RFC3339, previous.PublishedAt)
		if err != nil || publishedAt.After(time.Now()) {
			return fmt.Errorf("existing release publication timestamp is invalid")
		}
		release.PublishedAt = previous.PublishedAt
		adopted, err := manifestBytes(*release)
		if err != nil {
			return err
		}
		if !bytes.Equal(stored, adopted) {
			return fmt.Errorf("immutable release manifest conflict at %s", manifestPath)
		}
		adoptedDigest := sha256.Sum256(adopted)
		record = fileRecord{Path: manifestPath, Size: int64(len(adopted)), SHA256: hex.EncodeToString(adoptedDigest[:])}
	}
	return publisher.verifyEventually(ctx, record)
}
