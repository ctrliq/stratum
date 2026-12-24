package operator

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/version"
)

// useAPIServerCert points PKIDir at a directory whose apiserver.crt names what
// control plane cp1's does.
func useAPIServerCert(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1),
		DNSNames: []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local", "cp1"}}
	for _, ip := range []string{"10.96.0.1", "127.0.0.1", "10.0.0.1", "10.99.0.100", "fd00::1"} {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	old := version.PKIDir
	version.PKIDir = t.TempDir()
	t.Cleanup(func() { version.PKIDir = old })
	if err := os.WriteFile(filepath.Join(version.PKIDir, "apiserver.crt"),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func controlPlaneNode(name, ip string) *corev1.Node {
	n := makeNode(name, ip, name)
	n.Labels = map[string]string{k8sutil.ControlPlaneLabel: "true"}
	return n
}

func claimOf(node, owner string, created time.Time) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: nodeClientClaimName(node), Namespace: metav1.NamespaceSystem,
			Labels: map[string]string{k8sutil.NodeClaimLabel: "true"}, CreationTimestamp: metav1.NewTime(created)},
		Data: map[string]string{"nodeName": node, "csrName": node, "csrUID": owner},
	}
}

func claimOwner(t *testing.T, cs *fake.Clientset, node string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), nodeClientClaimName(node), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data["csrUID"]
}

// servingRequest is node's own kubelet-serving CSR for the given SANs.
func servingRequest(t *testing.T, node string, dns, ips []string) *certv1.CertificateSigningRequest {
	t.Helper()
	user := "system:node:" + node
	return servingCSR(user, []string{"system:nodes"},
		[]certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageServerAuth}, csrPEM(t, user, dns, ips))
}

func approvedByHand(t *testing.T, name, node string, at time.Time) *certv1.CertificateSigningRequest {
	t.Helper()
	c := bootstrapCSR(name, "system:bootstrap:abc123", nodeClientUsages,
		nodeClientPEM(t, "system:node:"+node, []string{"system:nodes"}, nil))
	c.Status.Conditions = []certv1.CertificateSigningRequestCondition{
		{Type: certv1.CertificateApproved, Reason: "KubectlApprove", LastTransitionTime: metav1.NewTime(at)}}
	return c
}

// A join token takes the name of a control plane that has not joined. The Node
// of that name is labelled a control plane later, and the token's holder lists
// the API server's names in its status. The operator must not approve a serving
// certificate for them.
func TestTokenHeldControlPlaneNameGetsNoAPIServerCertificate(t *testing.T) {
	useAPIServerCert(t)
	ctx, now := context.Background(), time.Now()
	cs := fake.NewSimpleClientset(joinToken("abc123", now.Add(time.Hour)), controlPlaneNode("cp1", "10.0.0.1"),
		bootstrapCSR("squat", "system:bootstrap:abc123", nodeClientUsages,
			nodeClientPEM(t, "system:node:cp2", []string{"system:nodes"}, nil)))
	reconcileNodeClientCSRs(ctx, cs, now)
	if got := approvalOf(t, cs, "squat"); got != certv1.CertificateApproved {
		t.Fatalf("the token's request for an unused name decided %q, want approval", got)
	}

	cp2 := controlPlaneNode("cp2", "10.0.0.2")
	cp2.Status.Addresses = append(cp2.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: "kubernetes"},
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.96.0.1"})
	if err := cs.Tracker().Add(cp2); err != nil {
		t.Fatal(err)
	}
	if err := cs.Tracker().Add(servingRequest(t, "cp2", []string{"kubernetes"}, []string{"10.96.0.1"})); err != nil {
		t.Fatal(err)
	}
	reconcileNodeClientCSRs(ctx, cs, now.Add(30*time.Second))
	reconcileServingCSRs(ctx, cs)
	if got := approvalOf(t, cs, "csr-x"); got != "" {
		t.Fatalf("the serving request for the API server's names decided %q, want it left pending", got)
	}
}

func TestServingVerdictOnTheAPIServersNames(t *testing.T) {
	useAPIServerCert(t)
	now := time.Now()
	nodeOwned := k8sutil.NodeClaimRegisteredOwner("uid-1")
	for _, tc := range []struct {
		name    string
		cp      bool
		owner   string
		dns, ip []string
		want    verdict
		reason  string
	}{
		{"worker, its own name and address", false, "csr-w", []string{"n1"}, []string{"10.0.0.5"}, approve, ""},
		{"worker, service name", false, "csr-w", []string{"n1", "kubernetes"}, nil, pending, "SAN kubernetes is one the API server answers on"},
		{"worker not joined by token, service name", false, nodeOwned, []string{"kubernetes"}, nil, pending, "SAN kubernetes is one the API server answers on"},
		{"worker, other case", false, "csr-w", []string{"Kubernetes.Default"}, nil, pending, "answers on"},
		{"worker, trailing dot", false, "csr-w", []string{"kubernetes.default.svc."}, nil, pending, "answers on"},
		{"worker, wildcard", false, "csr-w", []string{"*.default.svc"}, nil, pending, "wildcard"},
		{"worker, address as a DNS name", false, "csr-w", []string{"10.96.0.1"}, nil, pending, "answers on"},
		{"worker, IPv6 written in full as a DNS name", false, "csr-w", []string{"fd00:0:0:0:0:0:0:1"}, nil, pending, "answers on"},
		{"worker, in-cluster address", false, "csr-w", nil, []string{"10.96.0.1"}, pending, "answers on"},
		{"worker, VIP", false, "csr-w", nil, []string{"10.99.0.100"}, pending, "answers on"},
		{"worker, another control plane's address", false, "csr-w", nil, []string{"10.0.0.3"}, pending, "answers on"},
		{"worker, another control plane's name", false, "csr-w", []string{"cp3"}, nil, pending, "answers on"},
		{"control plane claimed as a registered node", true, nodeOwned, []string{"n1"}, []string{"10.0.0.5"}, approve, ""},
		{"control plane claimed by its join", true, k8sutil.NodeClaimJoinOwner, []string{"n1"}, []string{"10.0.0.5"}, approve, ""},
		{"control plane name held by a token", true, "csr-squat", []string{"n1"}, []string{"10.0.0.5"}, pending, "issued to a join token holds its name"},
		{"control plane claim without an owner", true, "", []string{"n1"}, nil, pending, "issued to a join token holds its name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := makeNode("n1", "10.0.0.5", "n1")
			if tc.cp {
				n = controlPlaneNode("n1", "10.0.0.5")
			}
			for _, d := range tc.dns {
				n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: d})
			}
			for _, ip := range tc.ip {
				n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
			}
			cs := fake.NewSimpleClientset(n, controlPlaneNode("cp3", "10.0.0.3"), claimOf("n1", tc.owner, now))
			got, reason := servingCSRVerdict(context.Background(), cs, servingRequest(t, "n1", tc.dns, tc.ip))
			if got != tc.want || !strings.Contains(reason, tc.reason) {
				t.Errorf("verdict = %v (%q), want %v (%q)", got, reason, tc.want, tc.reason)
			}
		})
	}
}

// What the check cannot read leaves the request pending.
func TestServingVerdictFailsClosedWhenItCannotCheckTheAPIServersNames(t *testing.T) {
	refuse := func(verb, resource string) func(*fake.Clientset) {
		return func(cs *fake.Clientset) {
			cs.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})
		}
	}
	for _, tc := range []struct {
		name string
		node *corev1.Node
		cert []byte
		fail func(*fake.Clientset)
	}{
		{"control plane without a claim", controlPlaneNode("n1", "10.0.0.5"), nil, nil},
		{"unreadable claim", controlPlaneNode("n1", "10.0.0.5"), nil, refuse("get", "configmaps")},
		{"unreadable node list", makeNode("n1", "10.0.0.5", "n1"), nil, refuse("list", "nodes")},
		{"certificate not PEM", makeNode("n1", "10.0.0.5", "n1"), []byte("junk"), nil},
		{"certificate unparseable", makeNode("n1", "10.0.0.5", "n1"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useAPIServerCert(t)
			if tc.cert != nil {
				if err := os.WriteFile(filepath.Join(version.PKIDir, "apiserver.crt"), tc.cert, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cs := fake.NewSimpleClientset(tc.node)
			if tc.fail != nil {
				tc.fail(cs)
			}
			if got, reason := servingCSRVerdict(context.Background(), cs, servingRequest(t, "n1", []string{"n1"}, nil)); got != pending {
				t.Errorf("verdict = %v (%q), want pending", got, reason)
			}
		})
	}
	t.Run("no certificate", func(t *testing.T) {
		useAPIServerCert(t)
		version.PKIDir = t.TempDir()
		cs := fake.NewSimpleClientset(makeNode("n1", "10.0.0.5", "n1"))
		if got, reason := servingCSRVerdict(context.Background(), cs, servingRequest(t, "n1", []string{"n1"}, nil)); got != pending {
			t.Errorf("verdict = %v (%q), want pending", got, reason)
		}
	})
}

// Whose certificate holds a name follows the approvals a person gives.
func TestClaimFollowsTheTokenCertificateApprovedByHand(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	node := makeNode("w1", "10.0.0.5", "w1")
	node.UID = "uid-w1"
	registered := registeredNodeOwner(node)
	for _, tc := range []struct {
		name string
		objs []runtime.Object
		want string
	}{
		{"registered before a pass claimed it", []runtime.Object{approvedByHand(t, "c", "w1", now)}, "csr-c"},
		{"approved after the Node was claimed", []runtime.Object{claimOf("w1", registered, now.Add(-time.Hour)), approvedByHand(t, "c", "w1", now)}, "csr-c"},
		{"approved in the second the Node was claimed", []runtime.Object{claimOf("w1", registered, now), approvedByHand(t, "c", "w1", now)}, "csr-c"},
		{"approved after a control plane's join", []runtime.Object{claimOf("w1", k8sutil.NodeClaimJoinOwner, now.Add(-time.Hour)), approvedByHand(t, "c", "w1", now)}, "csr-c"},
		{"approved before a control plane's join", []runtime.Object{claimOf("w1", k8sutil.NodeClaimJoinOwner, now), approvedByHand(t, "c", "w1", now.Add(-time.Hour))}, k8sutil.NodeClaimJoinOwner},
		{"held by an earlier certificate", []runtime.Object{claimOf("w1", "csr-first", now.Add(-time.Hour)), approvedByHand(t, "c", "w1", now)}, "csr-first"},
		{"no request", nil, registered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(append(tc.objs, node.DeepCopy())...)
			reconcileNodeClientCSRs(context.Background(), cs, now)
			if got := claimOwner(t, cs, "w1"); got != tc.want {
				t.Errorf("claim owner = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOperatorWarnsOnceOfATokenHeldControlPlane(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	now := time.Now()
	cs := fake.NewSimpleClientset(controlPlaneNode("warn-cp", "10.0.0.2"), claimOf("warn-cp", "csr-warn", now),
		controlPlaneNode("good-cp", "10.0.0.3"), claimOf("good-cp", k8sutil.NodeClaimJoinOwner, now),
		makeNode("plain-w", "10.0.0.4", "plain-w"), claimOf("plain-w", "csr-w", now))
	reconcileNodeClientCSRs(context.Background(), cs, now)
	reconcileNodeClientCSRs(context.Background(), cs, now)
	if n := strings.Count(out.String(), "WARN: node warn-cp is a control plane, but a client certificate issued to a join token holds its name"); n != 1 {
		t.Errorf("warned %d times, want once:\n%s", n, out.String())
	}
	if strings.Contains(out.String(), "WARN: node good-cp") || strings.Contains(out.String(), "WARN: node plain-w") {
		t.Errorf("warned of a node no token holds, or that is no control plane:\n%s", out.String())
	}
}

// A join token's request for a name a control plane's join reserved waits, and
// is not told to free the name.
func TestTokenCannotTakeANameAControlPlaneJoinReserved(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	cs := fake.NewSimpleClientset(joinToken("abc123", now.Add(time.Hour)), claimOf("cp2", k8sutil.NodeClaimJoinOwner, now),
		bootstrapCSR("late", "system:bootstrap:abc123", nodeClientUsages,
			nodeClientPEM(t, "system:node:cp2", []string{"system:nodes"}, nil)))
	reconcileNodeClientCSRs(ctx, cs, now)
	if got := approvalOf(t, cs, "late"); got != "" {
		t.Fatalf("the token's request decided %q, want it left pending", got)
	}
	csr, err := cs.CertificatesV1().CertificateSigningRequests().Get(ctx, "late", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	why := csr.Annotations[k8sutil.NodeClientPendingAnnotation]
	if !strings.Contains(why, "belongs to a control plane that joined or is joining under it") || strings.Contains(why, "approve this CSR by hand") {
		t.Errorf("pending reason = %q", why)
	}
}
