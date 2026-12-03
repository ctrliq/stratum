package operator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// rejoinCSR is a bootstrap CSR for node, created at created and carrying an
// approval with reason, or no decision when reason is empty.
func rejoinCSR(t *testing.T, name, node string, created time.Time, reason string) *certv1.CertificateSigningRequest {
	t.Helper()
	c := bootstrapCSR(name, "system:bootstrap:abc123", nodeClientUsages, nodeClientPEM(t, "system:node:"+node, []string{"system:nodes"}, nil))
	c.UID = types.UID("uid-" + name)
	c.CreationTimestamp = metav1.NewTime(created)
	if reason != "" {
		c.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Reason: reason}}
	}
	return c
}

func nodeCreatedAt(name string, created time.Time) *corev1.Node {
	n := makeNode(name, "10.0.0.5", name)
	n.UID = types.UID("node-" + name)
	n.CreationTimestamp = metav1.NewTime(created)
	return n
}

func heldNode(t *testing.T, cs *fake.Clientset, name string) (held bool, n *corev1.Node) {
	t.Helper()
	n, err := cs.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, taint := range n.Spec.Taints {
		if taint.Key == k8sutil.UnverifiedTaint && taint.Value == "true" && taint.Effect == corev1.TaintEffectNoSchedule {
			return true, n
		}
	}
	return false, n
}

func rejoinRecord(t *testing.T, cs *fake.Clientset, node string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), nodeClientClaimName(node), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data[rejoinHeldKey]
}

// A person approving a bootstrap CSR for a name that is registered is a
// reinstalled node rejoining: it is held once, and a release is not undone
// while the CSR is still there.
func TestApprovedRejoinHoldsTheNodeOnce(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"))

	reconcileNodeClientCSRs(context.Background(), cs, now)

	held, n := heldNode(t, cs, "w1")
	if !held {
		t.Fatalf("the rejoined node was not held: taints %v", n.Spec.Taints)
	}
	if got := n.Annotations[k8sutil.HeldAnnotation]; !strings.HasPrefix(got, rejoinHoldActor+"@") {
		t.Errorf("held annotation = %q, want it to name %s", got, rejoinHoldActor)
	}
	if got := n.Annotations[k8sutil.HeldReasonAnnotation]; !strings.Contains(got, "CSR rejoin") {
		t.Errorf("held reason = %q, want it to name the CSR", got)
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q, want the CSR's UID", got)
	}

	if _, err := k8sutil.ReleaseNode(context.Background(), cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Error("a released node was held again for the same CSR")
	}
}

// Only an approval by hand of a CSR made while its node was registered is a
// rejoin. Every other bootstrap CSR leaves its node as it is.
func TestOnlyAnApprovedRejoinIsHeld(t *testing.T) {
	now := time.Now()
	for name, csr := range map[string]*certv1.CertificateSigningRequest{
		"approved by the operator":  rejoinCSR(t, "c", "w1", now.Add(-time.Minute), nodeClientApproveReason),
		"the join that registered":  rejoinCSR(t, "c", "w1", now.Add(-25*time.Hour), "KubectlApprove"),
		"made as the Node was":      rejoinCSR(t, "c", "w1", now.Add(-24*time.Hour), "KubectlApprove"),
		"still pending":             rejoinCSR(t, "c", "w1", now.Add(-time.Minute), ""),
		"another node's":            rejoinCSR(t, "c", "w2", now.Add(-time.Minute), "KubectlApprove"),
		"denied after its approval": denied(rejoinCSR(t, "c", "w1", now.Add(-time.Minute), "KubectlApprove")),
	} {
		t.Run(name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)), csr)
			reconcileNodeClientCSRs(context.Background(), cs, now)
			if held, n := heldNode(t, cs, "w1"); held {
				t.Errorf("the node was held: taints %v, reason %q", n.Spec.Taints, n.Annotations[k8sutil.HeldReasonAnnotation])
			}
			if got := rejoinRecord(t, cs, "w1"); got != "" {
				t.Errorf("claim records a hold for %q", got)
			}
		})
	}
}

func denied(c *certv1.CertificateSigningRequest) *certv1.CertificateSigningRequest {
	c.Status.Conditions = append(c.Status.Conditions, certv1.CertificateSigningRequestCondition{Type: certv1.CertificateDenied})
	return c
}

// Two approved CSRs for one name are each held for once; neither makes the
// other look new again, and the record drops the CSRs that are gone.
func TestRejoinHoldRecordsEveryLiveCSR(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "first", "w1", now.Add(-2*time.Minute), "KubectlApprove"),
		rejoinCSR(t, "second", "w1", now.Add(-time.Minute), "KubectlApprove"))

	reconcileNodeClientCSRs(context.Background(), cs, now)
	if got := strings.Fields(rejoinRecord(t, cs, "w1")); len(got) != 2 {
		t.Fatalf("claim records %v, want both CSRs", got)
	}
	if _, err := k8sutil.ReleaseNode(context.Background(), cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Fatal("a released node was held again by a CSR it was already held for")
	}

	if err := cs.CertificatesV1().CertificateSigningRequests().Delete(context.Background(), "first", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CertificatesV1().CertificateSigningRequests().Create(context.Background(),
		rejoinCSR(t, "third", "w1", now.Add(time.Minute), "KubectlApprove"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(2*time.Minute))
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("a later rejoin of the same name was not held")
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-second uid-third" {
		t.Errorf("claim records %q, want the two CSRs that exist", got)
	}
}

// A hold that fails is not recorded, so the next pass tries it again.
func TestRejoinHoldIsRetriedUntilItLands(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"))
	fail := true
	cs.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})

	reconcileNodeClientCSRs(context.Background(), cs, now)
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Fatal("the node was held although its update failed")
	}
	if got := rejoinRecord(t, cs, "w1"); got != "" {
		t.Fatalf("claim records %q for a hold that failed", got)
	}

	fail = false
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("the next pass did not hold the node")
	}
}
