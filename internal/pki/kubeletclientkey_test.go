package pki

import (
	"os"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// A start that has nothing to issue must not need kubelet-client-ca.key; one
// that does says which file is missing and where to get it.
func TestGenerateAllNeedsTheKubeletClientKeyOnlyToIssue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reach func(t *testing.T)
	}{
		{"mid-migration", func(t *testing.T) {
			genLegacy(t)
			if err := KubeletClientTrustBoth(true); err != nil {
				t.Fatal(err)
			}
			if err := KubeletClientIssueNew(tHost, tIP, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"split", genInto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := version.PKIDir
			t.Cleanup(func() { version.PKIDir = orig })
			tc.reach(t)
			if err := os.Remove(path(KubeletClientCAName, "key")); err != nil {
				t.Fatal(err)
			}
			if err := GenerateAll(tHost, tIP, nil); err != nil {
				t.Fatalf("start with nothing to repair: %v", err)
			}
			if err := os.WriteFile(path("apiserver-kubelet-client", "key"), readFile(t, path("ca", "key")), 0o600); err != nil {
				t.Fatal(err)
			}
			err := GenerateAll(tHost, tIP, nil)
			if err == nil || !strings.Contains(err.Error(), "kubelet-client-ca.key") || !strings.Contains(err.Error(), "another control plane") {
				t.Fatalf("repair without the CA key = %v; want the key and where to copy it from", err)
			}
		})
	}
}
