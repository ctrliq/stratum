package pki

import (
	"os"
	"slices"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// A sign-new that stops between the root and the kubelet-client CA of a split
// node is finished by running it again, with nothing left staged.
func TestFinishPromotionPromotesTheSplitKubeletClientCA(t *testing.T) {
	// failsOn stops PromoteCA on an unreadable live key, then restores it.
	failsOn := func(name string) func(t *testing.T) {
		return func(t *testing.T) {
			key := path(name, "key")
			old := readFile(t, key)
			// A symlink loop fails to read for any user.
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(key, key); err != nil {
				t.Fatal(err)
			}
			if err := PromoteCA(); err == nil {
				t.Fatalf("PromoteCA went ahead with an unreadable %s.key", name)
			}
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(key, old, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	rootOnly := func(t *testing.T) {
		if err := promotePair("ca"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		stop func(t *testing.T)
	}{
		{"stopped after the root", rootOnly},
		{"unreadable front-proxy-ca.key", failsOn("front-proxy-ca")},
		{"unreadable kubelet-client-ca.key", failsOn(KubeletClientCAName)},
		{"kubelet bundle lacks the staged CA", func(t *testing.T) {
			rootOnly(t)
			if err := WriteCABundle(KubeletClientBundleBase, KubeletClientCAName); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := version.PKIDir
			t.Cleanup(func() { version.PKIDir = orig })
			genInto(t)
			if err := RotateCAMaterial(false); err != nil {
				t.Fatal(err)
			}
			staged := loadCert(t, KubeletClientCAName+"-new")
			tc.stop(t)
			if !SignNewResumable() {
				t.Fatal("SignNewResumable = false")
			}
			if err := FinishPromotion(); err != nil {
				t.Fatal(err)
			}
			if left := CAStagedFiles(); len(left) != 0 {
				t.Errorf("left staged: %v", left)
			}
			if !loadCert(t, KubeletClientCAName).Equal(staged) || !keyMatches(path(KubeletClientCAName, "crt"), path(KubeletClientCAName, "key")) {
				t.Error("the live kubelet-client CA pair is not the staged one")
			}
			if err := RotateLeaves(tHost, tIP, nil); err != nil {
				t.Fatal(err)
			}
			if err := loadCert(t, "apiserver-kubelet-client").CheckSignatureFrom(staged); err != nil {
				t.Errorf("apiserver-kubelet-client is not signed by the new kubelet-client CA: %v", err)
			}
			kubelet := loadBundle(t, KubeletClientBundleBase)
			if !slices.ContainsFunc(kubelet, staged.Equal) {
				t.Error("the kubelet does not trust the new kubelet-client CA")
			}
			if err := FinalizeCA(); err != nil {
				t.Fatal(err)
			}
			assertSplit(t, "finalize")
		})
	}
}
