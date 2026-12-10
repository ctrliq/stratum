package cluster

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/version"
)

func writeConfigFile(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckJoinRoutingMode(t *testing.T) {
	for _, tc := range []struct {
		goos, mode string
		ok         bool
	}{
		{"linux", "", true},
		{"linux", "tunnel", true},
		{"linux", "native", true},
		{"linux", "vxlan", false},
		{"windows", "native", true},
		{"windows", "", false},
		{"windows", "tunnel", false},
		{"windows", "vxlan", false},
	} {
		if err := CheckJoinRoutingMode(tc.goos, tc.mode); (err == nil) != tc.ok {
			t.Errorf("CheckJoinRoutingMode(%q, %q) = %v, want ok=%t", tc.goos, tc.mode, err, tc.ok)
		}
	}
}

// TestWindowsJoinRefusalNamesTheSettingToChange: the refusal is all an
// operator on the Windows node sees, so it names the config field, where it
// is set, and the join line to use afterwards.
func TestWindowsJoinRefusalNamesTheSettingToChange(t *testing.T) {
	for mode, given := range map[string]string{
		"":       "carries no --routing-mode, which is tunnel mode",
		"tunnel": "carries --routing-mode tunnel",
	} {
		err := CheckJoinRoutingMode("windows", mode)
		if err == nil {
			t.Fatalf("a Windows join with --routing-mode %q was accepted", mode)
		}
		for _, want := range []string{given, "spec.network.cilium.routingMode: native", "ipv4NativeRoutingCIDR",
			"every control plane", "stratum token create", "--routing-mode native"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal for --routing-mode %q does not say %q:\n%v", mode, want, err)
			}
		}
	}
	if err := CheckJoinRoutingMode("linux", "vxlan"); err == nil || !strings.Contains(err.Error(), `--routing-mode "vxlan" is not tunnel or native`) {
		t.Errorf("an unknown mode was refused with %v", err)
	}
}

// TestPrepareWorkerRefusesAWindowsJoinToATunnelClusterBeforeTheHost: the
// refusal comes before the join touches the host or the cluster, and a Linux
// worker joins the same cluster as it always did.
func TestPrepareWorkerRefusesAWindowsJoinToATunnelClusterBeforeTheHost(t *testing.T) {
	redirectJoinDirs(t)
	rec := stubJoinHost(t, "win1", "10.80.0.4", []byte("ca"))
	prereqs := 0
	oldPrereqs := hostPrereqs
	hostPrereqs = func(o host.PrereqOptions) error { prereqs++; return oldPrereqs(o) }
	t.Cleanup(func() { hostPrereqs = oldPrereqs })
	oldOS := joinOS
	t.Cleanup(func() { joinOS = oldOS })

	join := WorkerOptions{Server: "https://10.50.0.3:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa", NodeIP: "10.80.0.4"}

	joinOS = "windows"
	_, err := PrepareWorker(t.Context(), join)
	if err == nil || !strings.Contains(err.Error(), "spec.network.cilium.routingMode: native") {
		t.Fatalf("a Windows join to a tunnel-mode cluster returned %v", err)
	}
	if prereqs != 0 || rec.discover != nil {
		t.Errorf("the refused join prepared the host %d time(s) and discovered %v", prereqs, rec.discover)
	}
	if _, err := LoadState(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused join saved node state (load: %v)", err)
	}

	join.RoutingMode = "native"
	if _, err := PrepareWorker(t.Context(), join); err != nil {
		t.Fatalf("a Windows join to a native-routing cluster: %v", err)
	}

	joinOS = "linux"
	for _, mode := range []string{"", "native"} {
		join.RoutingMode = mode
		if _, err := PrepareWorker(t.Context(), join); err != nil {
			t.Errorf("a Linux join with --routing-mode %q: %v", mode, err)
		}
	}
}

// TestWindowsNodeRoutesIsStagedForEveryNode: the setting reaches the nodes as
// the ConfigMap in the staged windows-nodes file, on by default.
func TestWindowsNodeRoutesIsStagedForEveryNode(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		cfg  *ClusterConfig
		want bool
	}{
		"unset": {&ClusterConfig{}, true},
		"false": {&ClusterConfig{Spec: Spec{Network: Network{WindowsNodeRoutes: &off}}}, false},
	} {
		oldManifests := version.ManifestsDir
		version.ManifestsDir = t.TempDir()
		t.Cleanup(func() { version.ManifestsDir = oldManifests })
		st := &NodeState{Role: "controller", Hostname: "cp1", NodeIP: "10.0.0.11"}
		if err := writeBundles(tc.cfg, st); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join(version.ManifestsDir, addons.WindowsNodesFile))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != string(addons.RenderWindowsNodes(tc.want)) {
			t.Errorf("%s: the staged windows-nodes file is not the one rendered for windowsNodeRoutes=%t", name, tc.want)
		}
		if want := addons.NodeRoutesKey + `: "` + strconv.FormatBool(tc.want) + `"`; !strings.Contains(string(got), want) {
			t.Errorf("%s: the staged file does not carry %s", name, want)
		}
	}
}

func TestConfigReadsWindowsNodeRoutes(t *testing.T) {
	for doc, want := range map[string]bool{
		"spec: {}\n": true,
		"spec:\n  network:\n    windowsNodeRoutes: true\n":  true,
		"spec:\n  network:\n    windowsNodeRoutes: false\n": false,
	} {
		c, err := LoadConfig(writeConfigFile(t, doc))
		if err != nil {
			t.Fatalf("%q: %v", doc, err)
		}
		if got := c.WindowsNodeRoutes(); got != want {
			t.Errorf("%q: WindowsNodeRoutes() = %t, want %t", doc, got, want)
		}
	}
	if _, err := LoadConfig(writeConfigFile(t, "spec:\n  network:\n    windowsNodeRoutes: sometimes\n")); err == nil {
		t.Error("a windowsNodeRoutes that is not a bool was accepted")
	}
	for _, v := range []string{"true", "false"} {
		_, err := LoadConfig(writeConfigFile(t, "spec:\n  operator: false\n  network:\n    windowsNodeRoutes: "+v+"\n"))
		if want := "spec.network.windowsNodeRoutes needs the operator, which publishes it to the nodes; spec.operator is false: " +
			"set spec.operator: true, or remove windowsNodeRoutes"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("windowsNodeRoutes: %s without the operator: %v, want a refusal that says %q", v, err, want)
		}
	}
	if _, err := LoadConfig(writeConfigFile(t, "spec:\n  operator: false\n")); err != nil {
		t.Errorf("a file without the operator that leaves windowsNodeRoutes out: %v", err)
	}
	if _, err := LoadWorkerConfig(writeConfigFile(t, "spec:\n  network:\n    windowsNodeRoutes: false\n")); err == nil ||
		!strings.Contains(err.Error(), "spec.network.windowsNodeRoutes") {
		t.Errorf("a worker's file that sets the cluster-wide key was not refused by name: %v", err)
	}
}
