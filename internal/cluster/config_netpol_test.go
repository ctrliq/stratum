package cluster

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
		{name: "operator off", spec: "  operator: false\n  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n", wantErr: "spec.networkPolicy.defaultDeny needs the operator"},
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
		names[i] = "tenant-" + strings.Repeat("a", 1) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return strings.Join(names, ", ")
}
