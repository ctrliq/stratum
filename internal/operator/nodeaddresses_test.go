package operator

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"net/url"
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
)

const (
	testVIP    = "10.81.0.10"
	testCP     = "10.81.0.11"
	testWorker = "10.81.0.21"
	testOther  = "10.81.0.22"
	testUnheld = "10.81.0.99"
)

func testServingRules(t *testing.T) servingRules {
	t.Helper()
	r, err := newServingRules(testVIP, "10.96.0.0/12,fd00:96::/108", "cluster.local")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// nodeClaim is the name claim the client-certificate pass keeps for a node.
func nodeClaim(node string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: nodeClientClaimName(node), Namespace: metav1.NamespaceSystem,
			Labels: map[string]string{nodeClientClaimLabel: "true"}},
		Data: map[string]string{"nodeName": node, "csrUID": "node/" + node, "csrName": node},
	}
}

func labelledControlPlane(name, ip string) *corev1.Node {
	n := makeNode(name, ip, name)
	n.Labels = map[string]string{k8sutil.ControlPlaneLabel: "true"}
	return n
}

// servingCluster drives the two approval passes every control plane's operator
// runs on its tick, against a cluster of these Nodes.
type servingCluster struct {
	t  *testing.T
	cs *fake.Clientset
	n  int
}

func newServingCluster(t *testing.T, nodes ...*corev1.Node) *servingCluster {
	t.Helper()
	cs := fake.NewSimpleClientset()
	for _, n := range nodes {
		if _, err := cs.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return &servingCluster{t: t, cs: cs}
}

func (c *servingCluster) pass() {
	c.t.Helper()
	reconcileNodeClientCSRs(context.Background(), c.cs, time.Now())
	reconcileServingCSRs(context.Background(), c.cs, testServingRules(c.t))
}

// report replaces the addresses node writes to its own status.
func (c *servingCluster) report(node string, ips ...string) {
	c.t.Helper()
	n, err := c.cs.CoreV1().Nodes().Get(context.Background(), node, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: node}}
	for _, ip := range ips {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
	}
	if _, err := c.cs.CoreV1().Nodes().UpdateStatus(context.Background(), n, metav1.UpdateOptions{}); err != nil {
		c.t.Fatal(err)
	}
}

// ask sends a serving request as node, runs a pass, and returns the condition
// it left ("Approved", "Denied" or "" for pending) and its message.
func (c *servingCluster) ask(node string, dns []string, ips ...string) (string, string) {
	c.t.Helper()
	c.n++
	csr := servingCSR("system:node:"+node, []string{"system:nodes"},
		[]certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageServerAuth}, csrPEM(c.t, "system:node:"+node, dns, ips))
	csr.Name = "csr-" + strings.Repeat("x", c.n)
	csrs := c.cs.CertificatesV1().CertificateSigningRequests()
	if _, err := csrs.Create(context.Background(), csr, metav1.CreateOptions{}); err != nil {
		c.t.Fatal(err)
	}
	c.pass()
	got, err := csrs.Get(context.Background(), csr.Name, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	if len(got.Status.Conditions) == 0 {
		return "", ""
	}
	return string(got.Status.Conditions[0].Type), got.Status.Conditions[0].Message
}

func (c *servingCluster) want(want, why, node string, dns []string, ips ...string) {
	c.t.Helper()
	got, msg := c.ask(node, dns, ips...)
	if got != want || !strings.Contains(msg, why) {
		c.t.Errorf("%s asking for %v %v: %q (%s), want %q (%s)", node, dns, ips, got, msg, want, why)
	}
}

const (
	isApproved = string(certv1.CertificateApproved)
	isDenied   = string(certv1.CertificateDenied)
	isPending  = ""
)

// A worker adds the VIP and a control plane's address to its own Node status
// and asks for a serving certificate for them.
func TestServingRefusesAddressesAWorkerWroteItself(t *testing.T) {
	c := newServingCluster(t, labelledControlPlane("cp1", testCP), makeNode("w1", testWorker, "w1"), makeNode("w2", testOther, "w2"))
	c.want(isApproved, "", "w1", []string{"w1"}, testWorker)

	c.report("w1", testWorker, testVIP, testCP, testOther, testUnheld, "10.96.0.1", "fd00:96::1", "127.0.0.1")
	c.want(isDenied, "the API server's VIP", "w1", nil, testVIP, testCP)
	c.want(isDenied, "recorded for node cp1", "w1", nil, testCP)
	c.want(isDenied, "recorded for node w2", "w1", nil, testOther)
	c.want(isDenied, "not recorded for node w1", "w1", nil, testUnheld)
	c.want(isDenied, "Service range", "w1", nil, "10.96.0.1")
	c.want(isDenied, "Service range", "w1", nil, "fd00:96::1")
	c.want(isDenied, "not an address other hosts", "w1", nil, "127.0.0.1")
	c.want(isDenied, "the API server's VIP", "w1", []string{"w1"}, testWorker, testVIP)
	c.want(isApproved, "", "w1", []string{"w1"}, testWorker)
	c.want(isApproved, "", "w2", []string{"w2"}, testOther)
}

// A denial does not wait for the address to show up in the node's status:
// left pending, an older operator would approve it once it did.
func TestServingDeniesBeforeTheStatusIsWritten(t *testing.T) {
	c := newServingCluster(t, labelledControlPlane("cp1", testCP), makeNode("w1", testWorker, "w1"))
	c.want(isDenied, "the API server's VIP", "w1", nil, testVIP)
	c.want(isDenied, "recorded for node cp1", "w1", nil, testCP)
}

func TestServingRefusesNames(t *testing.T) {
	c := newServingCluster(t, makeNode("w1", testWorker, "w1"), makeNode("w2", testOther, "w2"))
	for _, name := range []string{"kubernetes", "kubernetes.default", "localhost", "w2", "*", "w1.example.com"} {
		c.want(isDenied, "is not the node's name", "w1", []string{"w1", name}, testWorker)
	}
	c.want(isApproved, "", "w1", []string{"W1"}, testWorker)

	// A join token may register a node under any unused name.
	for _, name := range []string{"kubernetes", "kubernetes.default", "x.svc", "x.cluster.local", "cluster.local", "localhost", testVIP} {
		c := newServingCluster(t, makeNode(name, testWorker, name))
		c.want(isDenied, "may answer on", name, []string{name}, testWorker)
	}
}

func TestServingRefusesEmailAndURINames(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tmpl := range []*x509.CertificateRequest{
		{EmailAddresses: []string{"root@w1"}},
		{URIs: []*url.URL{{Scheme: "spiffe", Host: "cluster.local"}}},
	} {
		tmpl.Subject, tmpl.DNSNames = pkix.Name{CommonName: "system:node:w1"}, []string{"w1"}
		der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
		if err != nil {
			t.Fatal(err)
		}
		csr := servingCSR("system:node:w1", []string{"system:nodes"}, []certv1.KeyUsage{certv1.UsageServerAuth},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
		if v, why := servingCSRVerdict(csr, &addressBook{}, testServingRules(t)); v != deny {
			t.Errorf("verdict = %v (%q), want deny", v, why)
		}
	}
}

// The first request a node sends is approved on the pass that first sees its
// Node, whatever its kind.
func TestServingApprovesANodesOwnAddresses(t *testing.T) {
	dual := makeNode("w6", testOther, "w6")
	dual.Status.Addresses = append(dual.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "FD00:81:0::22"})
	c := newServingCluster(t, labelledControlPlane("cp1", testCP), makeNode("cp2", "10.81.0.12", "cp2"), makeNode("w1", testWorker, "w1"), dual)
	c.want(isApproved, "", "w1", []string{"w1"}, testWorker)
	c.want(isApproved, "", "w6", []string{"w6"}, testOther, "fd00:81::22")
	c.want(isApproved, "", "cp1", []string{"cp1"}, testCP)
	// A control plane's kubelet asks before the node is labelled.
	c.want(isApproved, "", "cp2", []string{"cp2"}, "10.81.0.12")
}

func TestServingWaitsForANodeAndItsAddresses(t *testing.T) {
	c := newServingCluster(t)
	c.want(isPending, "", "w1", []string{"w1"}, testWorker)
	if _, err := c.cs.CoreV1().Nodes().Create(context.Background(), makeNode("w1", "", "w1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.want(isPending, "", "w1", []string{"w1"}, testWorker)
	c.report("w1", testWorker)
	c.want(isApproved, "", "w1", []string{"w1"}, testWorker)
	// It no longer reports the address it is recorded with.
	c.report("w1", testUnheld)
	c.want(isPending, "", "w1", []string{"w1"}, testWorker)
}

// The label lands on whichever Node has the name, so it widens nothing.
func TestServingControlPlaneLabelWidensNothing(t *testing.T) {
	c := newServingCluster(t, labelledControlPlane("cp1", testCP), labelledControlPlane("cp2", "10.81.0.12"))
	c.pass()
	c.report("cp2", "10.81.0.12", testVIP, testCP, "10.96.0.1")
	c.want(isDenied, "is not the node's name", "cp2", []string{"kubernetes"})
	c.want(isDenied, "the API server's VIP", "cp2", nil, testVIP)
	c.want(isDenied, "Service range", "cp2", nil, "10.96.0.1")
	c.want(isDenied, "recorded for node cp1", "cp2", nil, testCP)
}

// A node can have its own Node removed and register again. Its record stays.
func TestServingRecordOutlivesTheNode(t *testing.T) {
	c := newServingCluster(t, makeNode("w1", testWorker, "w1"))
	c.want(isApproved, "", "w1", []string{"w1"}, testWorker)
	if err := c.cs.CoreV1().Nodes().Delete(context.Background(), "w1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	c.pass()
	if _, err := c.cs.CoreV1().Nodes().Create(context.Background(), makeNode("w1", testUnheld, "w1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.want(isDenied, "not recorded for node w1", "w1", []string{"w1"}, testUnheld)
}

// An administrator moves a worker by removing the record the refusal names.
func TestServingClearedRecordLetsANodeMove(t *testing.T) {
	c := newServingCluster(t, makeNode("w1", testWorker, "w1"))
	c.pass()
	c.report("w1", testUnheld)
	c.want(isDenied, "remove "+servingAddressesKey+" from ConfigMap kube-system/"+nodeClientClaimName("w1"), "w1", []string{"w1"}, testUnheld)

	client := c.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	claim, err := client.Get(context.Background(), nodeClientClaimName("w1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owner := claim.Data["csrUID"]
	delete(claim.Data, servingAddressesKey)
	if _, err := client.Update(context.Background(), claim, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.want(isApproved, "", "w1", []string{"w1"}, testUnheld)
	if claim, err = client.Get(context.Background(), nodeClientClaimName("w1"), metav1.GetOptions{}); err != nil || claim.Data["csrUID"] != owner {
		t.Errorf("the claim's owner = %q (%v), want it kept as %q", claim.Data["csrUID"], err, owner)
	}
}

// Before its first record, a node's list decides nothing beyond one address
// per family that no other node reports.
func TestServingFirstRecord(t *testing.T) {
	record := func(c *servingCluster, node string) string {
		cm, err := c.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), nodeClientClaimName(node), metav1.GetOptions{})
		if err != nil {
			c.t.Fatal(err)
		}
		return cm.Data[servingAddressesKey]
	}
	t.Run("a list with the VIP or spare addresses is not recorded and blocks nobody", func(t *testing.T) {
		for _, extra := range []string{testVIP, testUnheld} {
			c := newServingCluster(t, makeNode("w1", testWorker, "w1"), makeNode("w2", testOther, "w2"))
			c.report("w1", testWorker, testOther, extra)
			c.want(isPending, "", "w1", []string{"w1"}, testWorker)
			c.want(isApproved, "", "w2", []string{"w2"}, testOther)
			if got := record(c, "w1"); got != "" {
				t.Errorf("w1 recorded with %q", got)
			}
			c.want(isDenied, "recorded for node w2", "w1", nil, testOther)
		}
	})
	t.Run("two workers on one address: neither is recorded", func(t *testing.T) {
		c := newServingCluster(t, makeNode("w1", testOther, "w1"), makeNode("w2", testOther, "w2"))
		c.want(isPending, "", "w1", []string{"w1"}, testOther)
		c.want(isPending, "", "w2", []string{"w2"}, testOther)
	})
	t.Run("a control plane has its address over a worker that lists it", func(t *testing.T) {
		c := newServingCluster(t, makeNode("a1", testCP, "a1"), labelledControlPlane("cp1", testCP))
		c.want(isDenied, "recorded for node cp1", "a1", nil, testCP)
		c.want(isApproved, "", "cp1", []string{"cp1"}, testCP)
	})
	t.Run("a registered control plane has its address before its claim is written", func(t *testing.T) {
		c := newServingCluster(t, makeNode("w1", testCP, "w1"))
		reconcileNodeClientCSRs(context.Background(), c.cs, time.Now())
		if _, err := c.cs.CoreV1().Nodes().Create(context.Background(), labelledControlPlane("cp1", testCP), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		reconcileServingCSRs(context.Background(), c.cs, testServingRules(t))
		if got := record(c, "w1"); got != "" {
			t.Errorf("w1 recorded with %q, which cp1 reports", got)
		}
		c.want(isApproved, "", "cp1", []string{"cp1"}, testCP)
		c.want(isDenied, "recorded for node cp1", "w1", nil, testCP)
	})
	t.Run("an address of a Node that is gone can be used again", func(t *testing.T) {
		c := newServingCluster(t, makeNode("w1", testWorker, "w1"))
		c.pass()
		if err := c.cs.CoreV1().Nodes().Delete(context.Background(), "w1", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.cs.CoreV1().Nodes().Create(context.Background(), makeNode("w9", testWorker, "w9"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		c.want(isApproved, "", "w9", []string{"w9"}, testWorker)
	})
}

// A pass that cannot read the Nodes, the claims, or write a record approves nothing.
func TestServingPassFailsClosed(t *testing.T) {
	for _, tc := range []struct{ verb, resource string }{{"list", "nodes"}, {"list", "configmaps"}, {"update", "configmaps"}} {
		t.Run(tc.verb+" "+tc.resource, func(t *testing.T) {
			c := newServingCluster(t, makeNode("w1", testWorker, "w1"))
			reconcileNodeClientCSRs(context.Background(), c.cs, time.Now())
			c.cs.PrependReactor(tc.verb, tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})
			c.want(isPending, "", "w1", []string{"w1"}, testWorker)
		})
	}
}

func TestNewServingRulesRefusesWhatItCannotRead(t *testing.T) {
	for _, tc := range []struct{ vip, services string }{{"10.81.0", ""}, {"", "10.96.0.0"}, {"", "10.96.0.0/12,"}} {
		if _, err := newServingRules(tc.vip, tc.services, ""); err == nil {
			t.Errorf("newServingRules(%q, %q) gave no error", tc.vip, tc.services)
		}
	}
	r, err := newServingRules("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.reservedAddress(parseAddresses([]string{"10.96.0.1"})[0]) == "" {
		t.Error("no service CIDR leaves the default range unreserved")
	}
}
