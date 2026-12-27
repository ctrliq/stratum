package uninstall

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/version"
)

// sharedDirsRun is a worker run whose certs.d and CNI directory are in the
// test's own temporary directory, holding files (path to content).
func sharedDirsRun(t *testing.T, files map[string]string) (certs, cni string, fx *hostEffects) {
	t.Helper()
	_, fx = runNode(t, "worker")
	root := t.TempDir()
	certs, cni = filepath.Join(root, "certs.d"), filepath.Join(root, "net.d")
	fx.certsDir, fx.cniDir, fx.removeEmptyDir = certs, cni, syscall.Rmdir
	for _, d := range []string{certs, cni} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certs, cni, fx
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

const generatedHosts = version.GeneratedMarker + " (source: stratum registries.yaml)\nserver = \"https://quay.io\"\n"

func TestRunRemovesOnlyStratumsRegistryAndCNIFiles(t *testing.T) {
	certs, cni, fx := sharedDirsRun(t, map[string]string{
		"certs.d/quay.io/hosts.toml":        generatedHosts,
		"certs.d/docker.io/hosts.toml":      generatedHosts,
		"certs.d/docker.io/ca.crt":          "a hand-placed CA",
		"certs.d/registry.corp/hosts.toml":  "server = \"https://registry.corp\"\n",
		"net.d/" + host.CiliumCNIConf:       "{}",
		"net.d/10-bridge.conf.cilium_bak":   "{}",
		"net.d/87-podman-bridge.conflist":   "{}",
		"net.d/whereabouts.d/whereabouts.x": "{}",
	})
	var out strings.Builder
	if err := runUninstall(&out, true, fx); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{filepath.Join(certs, "quay.io"), filepath.Join(certs, "docker.io", "hosts.toml"), filepath.Join(cni, host.CiliumCNIConf)} {
		if exists(t, gone) {
			t.Errorf("%s was left behind", gone)
		}
	}
	for _, kept := range []string{
		filepath.Join(certs, "docker.io", "ca.crt"), filepath.Join(certs, "registry.corp", "hosts.toml"),
		filepath.Join(cni, "10-bridge.conf.cilium_bak"), filepath.Join(cni, "87-podman-bridge.conflist"), filepath.Join(cni, "whereabouts.d", "whereabouts.x"),
	} {
		if !exists(t, kept) {
			t.Errorf("%s, which stratum did not write, was removed", kept)
		}
	}
	for _, want := range []string{
		"left " + certs + " in place: stratum did not write what it holds (docker.io, registry.corp)",
		"left " + cni + " in place: stratum did not write what it holds (10-bridge.conf.cilium_bak, 87-podman-bridge.conflist, whereabouts.d)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestRunRemovesTheSharedDirsOnceEmpty(t *testing.T) {
	certs, cni, fx := sharedDirsRun(t, map[string]string{
		"certs.d/quay.io/hosts.toml":  generatedHosts,
		"net.d/" + host.CiliumCNIConf: "{}",
	})
	for range 2 { // the second run finds nothing left and still succeeds
		if err := runUninstall(io.Discard, true, fx); err != nil {
			t.Fatal(err)
		}
		if exists(t, certs) || exists(t, cni) {
			t.Fatal("an empty directory was left behind")
		}
	}
}

func TestRunKeepsASharedDirItCannotRemove(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		why   string // "" is a failure
	}{{syscall.EBUSY, "it is a mount point"}, {syscall.ENOTDIR, "it is not a plain directory"}, {syscall.EIO, ""}} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			certs, _, fx := sharedDirsRun(t, nil)
			fx.removeEmptyDir = func(string) error { return tc.errno }
			var out strings.Builder
			err := runUninstall(&out, true, fx)
			if tc.why == "" {
				if !errors.Is(err, tc.errno) || !strings.Contains(err.Error(), certs) {
					t.Errorf("runUninstall = %v, want the failed rmdir of %s", err, certs)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), "left "+certs+" in place: "+tc.why) {
				t.Errorf("runUninstall = %v, output:\n%s\nwant %q", err, out.String(), tc.why)
			}
		})
	}
}

// Neither directory is a delete target: the delete loop removes its targets
// whole, and the unmount phase detaches every mount below one.
func TestSharedDirsAreNotDeleteTargets(t *testing.T) {
	for _, dir := range []string{version.CertsDir, host.CNIDir} {
		if slices.Contains(Targets(), dir) {
			t.Errorf("Targets() lists %s, which can hold the host's own files", dir)
		}
	}
	items := Preview().Items
	for kind, path := range map[string]string{"registry-config": version.CertsDir, "cni-config": host.CNIDir} {
		if got := previewItemsByKind(items, kind); len(got) != 1 || got[0].Path != path {
			t.Errorf("Preview() items of kind %q = %+v, want one naming %s", kind, got, path)
		}
	}
}

// The agent names its file in the shipped Cilium manifest.
func TestCiliumCNIConfIsTheFileTheManifestNames(t *testing.T) {
	b, err := os.ReadFile("../addons/manifests/cilium-kpr-true.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "write-cni-conf-when-ready: /host" + host.CNIDir + "/" + host.CiliumCNIConf + "\n"; !strings.Contains(string(b), want) {
		t.Errorf("the Cilium manifest lacks %q; uninstall would leave the agent's CNI file behind", want)
	}
}
