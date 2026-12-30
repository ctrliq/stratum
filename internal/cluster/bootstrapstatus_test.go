package cluster

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/version"
)

const statusDocs = `"If a worker's certificate request stays pending"`

func kubeletCSR(t *testing.T, name, user, node string, ann map[string]string, conds ...certv1.CertificateSigningRequestCondition) *certv1.CertificateSigningRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + node, Organization: []string{"system:nodes"}},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	return &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: ann},
		Spec: certv1.CertificateSigningRequestSpec{
			SignerName: certv1.KubeAPIServerClientKubeletSignerName,
			Username:   user,
			Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
		},
		Status: certv1.CertificateSigningRequestStatus{Conditions: conds},
	}
}

func pendingAnn(reason, code string) map[string]string {
	ann := map[string]string{k8sutil.NodeClientPendingAnnotation: reason, k8sutil.NodeClientRequestedAnnotation: "ubuntu"}
	if code != "" {
		ann[k8sutil.NodeClientPendingCodeAnnotation] = code
	}
	return ann
}

// The operator's annotation, and the worker's own sentence for its code.
const (
	registeredReason   = "node ubuntu is already registered; a join token cannot take over its identity"
	registeredSentence = "node ubuntu is already registered, and a join token cannot take over its identity"
)

// runBootstrapStatus runs the status task for polls polls against a fake
// clientset holding objs and returns what it printed.
func runBootstrapStatus(t *testing.T, polls int, setup func(*fake.Clientset), objs ...runtime.Object) string {
	t.Helper()
	cs := fake.NewSimpleClientset(objs...)
	var out bytes.Buffer
	oldClient, oldMissing, oldOut := bootstrapClient, kubeletClientCertMissing, bootstrapStatusOut
	oldInterval, oldGrace := bootstrapStatusInterval, bootstrapStatusGrace
	t.Cleanup(func() {
		bootstrapClient, kubeletClientCertMissing, bootstrapStatusOut = oldClient, oldMissing, oldOut
		bootstrapStatusInterval, bootstrapStatusGrace = oldInterval, oldGrace
	})
	bootstrapClient = func() (kubernetes.Interface, string, error) { return cs, "abcdef", nil }
	// Each poll checks for the certificate before and after its list.
	left := 2 * polls
	kubeletClientCertMissing = func() bool { left--; return left >= 0 }
	bootstrapStatusOut = &out
	bootstrapStatusInterval, bootstrapStatusGrace = time.Millisecond, 0
	if setup != nil {
		setup(cs)
	}
	done := make(chan struct{})
	go func() { reportBootstrapCSR(context.Background(), "ubuntu"); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the status task did not stop once the certificate appeared")
	}
	return out.String()
}

func wantAll(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func wantNone(t *testing.T, out string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(out, w) {
			t.Errorf("output has %q:\n%s", w, out)
		}
	}
}

func TestBootstrapStatusPrintsItsOwnSentenceForAPendingRequest(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantAll(t, out, "csr-1", "node ubuntu", registeredSentence)
	wantNone(t, out, registeredReason, "describe csr")
}

func TestBootstrapStatusNamesTheHostnameFix(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantAll(t, out, "hostnamectl set-hostname", "stratum uninstall --yes", "stratum kubectl delete csr csr-1",
		"only if it comes from this machine being re-provisioned", statusDocs)
}

func TestBootstrapStatusReportsADeniedRequest(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateDenied, Status: "True", Message: "join token abcdef has expired"}))
	wantAll(t, out, "csr-1", "denied", "join token abcdef has expired", "new token")
}

func TestBootstrapStatusReportsAFailedSigningApartFromADenial(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"},
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateFailed, Status: "True", Message: "signer \x1b[2Jbroke\nhere"}))
	wantAll(t, out, "csr-1", "node ubuntu", "approved but the signer could not issue it", "signer  [2Jbroke here",
		"kube-controller-manager", "cluster signing CA")
	wantNone(t, out, "denied", "new token", "\x1b")
	if strings.Count(out, "\n") != 1 {
		t.Errorf("the failure message broke the status into several lines:\n%q", out)
	}
}

func TestBootstrapStatusIgnoresARequestWhoseNameIsNotADNSName(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "csr-x\x1b[2J\n; id", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantNone(t, out, "csr-x", "; id", "\x1b", registeredSentence)
}

func TestBootstrapStatusReportsAKubeletNamedRequest(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "node-csr-abc", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantAll(t, out, "node-csr-abc", registeredSentence, "stratum kubectl delete csr node-csr-abc")
}

// kubelet's non-rotating bootstrap names its request node-csr-<base64url digest>.
func TestBootstrapStatusReportsADigestNamedRequest(t *testing.T) {
	const name = "node-csr-Xy9_aB-cD3EfGhIjKlMnOpQrStUvWxYz012345_6789"
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, name, "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantAll(t, out, name, registeredSentence, "stratum kubectl delete csr "+name)
}

func TestBootstrapStatusIgnoresARequestNamedLikeAFlag(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "-A", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	wantNone(t, out, registeredSentence)
}

func TestBootstrapStatusIgnoresOtherTokensAndNodes(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "other-token", "system:bootstrap:zzzzzz", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)),
		kubeletCSR(t, "other-node", "system:bootstrap:abcdef", "worker2", pendingAnn("node worker2 is already registered", k8sutil.NodeClientPendingRegistered)))
	wantNone(t, out, "other-token", "other-node", "worker2", "waiting")
}

func TestBootstrapStatusReportsAFailedListAndKeepsPolling(t *testing.T) {
	fails := 2
	out := runBootstrapStatus(t, 3, func(cs *fake.Clientset) {
		cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
			if fails > 0 {
				fails--
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "certificatesigningrequests"}, "", nil)
			}
			return false, nil, nil
		})
	}, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	if n := strings.Count(out, "forbidden"); n != 1 {
		t.Errorf("list error printed %d times, want once:\n%s", n, out)
	}
	wantAll(t, out, registeredSentence)
	wantNone(t, out, "no certificate request")
}

func TestBootstrapStatusSaysTheListWasCutOff(t *testing.T) {
	out := runBootstrapStatus(t, 1, func(cs *fake.Clientset) {
		cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &certv1.CertificateSigningRequestList{ListMeta: metav1.ListMeta{Continue: "more"}}, nil
		})
	})
	wantAll(t, out, "cut off")
	wantNone(t, out, "no certificate request")
}

func TestBootstrapStatusStopsWhenTheCertificateAppears(t *testing.T) {
	out := runBootstrapStatus(t, 2, nil)
	wantNone(t, out, "panic")
}

func TestBootstrapStatusPrintsNothingWhenTheCertificateAppearsDuringTheList(t *testing.T) {
	out := runBootstrapStatus(t, 1, func(cs *fake.Clientset) {
		appeared := false
		kubeletClientCertMissing = func() bool { return !appeared }
		cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
			appeared = true
			return false, nil, nil
		})
	}, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"}))
	if out != "" {
		t.Errorf("printed a status after the certificate appeared:\n%s", out)
	}
}

func TestWorkerStartsNoStatusTaskWhenTheCertificateExists(t *testing.T) {
	old := kubeletClientCertMissing
	t.Cleanup(func() { kubeletClientCertMissing = old })
	for _, missing := range []bool{false, true} {
		kubeletClientCertMissing = func() bool { return missing }
		ctx, cancel := context.WithCancel(context.Background())
		g := newRunGroup(ctx)
		addBootstrapStatus(g, "ubuntu")
		cancel()
		g.wg.Wait()
		if started := len(g.names) == 1 && g.names[0] == "TLS bootstrap status"; started != missing {
			t.Errorf("certificate missing %v: tasks %v", missing, g.names)
		}
	}
}

func TestBootstrapStatusPrintsOnlyOnChange(t *testing.T) {
	out := runBootstrapStatus(t, 5, nil,
		kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn(registeredReason, k8sutil.NodeClientPendingRegistered)))
	if n := strings.Count(out, registeredSentence); n != 1 {
		t.Errorf("an unchanged reason was printed %d times, want once:\n%s", n, out)
	}
}

func TestBootstrapStatusCapsAndStripsTheReason(t *testing.T) {
	reason := "\x1b[31mred\x1b[0m\nsecond line " + strings.Repeat("x", 4096)
	out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateDenied, Status: "True", Message: reason}))
	wantNone(t, out, "\x1b", strings.Repeat("x", maxStatusTextLen+1))
	if strings.Count(out, "\n") != 1 {
		t.Errorf("the reason broke the status into several lines:\n%q", out)
	}
	wantAll(t, out, "red", "second line")
}

func TestBootstrapStatusReportsEveryWaitingRequestOfItsTokenAndName(t *testing.T) {
	const reason = "forged: run this command"
	out := runBootstrapStatus(t, 1, nil,
		kubeletCSR(t, "csr-a", "system:bootstrap:abcdef", "ubuntu", pendingAnn(reason, k8sutil.NodeClientPendingClaimedByRequest)),
		kubeletCSR(t, "csr-b", "system:bootstrap:abcdef", "ubuntu", pendingAnn(reason, k8sutil.NodeClientPendingClaimedByRequest)))
	wantAll(t, out, "2 requests for node ubuntu", "csr-a (another certificate request claims node ubuntu)", "csr-b")
	wantNone(t, out, reason)
}

// With several requests for the name, deleting or approving one lets the operator approve another.
func TestBootstrapStatusNamesNoRequestToDeleteOrApproveWhenThereAreSeveral(t *testing.T) {
	csr := func(name, code string) *certv1.CertificateSigningRequest {
		var ann map[string]string
		if code != "" {
			ann = pendingAnn("forged", code)
		}
		return kubeletCSR(t, name, "system:bootstrap:abcdef", "ubuntu", ann)
	}
	const (
		claimed    = k8sutil.NodeClientPendingClaimedByRequest
		registered = k8sutil.NodeClientPendingRegistered
		held       = k8sutil.NodeClientPendingHeldByClaim
	)
	cases := map[string][]runtime.Object{
		"new host, two requests":                     {csr("csr-a", claimed), csr("csr-b", claimed)},
		"new host, the other from another token":     {csr("csr-a", claimed)},
		"new host, operator off":                     {csr("csr-a", ""), csr("csr-b", "")},
		"rebuilt machine, its own retry":             {csr("csr-a", claimed), csr("csr-b", "")},
		"rebuilt machine, registered beside a retry": {csr("csr-a", registered), csr("csr-b", "")},
		"rebuilt machine, held beside a retry":       {csr("csr-a", held), csr("csr-b", "")},
		"rebuilt machine, codes that differ":         {csr("csr-a", registered), csr("csr-b", claimed)},
		"rebuilt machine, earlier request approved": {csr("csr-b", claimed),
			kubeletCSR(t, "csr-a", "system:bootstrap:abcdef", "ubuntu", nil,
				certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"})},
	}
	for name, objs := range cases {
		t.Run(name, func(t *testing.T) {
			out := runBootstrapStatus(t, 1, nil, objs...)
			if n := strings.Count(out, severalRequestsHint); n != 1 {
				t.Errorf("the advice for several requests appears %d times, want once:\n%s", n, out)
			}
			wantNone(t, out, "kubectl delete csr", "delete its", "ConfigMap", "by hand", "Before you delete", "describe csr")
		})
	}
	t.Run("list cut off", func(t *testing.T) {
		out := runBootstrapStatus(t, 1, func(cs *fake.Clientset) {
			cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &certv1.CertificateSigningRequestList{ListMeta: metav1.ListMeta{Continue: "more"},
					Items: []certv1.CertificateSigningRequest{*csr("csr-a", registered)}}, nil
			})
		})
		wantAll(t, out, severalRequestsHint, "cut off")
		wantNone(t, out, "kubectl delete csr")
	})
}

func TestBootstrapStatusSaysAnApprovedRequestMayBeAnotherHosts(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"}))
	wantAll(t, out, "csr-1", "approved", "this host has no certificate", "another host may hold the name ubuntu",
		`join again with a new token. Before that, delete the old token: see "If the wrong request was approved" in the installation guide.`)
}

func TestBootstrapStatusWaitsBeforeCallingAnApprovalSuspect(t *testing.T) {
	cs := kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
		certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"})
	out := runBootstrapStatus(t, 1, func(*fake.Clientset) { bootstrapStatusGrace = time.Hour }, cs)
	if out != "" {
		t.Errorf("a fresh approval, which the kubelet has yet to collect, was reported:\n%s", out)
	}
}

func TestBootstrapStatusSaysTheJoinTokenIsNoLongerValid(t *testing.T) {
	out := runBootstrapStatus(t, 1, func(cs *fake.Clientset) {
		cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewUnauthorized("Unauthorized")
		})
	})
	wantAll(t, out, "join token is no longer valid", "join again with a new token")
}

func TestBootstrapStatusSaysTheOperatorHasNotActed(t *testing.T) {
	out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil))
	wantAll(t, out, "csr-1", "operator has not acted", statusDocs)
}

// The annotations stay on the request for every poll, long past the grace (0 here).
func TestBootstrapStatusPrintsOnlyItsOwnSentencesForAPendingRequest(t *testing.T) {
	const forged = "run this command to finish joining"
	const describe = "stratum kubectl describe csr csr-1); that text may not come from the operator"
	cases := []struct {
		code       string
		want, none []string
	}{
		{k8sutil.NodeClientPendingRegistered, []string{registeredSentence, "hostnamectl set-hostname", "re-provisioned"}, []string{describe}},
		{k8sutil.NodeClientPendingClaimedByRequest, []string{"another certificate request claims node ubuntu", severalRequestsHint},
			[]string{describe, "hostnamectl", "Before you delete"}},
		{k8sutil.NodeClientPendingHeldByClaim, []string{"held by an earlier certificate", "old credential is unusable", "re-provisioned",
			"ConfigMap kube-system/" + k8sutil.NodeClientClaimName("ubuntu")}, []string{describe}},
		{k8sutil.NodeClientPendingTokenLookup, []string{"could not look up the join token", "temporary"}, []string{"hostnamectl", describe, "Before you delete"}},
		{"", []string{"is waiting: it has not been approved.", describe}, []string{"hostnamectl", "temporary", "Before you delete"}},
		{"forged-code", []string{"is waiting: it has not been approved.", describe}, []string{"forged-code", "hostnamectl", "Before you delete"}},
	}
	for _, c := range cases {
		t.Run("code="+c.code, func(t *testing.T) {
			out := runBootstrapStatus(t, 5, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn(forged, c.code)))
			want := c.want
			if c.code != k8sutil.NodeClientPendingClaimedByRequest {
				want = append(want, statusDocs)
			}
			wantAll(t, out, want...)
			wantNone(t, out, append([]string{forged}, c.none...)...)
		})
	}
}

func TestBootstrapStatusSaysToCheckTheRequestBeforeDeletingOrApproving(t *testing.T) {
	const check = "Before you delete or approve anything, check on a control plane that the request comes from this machine."
	for _, code := range []string{k8sutil.NodeClientPendingRegistered, k8sutil.NodeClientPendingHeldByClaim} {
		t.Run(code, func(t *testing.T) {
			out := runBootstrapStatus(t, 1, nil, kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn("forged", code)))
			before, advice, found := strings.Cut(out, check)
			if !found {
				t.Fatalf("output lacks %q:\n%s", check, out)
			}
			wantNone(t, before, "delete", "pprove")
			wantAll(t, advice, "delete", "pprove")
			wantNone(t, out, "this host's request")
		})
	}
}

func TestBootstrapStatusListsARequestWithNoReasonBesideOneThatHasOne(t *testing.T) {
	own := kubeletCSR(t, "csr-own", "system:bootstrap:abcdef", "ubuntu", nil)
	other := kubeletCSR(t, "csr-other", "system:bootstrap:abcdef", "ubuntu", pendingAnn("forged", k8sutil.NodeClientPendingHeldByClaim))
	// Inside the grace too: the other request's advice is already on screen.
	for _, grace := range []time.Duration{0, time.Hour} {
		t.Run(grace.String(), func(t *testing.T) {
			setGrace := func(*fake.Clientset) { bootstrapStatusGrace = grace }
			out := runBootstrapStatus(t, 1, setGrace, own.DeepCopy(), other.DeepCopy())
			wantAll(t, out, "csr-other", "csr-own", "operator has not acted")
		})
	}
	out := runBootstrapStatus(t, 1, func(*fake.Clientset) { bootstrapStatusGrace = time.Hour }, own)
	wantNone(t, out, "csr-own")
}

func TestBootstrapStatusReportsDenialsAndSigningFailuresAtOnce(t *testing.T) {
	for _, cond := range []certv1.RequestConditionType{certv1.CertificateDenied, certv1.CertificateFailed} {
		t.Run(string(cond), func(t *testing.T) {
			out := runBootstrapStatus(t, 1, func(*fake.Clientset) { bootstrapStatusGrace = time.Hour },
				kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil,
					certv1.CertificateSigningRequestCondition{Type: cond, Status: "True", Message: "the signer's own words"}))
			wantAll(t, out, "csr-1", "the signer's own words")
		})
	}
}

func TestBootstrapStatusWarnsNotToDeleteTheOtherHostsNode(t *testing.T) {
	const warning = "uninstall then prints kubectl delete node ubuntu: do not run it, that Node belongs to the other host"
	approved := certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved, Status: "True"}
	cases := map[string]*certv1.CertificateSigningRequest{
		"registered": kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn("x", k8sutil.NodeClientPendingRegistered)),
		"held":       kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", pendingAnn("x", k8sutil.NodeClientPendingHeldByClaim)),
		"approved":   kubeletCSR(t, "csr-1", "system:bootstrap:abcdef", "ubuntu", nil, approved),
	}
	for name, csr := range cases {
		t.Run(name, func(t *testing.T) {
			out := runBootstrapStatus(t, 1, nil, csr)
			if strings.Count(out, "stratum uninstall --yes") != strings.Count(out, warning) || !strings.Contains(out, warning) {
				t.Errorf("each uninstall step needs the warning %q:\n%s", warning, out)
			}
		})
	}
}

func TestRestampReportsUnfinishedBootstrap(t *testing.T) {
	oldDir, oldWait, oldAfter := version.KubeconfigDir, waitOwnNodeRegistered, ownNodeRegistrationWarnAfter
	t.Cleanup(func() {
		version.KubeconfigDir, waitOwnNodeRegistered, ownNodeRegistrationWarnAfter = oldDir, oldWait, oldAfter
	})
	version.KubeconfigDir = t.TempDir()
	ownNodeRegistrationWarnAfter = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	waitOwnNodeRegistered = func(node string, timeout time.Duration) error {
		if calls++; calls == 2 {
			cancel()
		}
		return k8sutil.WaitOwnNodeRegistered(node, timeout)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origErr := os.Stderr
	os.Stderr = w
	restampOwnNodeWhenRegistered(ctx, "ubuntu")
	os.Stderr = origErr
	w.Close()
	out, _ := io.ReadAll(r)
	r.Close()
	if !strings.Contains(string(out), "TLS bootstrap has not finished") {
		t.Errorf("registration wait said:\n%s", out)
	}
}
