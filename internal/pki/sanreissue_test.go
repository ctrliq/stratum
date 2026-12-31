package pki

import (
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"slices"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// TestIssueReissuesALeafMissingARequiredSAN: Issue skipped any
// leaf that existed, so a cluster created with a custom service CIDR kept an
// apiserver.crt without its Service IP across the upgrade that fixed the spec.
// An existing leaf that lacks a required SAN is reissued now; one that covers
// the spec, a superset included, is left byte-for-byte alone.
func TestIssueReissuesALeafMissingARequiredSAN(t *testing.T) {
	orig := version.PKIDir
	version.PKIDir = t.TempDir()
	t.Cleanup(func() { version.PKIDir = orig })
	ca, err := EnsureCA("ca", "stratum-ca")
	if err != nil {
		t.Fatal(err)
	}
	spec := CertSpec{Name: "apiserver", CN: "kube-apiserver", DNS: []string{"kubernetes"},
		IPs: []string{"10.96.0.1", "127.0.0.1"}, ServerAuth: true}
	if err := ca.Issue(spec); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path("apiserver", "crt"))

	// Same spec on restart: no churn.
	if err := ca.Issue(spec); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, readFile(t, path("apiserver", "crt"))) {
		t.Fatal("a leaf that already covers its spec was reissued")
	}

	// The spec now needs the custom Service IP: reissued, and it carries it.
	grown := spec
	grown.IPs = []string{"10.43.0.1", "127.0.0.1"}
	if err := ca.Issue(grown); err != nil {
		t.Fatal(err)
	}
	after := readFile(t, path("apiserver", "crt"))
	if slices.Equal(before, after) {
		t.Fatal("a leaf missing a required IP SAN was not reissued")
	}
	if c := parse(t, after); !slices.ContainsFunc(c.IPAddresses, net.ParseIP("10.43.0.1").Equal) {
		t.Errorf("reissued apiserver.crt IPs = %v, want 10.43.0.1 among them", c.IPAddresses)
	}

	// A SAN that drops out of the spec does not churn it: a superset is fine.
	shrunk := grown
	shrunk.IPs = []string{"127.0.0.1"}
	if err := ca.Issue(shrunk); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(after, readFile(t, path("apiserver", "crt"))) {
		t.Error("a leaf that is a superset of its spec was reissued")
	}

	// An unreadable existing leaf is an error, never a silent overwrite.
	if err := os.WriteFile(path("apiserver", "crt"), []byte("not a certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ca.Issue(spec); err == nil {
		t.Error("a corrupt existing apiserver.crt was silently accepted or overwritten")
	}
}

func readFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func parse(t *testing.T, pemBytes []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(pemBytes)
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A control plane that an earlier release brought up on a mixed-case hostname
// holds a kubelet leaf for system:node:HK-k8s-ctrl-01, which its kubelet,
// registering hk-k8s-ctrl-01, could never use. Run again under the lowercased
// name, the leaf no longer covers its spec's DNS SAN and is reissued for the
// name the kubelet registers, so the node recovers without removing its PKI.
func TestIssueReissuesAKubeletLeafIssuedForAMixedCaseName(t *testing.T) {
	orig := version.PKIDir
	version.PKIDir = t.TempDir()
	t.Cleanup(func() { version.PKIDir = orig })
	ca, err := EnsureCA("ca", "stratum-ca")
	if err != nil {
		t.Fatal(err)
	}
	kubeletSpec := func(host string) CertSpec {
		for _, s := range LeafSpecs(host, "10.0.0.11", nil) {
			if s.Name == "kubelet" {
				return s
			}
		}
		t.Fatal("LeafSpecs issues no kubelet leaf")
		return CertSpec{}
	}
	if err := ca.Issue(kubeletSpec("HK-k8s-ctrl-01")); err != nil {
		t.Fatal(err)
	}
	if err := ca.Issue(kubeletSpec("hk-k8s-ctrl-01")); err != nil {
		t.Fatal(err)
	}
	c := parse(t, readFile(t, path("kubelet", "crt")))
	if c.Subject.CommonName != "system:node:hk-k8s-ctrl-01" || !slices.Contains(c.DNSNames, "hk-k8s-ctrl-01") {
		t.Errorf("kubelet.crt is for %q with DNS %v; want it reissued for system:node:hk-k8s-ctrl-01", c.Subject.CommonName, c.DNSNames)
	}
}

// A crash between the .crt and .key renames of a reissue leaves a new
// certificate beside the old key, with SANs that still match the spec. Issue
// reissues that pair; a matching one is left alone.
func TestIssueReissuesALeafWhoseKeyDoesNotMatch(t *testing.T) {
	orig := version.PKIDir
	version.PKIDir = t.TempDir()
	t.Cleanup(func() { version.PKIDir = orig })
	ca, err := EnsureCA("ca", "stratum-ca")
	if err != nil {
		t.Fatal(err)
	}
	spec := CertSpec{Name: "apiserver", CN: "kube-apiserver", DNS: []string{"kubernetes"}, ServerAuth: true}
	if err := ca.Issue(spec); err != nil {
		t.Fatal(err)
	}
	oldKey := readFile(t, path("apiserver", "key"))
	if err := ca.Reissue(spec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path("apiserver", "key"), oldKey, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ca.Issue(spec); err != nil {
		t.Fatal(err)
	}
	if !keyMatches(path("apiserver", "crt"), path("apiserver", "key")) {
		t.Fatal("a leaf whose key does not match its certificate was not reissued")
	}

	crt, key := readFile(t, path("apiserver", "crt")), readFile(t, path("apiserver", "key"))
	if err := ca.Issue(spec); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(crt, readFile(t, path("apiserver", "crt"))) || !slices.Equal(key, readFile(t, path("apiserver", "key"))) {
		t.Error("a matching pair was reissued")
	}
}

// Between issue-new and drop-root the trust bundle still carries the root, so a
// leaf chosen from the bundle would be root-signed. A repair keeps the CA that
// signed the leaf: peers that already dropped the root would reject it.
func TestGenerateAllRepairKeepsTheLeafSigner(t *testing.T) {
	for _, tc := range []struct {
		name, ca string
		leaves   []string
		reach    func(t *testing.T) error
	}{
		{"etcd", EtcdCAName, []string{"etcd", "apiserver-etcd-client"}, func(t *testing.T) error {
			unmigratedNode(t)
			if err := MigrateEtcdTrustBoth(true); err != nil {
				return err
			}
			return MigrateEtcdIssueNew(tHost, tIP, nil)
		}},
		{"kubelet client", KubeletClientCAName, []string{"apiserver-kubelet-client"}, func(t *testing.T) error {
			genLegacy(t)
			if err := KubeletClientTrustBoth(true); err != nil {
				return err
			}
			return KubeletClientIssueNew(tHost, tIP, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := version.PKIDir
			t.Cleanup(func() { version.PKIDir = orig })
			if err := tc.reach(t); err != nil {
				t.Fatal(err)
			}
			for _, leaf := range tc.leaves {
				if err := os.WriteFile(path(leaf, "key"), readFile(t, path("ca", "key")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := GenerateAll(tHost, tIP, nil); err != nil {
				t.Fatal(err)
			}
			for _, leaf := range tc.leaves {
				if !keyMatches(path(leaf, "crt"), path(leaf, "key")) {
					t.Errorf("%s was not repaired", leaf)
				}
				if ok, err := leafChainsTo(leaf, tc.ca); err != nil || !ok {
					t.Errorf("repaired %s signed by %s = %v, %v; want true", leaf, tc.ca, ok, err)
				}
			}
		})
	}
}
