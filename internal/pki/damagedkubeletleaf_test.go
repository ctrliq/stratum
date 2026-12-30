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
	// Midway, a lost kubelet-client-ca.crt is not a cluster that never had one.
	for name, reach := range map[string]func(t *testing.T){"trust-both": trustBoth, "issue-new": issueNew} {
		t.Run(name+" without kubelet-client-ca.crt", func(t *testing.T) {
			orig := version.PKIDir
			t.Cleanup(func() { version.PKIDir = orig })
			reach(t)
			if err := os.Remove(path(KubeletClientCAName, "crt")); err != nil {
				t.Fatal(err)
			}
			healthy := readFile(t, path(leaf, "crt"))
			if err := GenerateAll(tHost, tIP, nil); err != nil {
				t.Fatalf("start with nothing to repair: %v", err)
			}
			if string(readFile(t, path(leaf, "crt"))) != string(healthy) {
				t.Fatal("a healthy leaf was reissued")
			}
			refused := func(what string, err error) {
				t.Helper()
				for _, want := range []string{path(KubeletClientCAName, "crt"), "kubelet-client-ca.key", "another control plane"} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("%s = %v; want it to say %q", what, err, want)
					}
				}
			}
			refused("rotate with a healthy leaf", RotateLeaves(tHost, tIP, nil))
			if err := os.WriteFile(path(leaf, "crt"), []byte("not a certificate\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path(leaf, "key")); err != nil {
				t.Fatal(err)
			}
			refused("start with a damaged leaf", GenerateAll(tHost, tIP, nil))
			// Moving the leaf aside must not get it signed by the root either.
			if err := os.Remove(path(leaf, "crt")); err != nil {
				t.Fatal(err)
			}
			refused("start with the leaf moved aside", GenerateAll(tHost, tIP, nil))
			if _, err := os.Stat(path(leaf, "crt")); !os.IsNotExist(err) {
				t.Errorf("the refused leaf was issued: %v", err)
			}
		})
	}
	// remove-ca rewrites the bundle, then removes the key, then the .crt.
	t.Run("interrupted remove-ca finishes", func(t *testing.T) {
		orig := version.PKIDir
		t.Cleanup(func() { version.PKIDir = orig })
		for i, done := range []string{"bundle", "key", "crt"} {
			issueNew(t)
			if err := KubeletClientReAddRoot(); err != nil {
				t.Fatal(err)
			}
			if err := KubeletClientReissueRoot(tHost, tIP, nil); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(KubeletClientBundlePath(), readPKI(t, "ca-bundle.crt"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, ext := range []string{"key", "crt"}[:i] {
				if err := os.Remove(path(KubeletClientCAName, ext)); err != nil {
					t.Fatal(err)
				}
			}
			if err := GenerateAll(tHost, tIP, nil); err != nil {
				t.Fatalf("after the %s: start: %v", done, err)
			}
			if err := RotateLeaves(tHost, tIP, nil); err != nil {
				t.Fatalf("after the %s: rotate: %v", done, err)
			}
			if err := KubeletClientRemoveCA(); err != nil {
				t.Fatalf("after the %s: %v", done, err)
			}
			if ok, err := leafChainsTo(leaf, "ca"); err != nil || !ok {
				t.Errorf("after the %s: leaf signed by the root = %v, %v", done, ok, err)
			}
		}
	})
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
