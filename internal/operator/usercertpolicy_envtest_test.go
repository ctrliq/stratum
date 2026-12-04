package operator

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"os"
	"strconv"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/usercertpolicy"
)

const tenYears = 10 * 365 * 24 * 60 * 60

func TestUserCertPolicyCapsClientCertificateLifetime(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run `make test-envtest`")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ensure(t, cs)
	const maxSecs = k8sutil.DefaultUserCertMaxSeconds
	awaitClamp(t, cs, maxSecs)

	t.Run("a second Ensure writes nothing", func(t *testing.T) {
		before := userCertPolicyVersions(t, cs)
		ensure(t, cs)
		if after := userCertPolicyVersions(t, cs); after != before {
			t.Errorf("resourceVersions after a second Ensure = %v, want unchanged %v", after, before)
		}
	})

	t.Run("user client requests are signed for at most the maximum", func(t *testing.T) {
		for _, tc := range []struct {
			asked *int32
			want  int32
		}{
			{nil, maxSecs},
			{ptr.To[int32](600), 600},
			{ptr.To[int32](maxSecs), maxSecs},
			{ptr.To[int32](maxSecs + 1), maxSecs},
			{ptr.To[int32](tenYears), maxSecs},
		} {
			got := createCSR(t, cs, certificatesv1.KubeAPIServerClientSignerName, tc.asked)
			if got.Spec.ExpirationSeconds == nil || *got.Spec.ExpirationSeconds != tc.want {
				t.Errorf("asked %v: expirationSeconds = %v, want %d", deref(tc.asked), deref(got.Spec.ExpirationSeconds), tc.want)
			}
		}
	})

	t.Run("kubelet requests are left alone", func(t *testing.T) { assertKubeletRequestsAdmitted(t, cs) })

	t.Run("the ConfigMap sets the maximum", func(t *testing.T) {
		setUserCertMax(t, cs, "604800")
		ensure(t, cs)
		awaitClamp(t, cs, 604800)
	})

	for _, bad := range []string{"thirty days", "300", "2147483648", ""} {
		t.Run("a bad maximum "+strconv.Quote(bad)+" keeps the last good one", func(t *testing.T) {
			setUserCertMax(t, cs, "86400")
			ensure(t, cs)
			awaitClamp(t, cs, 86400)
			setUserCertMax(t, cs, bad)
			if w := ensure(t, cs); w == "" {
				t.Error("Ensure gave no warning")
			}
			awaitClamp(t, cs, 86400)
			assertKubeletRequestsAdmitted(t, cs)
		})
	}

	t.Run("a deleted ConfigMap is recreated with the default", func(t *testing.T) {
		if err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(ctx, k8sutil.UserCertConfigMap, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		ensure(t, cs)
		cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := cm.Data[k8sutil.UserCertMaxKey]; got != strconv.Itoa(maxSecs) {
			t.Errorf("recreated %s = %q, want %d", k8sutil.UserCertMaxKey, got, maxSecs)
		}
		awaitClamp(t, cs, maxSecs)
	})

	t.Run("a deleted policy is restored and follows later changes", func(t *testing.T) {
		if err := cs.AdmissionregistrationV1().MutatingAdmissionPolicies().Delete(ctx, k8sutil.UserCertPolicy, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		awaitClamp(t, cs, 0)
		ensure(t, cs)
		awaitClamp(t, cs, maxSecs)
		setUserCertMax(t, cs, "7200")
		ensure(t, cs)
		awaitClamp(t, cs, 7200)
	})
}

func ensure(t *testing.T, cs kubernetes.Interface) string {
	t.Helper()
	w, err := usercertpolicy.Ensure(t.Context(), cs)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	return w
}

func assertKubeletRequestsAdmitted(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	for _, signer := range []string{certificatesv1.KubeAPIServerClientKubeletSignerName, certificatesv1.KubeletServingSignerName} {
		if got := createCSR(t, cs, signer, nil); got.Spec.ExpirationSeconds != nil {
			t.Errorf("%s: expirationSeconds = %d, want unset", signer, *got.Spec.ExpirationSeconds)
		}
	}
}

func deref(p *int32) any {
	if p == nil {
		return "unset"
	}
	return *p
}

func userCertPolicyVersions(t *testing.T, cs kubernetes.Interface) [3]string {
	t.Helper()
	ctx := t.Context()
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := cs.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := cs.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return [3]string{cm.ResourceVersion, p.ResourceVersion, b.ResourceVersion}
}

func setUserCertMax(t *testing.T, cs kubernetes.Interface, v string) {
	t.Helper()
	cms := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	cm, err := cms.Get(t.Context(), k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[k8sutil.UserCertMaxKey] = v
	if v == "" {
		delete(cm.Data, k8sutil.UserCertMaxKey)
	}
	if _, err := cms.Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// awaitClamp waits out the admission caches until a request without a lifetime gets want; 0 is unset.
func awaitClamp(t *testing.T, cs kubernetes.Interface, want int32) {
	t.Helper()
	var last any
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		csr, err := tryCreateCSR(t, cs, certificatesv1.KubeAPIServerClientSignerName, nil)
		if err == nil && ptr.Deref(csr.Spec.ExpirationSeconds, 0) == want {
			return
		}
		last = err
		if err == nil {
			last = deref(csr.Spec.ExpirationSeconds)
		}
	}
	t.Fatalf("a request without a lifetime never got %d; last: %v", want, last)
}

func createCSR(t *testing.T, cs kubernetes.Interface, signer string, seconds *int32) *certificatesv1.CertificateSigningRequest {
	t.Helper()
	csr, err := tryCreateCSR(t, cs, signer, seconds)
	if err != nil {
		t.Fatalf("create a %s request: %v", signer, err)
	}
	return csr
}

var csrSeq int

func tryCreateCSR(t *testing.T, cs kubernetes.Interface, signer string, seconds *int32) (*certificatesv1.CertificateSigningRequest, error) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "system:node:n1", Organization: []string{"system:nodes"}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	csrSeq++
	usages := []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth}
	if signer == certificatesv1.KubeletServingSignerName {
		usages = []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageServerAuth}
	}
	return cs.CertificatesV1().CertificateSigningRequests().Create(t.Context(), &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "csr-" + strconv.Itoa(csrSeq)},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			SignerName:        signer,
			ExpirationSeconds: seconds,
			Usages:            usages,
		},
	}, metav1.CreateOptions{})
}
