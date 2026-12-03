package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	stratumruntime "github.com/ctrliq/stratum/internal/runtime"
	"github.com/ctrliq/stratum/internal/version"
)

// TestVersionComponents_ReadsInternalVersion: `version --components` reads
// the five component stamps out of internal/version as its defaults, not
// only through WithComponentVersions from cmd/stratum's main-package vars,
// so a build stamped without that wiring still reports every component.
func TestVersionComponents_ReadsInternalVersion(t *testing.T) {
	old := [5]string{
		version.ContainerdVersion, version.RuncVersion, version.KubeVipVersion,
		version.CiliumVersion, version.CorednsVersion,
	}
	t.Cleanup(func() {
		version.ContainerdVersion, version.RuncVersion, version.KubeVipVersion = old[0], old[1], old[2]
		version.CiliumVersion, version.CorednsVersion = old[3], old[4]
	})
	version.ContainerdVersion = "2.91.3"
	version.RuncVersion = "1.91.4"
	version.KubeVipVersion = "1.91.5"
	version.CiliumVersion = "1.91.6"
	version.CorednsVersion = "1.91.7"

	// No WithComponentVersions: the stamped defaults must reach the report.
	got := runVersionComponents(t, rootConfig{displayVersion: "v1.37.1-stratum.0"})
	for name, want := range map[string]string{
		"containerd": "2.91.3", "runc": "1.91.4", "kube-vip": "1.91.5",
		"cilium": "1.91.6", "coredns": "1.91.7",
	} {
		if got[name] != want {
			t.Errorf("version --components reports %s = %q, want the internal/version stamp %q", name, got[name], want)
		}
	}

	// konnectivity is not shipped, so it is never reported, stamped or not.
	if _, ok := got["konnectivity"]; ok {
		t.Errorf("version --components reports konnectivity = %q, want no row", got["konnectivity"])
	}

	// WithComponentVersions stays an override: a non-empty field replaces the
	// stamped default, an empty field leaves the stamp in place.
	got = runVersionComponents(t, rootConfig{
		displayVersion: "v1.37.1-stratum.0",
		components:     ComponentVersions{Containerd: "9.9.9-override", Konnectivity: "9.9.9-ignored"},
	})
	// The deprecated Konnectivity field is a no-op: its value reaches no row.
	if _, ok := got["konnectivity"]; ok {
		t.Errorf("version --components reports konnectivity = %q for a nonempty ComponentVersions.Konnectivity, want no row", got["konnectivity"])
	}
	if got["containerd"] != "9.9.9-override" {
		t.Errorf("version --components reports containerd = %q, want the WithComponentVersions override", got["containerd"])
	}
	if got["runc"] != "1.91.4" {
		t.Errorf("version --components reports runc = %q, want the stamped default an empty override field leaves", got["runc"])
	}
}

// TestVersionComponents_ReportsTheAddonAndSandboxImages: local-path, pause,
// envoy and the dashboard are images the binary deploys, and each row reads
// the value the deployment itself uses, so a row cannot name a version the
// cluster does not run.
func TestVersionComponents_ReportsTheAddonAndSandboxImages(t *testing.T) {
	oldLocalPath, oldDash, oldSandbox := addons.LocalPathVersion, addons.DashImage, stratumruntime.SandboxImage
	t.Cleanup(func() {
		addons.LocalPathVersion, addons.DashImage, stratumruntime.SandboxImage = oldLocalPath, oldDash, oldSandbox
	})
	addons.LocalPathVersion = "0.91.1"
	addons.DashImage = "registry.example:5000/ske/stratum-dash:v1.91.2-stratum.0"
	stratumruntime.SandboxImage = "registry.example:5000/ske/pause:3.91"

	got := runVersionComponents(t, rootConfig{displayVersion: "v1.37.1-stratum.0"})
	for name, want := range map[string]string{
		"local-path": "0.91.1",
		"pause":      "3.91",
		"dashboard":  "1.91.2-stratum.0",
		"envoy":      addons.EnvoyVersion(),
	} {
		if got[name] != want {
			t.Errorf("version --components reports %s = %q, want %q", name, got[name], want)
		}
	}
	if got["envoy"] == "" || got["envoy"] == "unknown" {
		t.Errorf("version --components reports envoy = %q, want the tag the embedded Cilium manifest pulls", got["envoy"])
	}
}

// imageComponent names, for every image build/images.txt pins, the row of
// `version --components` that reports its version. An image with a version of
// its own has a row of its own. An image released together with another shares
// that one's row, and the test below holds the two to one version.
var imageComponent = map[string]string{
	// The three control-plane images are one Kubernetes release.
	"kube-apiserver":          "kubernetes",
	"kube-controller-manager": "kubernetes",
	"kube-scheduler":          "kubernetes",
	"etcd":                    "etcd",
	"kube-vip":                "kube-vip",
	"pause":                   "pause",
	"coredns":                 "coredns",
	// The agent and its operator are one Cilium release.
	"cilium":           "cilium",
	"operator-generic": "cilium",
	// Envoy has its own version: the Cilium chart pins it apart from Cilium's.
	"cilium-envoy":           "envoy",
	"local-path-provisioner": "local-path",
	"busybox":                "busybox",
}

// TestVersionComponents_AccountsForEveryPinnedImage: the component list is
// what an operator and an importer read to learn what a release carries, so
// an image added to build/images.txt must not ship unreported. A new image
// fails here until imageComponent says which row reports it.
func TestVersionComponents_AccountsForEveryPinnedImage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "build", "images.txt"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]bool{}
	for _, c := range StampedComponents() {
		rows[c.Name] = true
	}
	pinned := map[string]bool{}
	rowVersion := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, _, _ := strings.Cut(line, "@")
		ref = ref[strings.LastIndex(ref, "/")+1:]
		image, tag, ok := strings.Cut(ref, ":")
		if !ok {
			t.Fatalf("build/images.txt line %q has no tag", line)
		}
		pinned[image] = true
		row, ok := imageComponent[image]
		if !ok {
			t.Errorf("build/images.txt pins %s, and no row of `version --components` reports it: give it a row in componentRows, or name the row that covers it, in imageComponent", image)
			continue
		}
		if !rows[row] {
			t.Errorf("imageComponent maps %s to the row %q, which `version --components` does not print", image, row)
		}
		tag = strings.TrimPrefix(tag, "v")
		if prev, seen := rowVersion[row]; seen && prev != tag {
			t.Errorf("the row %q covers %s at %s and another image at %s: images that share a row must share a version, so give %s its own row", row, image, tag, prev, image)
		}
		rowVersion[row] = tag
	}
	for image := range imageComponent {
		if !pinned[image] {
			t.Errorf("imageComponent names %s, which build/images.txt no longer pins: remove it", image)
		}
	}
}

func TestImageTag(t *testing.T) {
	for ref, want := range map[string]string{
		"ghcr.io/ctrliq/stratum/pause:3.10.2":           "3.10.2",
		"registry.example:5000/ske/pause:v3.10.2":       "3.10.2",
		"registry.example/ske/pause:3.10.2@sha256:abcd": "3.10.2",
		"registry.example:5000/ske/pause":               "unknown",
		"registry.example/ske/pause:":                   "unknown",
		"unknown":                                       "unknown",
		"":                                              "unknown",
	} {
		if got := imageTag(ref); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", ref, got, want)
		}
	}
}

// runVersionComponents runs `version --components` for one rootConfig and
// returns the reported name/version pairs. version.go prints with fmt.Print*
// straight to os.Stdout, so the capture swaps os.Stdout for a pipe the way
// TestVersionBuildPrintsTheBuildID does.
func runVersionComponents(t *testing.T, cfg rootConfig) map[string]string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	cmd := newVersionCommand(cfg)
	cmd.SetArgs([]string{"--components"})
	runErr := cmd.Execute()
	w.Close()
	os.Stdout = stdout
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatal(runErr)
	}
	components := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.HasPrefix(line, "  ") {
			components[fields[0]] = fields[1]
		}
	}
	return components
}

func TestRuntimeMismatchWarning(t *testing.T) {
	if w := runtimeMismatchWarning("2.4.1+stratum", "v2.4.1+stratum", "/s"); w != "" {
		t.Errorf("same version warned: %q", w)
	}
	w := runtimeMismatchWarning("v2.3.5+stratum", "v2.4.1+stratum", "/s")
	if strings.Contains(w, "older") {
		t.Errorf("warning %q claims the other containerd is older; only the versions differ", w)
	}
	for _, want := range []string{"v2.4.1+stratum is installed", "reports v2.3.5+stratum", "/s", "another containerd"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q lacks %q", w, want)
		}
	}
}

// TestRuntimeMismatchSilentWithoutARuntime: a node with nothing on the CRI
// socket (or no stratum at all) gets no warning on `version --components`.
func TestRuntimeMismatchSilentWithoutARuntime(t *testing.T) {
	dir := t.TempDir()
	if w := runtimeMismatch(filepath.Join(dir, "none.sock"), filepath.Join(dir, "containerd")); w != "" {
		t.Errorf("warned with no runtime: %q", w)
	}
}
