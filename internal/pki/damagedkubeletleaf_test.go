package pki

import (
	"os"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// A damaged apiserver-kubelet-client.crt with no key names no signer. It is
// replaced where only one CA can have signed it, and refused midway through the
// migration, where either could have.
func TestGenerateAllDamagedKubeletClientLeafWithoutKey(t *testing.T) {
	const leaf = "apiserver-kubelet-client"
	trustBoth := func(t *testing.T) {
		genLegacy(t)
		if err := KubeletClientTrustBoth(true); err != nil {
			t.Fatal(err)
		}
	}
	issueNew := func(t *testing.T) {
		trustBoth(t)
		if err := KubeletClientIssueNew(tHost, tIP, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []struct {
		name   string
		reach  func(t *testing.T)
		signer string // "" where the start must refuse
	}{
		{"not migrated", genLegacy, "ca"},
		{"trust-both", trustBoth, ""},
		{"issue-new", issueNew, ""},
		{"split", genInto, KubeletClientCAName},
	} {
		for damage, content := range map[string]string{"junk": "not a certificate\n", "empty": ""} {
			t.Run(state.name+"/"+damage, func(t *testing.T) {
				orig := version.PKIDir
				t.Cleanup(func() { version.PKIDir = orig })
				state.reach(t)
				if err := os.WriteFile(path(leaf, "crt"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path(leaf, "key")); err != nil {
					t.Fatal(err)
				}
				err := GenerateAll(tHost, tIP, nil)
				if state.signer == "" {
					for _, want := range []string{path(leaf, "crt"), "move it aside", "migrate-kubelet-client-ca --cluster --yes"} {
						if err == nil || !strings.Contains(err.Error(), want) {
							t.Fatalf("start = %v; want it to say %q", err, want)
						}
					}
					if got := string(readFile(t, path(leaf, "crt"))); got != content {
						t.Error("the refused leaf was rewritten")
					}
					// The first step it gives gets the node starting again.
					if err := os.Remove(path(leaf, "crt")); err != nil {
						t.Fatal(err)
					}
					if err := GenerateAll(tHost, tIP, nil); err != nil {
						t.Fatalf("start with the leaf moved aside: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := leafChainsTo(leaf, state.signer); err != nil || !ok || !keyMatches(path(leaf, "crt"), path(leaf, "key")) {
					t.Errorf("repaired leaf signed by %s = %v, %v", state.signer, ok, err)
				}
				// certs rotate takes the same signer, so it repairs it too.
				if err := os.WriteFile(path(leaf, "crt"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := RotateLeaves(tHost, tIP, nil); err != nil {
					t.Fatalf("rotate: %v", err)
				}
				if ok, err := leafChainsTo(leaf, state.signer); err != nil || !ok {
					t.Errorf("rotated leaf signed by %s = %v, %v", state.signer, ok, err)
				}
			})
		}
	}
	// Losing the CA key must never move the leaf back to the root.
	t.Run("issue-new without kubelet-client-ca.key", func(t *testing.T) {
		orig := version.PKIDir
		t.Cleanup(func() { version.PKIDir = orig })
		issueNew(t)
		before := readFile(t, path(leaf, "crt"))
		for _, f := range []string{path(KubeletClientCAName, "key"), path(leaf, "key")} {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		err := GenerateAll(tHost, tIP, nil)
		if err == nil || !strings.Contains(err.Error(), "kubelet-client-ca.key") {
			t.Fatalf("start = %v; want it to name the missing key", err)
		}
		if string(readFile(t, path(leaf, "crt"))) != string(before) {
			t.Error("the leaf was reissued")
		}
	})
}
