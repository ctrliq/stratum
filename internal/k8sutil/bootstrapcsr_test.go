package k8sutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/version"
)

func kubeletKubeconfigNaming(t *testing.T, cert string) {
	t.Helper()
	config := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: https://127.0.0.1:1\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user:\n    client-certificate: " + cert + "\n    client-key: " + cert + "\n"
	if err := os.WriteFile(filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWaitOwnNodeRegisteredSaysBootstrapHasNotFinished(t *testing.T) {
	for _, c := range []string{"kubeconfig absent", "certificate absent"} {
		t.Run(c, func(t *testing.T) {
			old := version.KubeconfigDir
			version.KubeconfigDir = t.TempDir()
			t.Cleanup(func() { version.KubeconfigDir = old })
			if c == "certificate absent" {
				kubeletKubeconfigNaming(t, filepath.Join(t.TempDir(), "kubelet-client-current.pem"))
			}
			err := WaitOwnNodeRegistered("ubuntu", 10*time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), "TLS bootstrap has not finished") || strings.Contains(err.Error(), "not approved") ||
				strings.Contains(err.Error(), "invalid configuration") || !strings.Contains(err.Error(), "node ubuntu did not register within") {
				t.Fatalf("error = %v, want the wrapped TLS bootstrap message", err)
			}
		})
	}
}

func TestBootstrapClientTakesTheJoinTokenID(t *testing.T) {
	for token, want := range map[string]string{"abcdef.0123456789abcdef": "abcdef", "no-separator": "", ".secret": ""} {
		t.Run(token, func(t *testing.T) {
			old := version.BootstrapKubeconfig
			version.BootstrapKubeconfig = filepath.Join(t.TempDir(), "bootstrap.conf")
			t.Cleanup(func() { version.BootstrapKubeconfig = old })
			config := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:1\ncontexts:\n- name: default\n  context:\n    cluster: c\n    user: tls-bootstrap\ncurrent-context: default\nusers:\n- name: tls-bootstrap\n  user:\n    token: " + token + "\n"
			if err := os.WriteFile(version.BootstrapKubeconfig, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			_, id, err := BootstrapClient()
			if id != want || (want == "") != (err != nil) {
				t.Fatalf("id %q, error %v; want id %q", id, err, want)
			}
		})
	}
}

func TestWaitOwnNodeRegisteredReadsTheCertificateTheKubeconfigNames(t *testing.T) {
	old := version.KubeconfigDir
	version.KubeconfigDir = t.TempDir()
	t.Cleanup(func() { version.KubeconfigDir = old })
	cert := filepath.Join(t.TempDir(), "elsewhere.pem")
	if err := os.WriteFile(cert, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	kubeletKubeconfigNaming(t, cert)
	err := WaitOwnNodeRegistered("ubuntu", 10*time.Millisecond)
	if err == nil || strings.Contains(err.Error(), "TLS bootstrap has not finished") {
		t.Fatalf("error = %v, want a failure other than a missing certificate", err)
	}
}
