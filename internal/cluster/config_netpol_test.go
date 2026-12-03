package cluster

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

// spec.networkPolicy is parsed strictly, and every bad value is refused
// naming the field.
func TestLoadConfigValidatesNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		wantErr    string
		want       []string
	}{
		{name: "absent"},
		{name: "empty block", spec: "  networkPolicy: {}\n"},
		{name: "listed", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-b, tenant-a]\n", want: []string{"tenant-a", "tenant-b"}},
		{name: "no namespaces", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: []\n", wantErr: "spec.networkPolicy.defaultDeny.namespaces is empty"},
		{name: "namespaces omitted", spec: "  networkPolicy:\n    defaultDeny: {}\n", wantErr: "spec.networkPolicy.defaultDeny.namespaces is empty"},
		{name: "not a namespace name", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [Tenant_A]\n", wantErr: "spec.networkPolicy.defaultDeny.namespaces[0] \"Tenant_A\" is not a namespace name"},
		{name: "kube-system", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a, kube-system]\n", wantErr: "spec.networkPolicy.defaultDeny.namespaces[1] \"kube-system\" is a system namespace"},
		{name: "kube-node-lease", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [kube-node-lease]\n", wantErr: "is a system namespace"},
		{name: "listed twice", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a, tenant-a]\n", wantErr: "\"tenant-a\" is listed twice"},
		{name: "too many", spec: "  networkPolicy:\n    defaultDeny:\n      namespaces: [" + manyNamespaces(65) + "]\n", wantErr: "has 65 entries; at most 64"},
		{name: "operator off", spec: "  operator: false\n  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n", wantErr: "spec.networkPolicy.defaultDeny needs the operator, which applies the policies; spec.operator is false: set spec.operator: true, or remove defaultDeny"},
		{name: "misspelled key", spec: "  networkPolicy:\n    defaultDenny:\n      namespaces: [tenant-a]\n", wantErr: "defaultDenny"},
		{name: "misspelled nested key", spec: "  networkPolicy:\n    defaultDeny:\n      namespace: [tenant-a]\n", wantErr: "namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("spec:\n"+tc.spec), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("LoadConfig: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			case tc.wantErr == "":
				if got := cfg.DefaultDenyNamespaces(); !slices.Equal(got, tc.want) {
					t.Errorf("DefaultDenyNamespaces() = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func manyNamespaces(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = "tenant-a" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return strings.Join(names, ", ")
}

// A release from before the network policies cleans, on each start, only the
// stack directories it stages itself, and its operator digests every staged
// file under a stack name the cluster's desired record ever held. A settings
// file in a directory of its own would outlive a rollback to such a release
// and stop its operator applying any add-on. So the file is staged where
// those releases clean: the names below are the ones they stage, and must not
// follow stackpath.Bundled when it grows.
func TestTheNetworkPolicySettingsAreStagedWhereEarlierReleasesClean(t *testing.T) {
	cleanedByEarlierReleases := []string{"crds", "node-mark", "cilium", "coredns", "local-path", "dashboard", "runtime-classes"}
	stack, file, ok := strings.Cut(addons.NetworkPolicySettingsFile, "/")
	if !ok || !slices.Contains(cleanedByEarlierReleases, stack) {
		t.Fatalf("the settings are staged as %s: stack %q is not one an earlier release removes stale files from", addons.NetworkPolicySettingsFile, stack)
	}

	withImporterStacks(t, nil)
	st := &NodeState{Role: "controller", NodeIP: "10.0.0.11"}
	cfg := &ClusterConfig{Spec: Spec{NetworkPolicy: &NetworkPolicy{DefaultDeny: &DefaultDeny{Namespaces: []string{"tenant-b", "tenant-a"}}}}}
	if err := writeBundles(cfg, st); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(version.ManifestsDir, stack, file))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(addons.RenderNetworkPolicySettings([]string{"tenant-a", "tenant-b"})) {
		t.Errorf("staged %q, want the settings for tenant-a and tenant-b", got)
	}
	// Always staged, empty when the config sets nothing: the operator's
	// stack holds until it reads the settings.
	if err := writeBundles(&ClusterConfig{}, st); err != nil {
		t.Fatal(err)
	}
	if staged, err := stagedDefaultDenyNamespaces(); err != nil || len(staged) != 0 {
		t.Errorf("with no block, the staged settings list %v, %v", staged, err)
	}
	// The stack's own file is staged beside it, and neither removes the other.
	for _, rel := range []string{"cilium/cilium.yaml", addons.NetworkPolicySettingsFile} {
		if _, ok := stagedStacks(t, version.ManifestsDir)[rel]; !ok {
			t.Errorf("%s is not staged", rel)
		}
	}
}

// Only the operator deletes stratum-default-deny. A restart that removes the
// block and turns the operator off together would leave the deny in force
// with nothing to remove it.
func TestWriteBundlesRefusesTurningTheOperatorOffUnderTheDefaultDeny(t *testing.T) {
	withImporterStacks(t, nil)
	off := false
	st := &NodeState{Role: "controller", NodeIP: "10.0.0.11"}
	noDash := &Dashboard{Enabled: &off}
	denied := &NetworkPolicy{DefaultDeny: &DefaultDeny{Namespaces: []string{"tenant-b", "tenant-a"}}}
	if err := writeBundles(&ClusterConfig{Spec: Spec{Dashboard: noDash, NetworkPolicy: denied}}, st); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(version.ManifestsDir, addons.NetworkPolicySettingsFile))
	if err != nil {
		t.Fatal(err)
	}

	noOperator := &ClusterConfig{Spec: Spec{Operator: &off, Dashboard: noDash}}
	err = writeBundles(noOperator, st)
	if err == nil {
		t.Fatal("the block removed and the operator turned off in one restart was accepted")
	}
	for _, want := range []string{
		"spec.operator: false would leave the default deny in force on tenant-a, tenant-b",
		"with spec.networkPolicy removed and the operator still on",
		"`stratum kubectl get ccnp stratum-default-deny` reports NotFound",
		"then turn the operator off",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(version.ManifestsDir, addons.NetworkPolicySettingsFile)); string(after) != string(before) {
		t.Errorf("the refused start restaged the settings as %q", after)
	}

	// The safe order: the block removed with the operator on, then the
	// operator off.
	if err := writeBundles(&ClusterConfig{Spec: Spec{Dashboard: noDash}}, st); err != nil {
		t.Fatal(err)
	}
	if err := writeBundles(noOperator, st); err != nil {
		t.Errorf("operator off once no default deny is staged: writeBundles = %v", err)
	}

	// A node that never staged the settings has no default deny to leave.
	withImporterStacks(t, nil)
	if err := writeBundles(noOperator, st); err != nil {
		t.Errorf("operator off on a node with nothing staged: writeBundles = %v", err)
	}

	// Settings that cannot be read are no proof that none is in force.
	path := filepath.Join(version.ManifestsDir, addons.NetworkPolicySettingsFile)
	if err := os.WriteFile(path, []byte("data: [not, a, map\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeBundles(noOperator, st); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("operator off over unreadable settings: writeBundles = %v, want a refusal naming %s", err, path)
	}
	if err := writeBundles(&ClusterConfig{Spec: Spec{Dashboard: noDash}}, st); err != nil {
		t.Errorf("with the operator on, unreadable settings are restaged, not refused: %v", err)
	}
}

// Earlier releases left the network-policy stack name free, so a manifest in
// that directory is an administrator's stack. The operator no longer applies
// a file there, so a start refuses, naming it, and leaves it as it was.
func TestWriteBundlesRefusesANetworkPolicyFileItDidNotStage(t *testing.T) {
	for _, file := range []string{"mine.yaml", "mine.yml"} {
		t.Run(file, func(t *testing.T) {
			withImporterStacks(t, nil)
			path := filepath.Join(version.ManifestsDir, addons.NetworkPolicyStack, file)
			mine := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mine\n  namespace: default\n"
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(mine), 0o644); err != nil {
				t.Fatal(err)
			}
			st := &NodeState{Role: "controller", NodeIP: "10.0.0.11"}
			err := writeBundles(&ClusterConfig{}, st)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "a directory of their own") {
				t.Errorf("writeBundles = %v, want a refusal naming %s and the fix", err, path)
			}
			if got, _ := os.ReadFile(path); string(got) != mine {
				t.Errorf("the administrator's file became %q", got)
			}
			if len(stagedStacks(t, version.ManifestsDir)) != 1 {
				t.Errorf("the refused start staged %v beside the administrator's file", sortedStacks(stagedStacks(t, version.ManifestsDir)))
			}

			if err := os.Rename(filepath.Dir(path), filepath.Join(version.ManifestsDir, "my-policies")); err != nil {
				t.Fatal(err)
			}
			if err := writeBundles(&ClusterConfig{}, st); err != nil {
				t.Errorf("with the files moved to a directory of their own: writeBundles = %v", err)
			}
		})
	}

	// A file the operator does not apply is no stack, and an empty directory
	// holds nothing to lose.
	withImporterStacks(t, nil)
	dir := filepath.Join(version.ManifestsDir, addons.NetworkPolicyStack)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeBundles(&ClusterConfig{}, &NodeState{Role: "controller", NodeIP: "10.0.0.11"}); err != nil {
		t.Errorf("a directory with no manifest in it was refused: %v", err)
	}
}

// A spec.networkPolicy key counts whatever its value, null included, since a
// build that predates it refuses the key itself.
func TestHasNetworkPolicyKey(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		want      bool
	}{
		{"block", "spec:\n  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n", true},
		{"empty block", "spec:\n  networkPolicy: {}\n", true},
		{"null", "spec:\n  networkPolicy: null\n", true},
		{"bare", "spec:\n  networkPolicy:\n", true},
		{"other case", "Spec:\n  NetworkPolicy: {}\n", true},
		{"absent", "spec:\n  vip:\n    address: 10.0.0.20\n", false},
		{"elsewhere", "spec:\n  network:\n    networkPolicy: x\n", false},
		{"empty file", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.doc), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := HasNetworkPolicyKey(path); err != nil || got != tc.want {
				t.Errorf("HasNetworkPolicyKey = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if got, err := HasNetworkPolicyKey(filepath.Join(t.TempDir(), "absent.yaml")); err != nil || got {
		t.Errorf("a missing file: %v, %v; want false, nil", got, err)
	}
}
