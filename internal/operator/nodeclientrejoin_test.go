package operator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// rejoinCluster is a registered worker w1 whose claim exists, with a rejoin
// CSR a person approved after the pass that made the claim.
func rejoinCluster(t *testing.T, now time.Time, objs ...runtime.Object) *fake.Clientset {
	t.Helper()
	cs := fake.NewSimpleClientset(append([]runtime.Object{nodeCreatedAt("w1", now.Add(-24*time.Hour)),
		joinToken("abc123", now.Add(time.Hour))}, objs...)...)
	reconcileNodeClientCSRs(context.Background(), cs, now)
	if _, err := cs.CertificatesV1().CertificateSigningRequests().Create(context.Background(),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return cs
}

// asInstance runs f as another operator instance's process would.
func asInstance(t *testing.T, instance string, f func()) {
	t.Helper()
	old := rejoinHoldInstance
	rejoinHoldInstance = instance
	defer func() { rejoinHoldInstance = old }()
	f()
}

// The CSR loop runs on every control plane. A pass that listed the claims
// before another instance held and recorded the node reads the claim again
// before it holds, so it does not undo a release made in between.
func TestRejoinHoldIsNotRepeatedByAnOverlappingPass(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	ctx := context.Background()
	csr, err := cs.CertificatesV1().CertificateSigningRequests().Get(ctx, "rejoin", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	slow, err := newNodeClientPass(ctx, cs, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(slow.rejoinHeld["w1"]) != 0 {
		t.Fatalf("the slow pass already lists a hold: %v", slow.rejoinHeld)
	}

	asInstance(t, "other", func() { reconcileNodeClientCSRs(ctx, cs, now) })
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Fatal("the other instance did not hold the node")
	}
	if _, err := k8sutil.ReleaseNode(ctx, cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}

	slow.holdRejoined(ctx, csr, "w1")

	held, n := heldNode(t, cs, "w1")
	if held {
		t.Errorf("a pass that began before the other instance's record held the released node again: %v", n.Spec.Taints)
	}
	if !strings.HasPrefix(n.Annotations[k8sutil.VerifiedAnnotation], "alice@") {
		t.Errorf("verified annotation = %q, want the release's", n.Annotations[k8sutil.VerifiedAnnotation])
	}
}

// A pass that still carries a CSR deleted since it listed them does not hold
// for it: another instance held for it, a release followed, and its record
// was pruned with the CSR when a later one was recorded.
func TestRejoinHoldIsNotPlacedForACSRDeletedSinceThePassListedIt(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	ctx := context.Background()
	csrs := cs.CertificatesV1().CertificateSigningRequests()
	first, err := csrs.Get(ctx, "rejoin", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	slow, err := newNodeClientPass(ctx, cs, now)
	if err != nil {
		t.Fatal(err)
	}

	asInstance(t, "other", func() { reconcileNodeClientCSRs(ctx, cs, now) })
	if err := csrs.Delete(ctx, "rejoin", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := csrs.Create(ctx, rejoinCSR(t, "rejoin2", "w1", now.Add(-30*time.Second), "KubectlApprove"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	asInstance(t, "other", func() { reconcileNodeClientCSRs(ctx, cs, now) })
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin2" {
		t.Fatalf("claim records %q, want only the later CSR", got)
	}
	if _, err := k8sutil.ReleaseNode(ctx, cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}

	slow.holdRejoined(ctx, first, "w1")

	if held, n := heldNode(t, cs, "w1"); held || !strings.HasPrefix(n.Annotations[k8sutil.VerifiedAnnotation], "alice@") {
		t.Errorf("a pass holding a deleted CSR held the released node again: taints %v, verified %q", n.Spec.Taints, n.Annotations[k8sutil.VerifiedAnnotation])
	}
}

// A Node deleted and registered again after the pass listed the Nodes is not
// the one the CSR rejoined, and is not held in its place: neither one made
// after the CSR, nor one the hold's own read no longer finds.
func TestRejoinHoldIsNotPlacedOnAReplacementNode(t *testing.T) {
	now := time.Now()
	nodes := corev1.SchemeGroupVersion.WithResource("nodes")
	for name, tc := range map[string]struct {
		created  time.Time
		atUpdate bool
	}{
		"registered after the CSR, before the hold reads it": {created: now.Add(-time.Second)},
		"registered between the hold's read and its write":   {created: now.Add(-23 * time.Hour), atUpdate: true},
	} {
		cs := rejoinCluster(t, now)
		ctx := context.Background()
		csr, err := cs.CertificatesV1().CertificateSigningRequests().Get(ctx, "rejoin", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		slow, err := newNodeClientPass(ctx, cs, now)
		if err != nil {
			t.Fatal(err)
		}
		replace := func() {
			if err := cs.Tracker().Delete(nodes, "", "w1"); err != nil {
				t.Fatal(err)
			}
			second := nodeCreatedAt("w1", tc.created)
			second.UID = "node-w1-second"
			if err := cs.Tracker().Add(second); err != nil {
				t.Fatal(err)
			}
		}
		if tc.atUpdate {
			replaced := false
			cs.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				if replaced {
					return false, nil, nil
				}
				replaced = true
				replace()
				return true, nil, apierrors.NewConflict(corev1.Resource("nodes"), "w1", errors.New("the object has been modified"))
			})
		} else {
			replace()
		}

		slow.holdRejoined(ctx, csr, "w1")

		if held, n := heldNode(t, cs, "w1"); held || n.UID != "node-w1-second" {
			t.Errorf("%s: the replacement node %s was held: %v", name, n.UID, n.Spec.Taints)
		}
		if got := rejoinRecord(t, cs, "w1"); got != "" {
			t.Errorf("%s: claim records %q for a hold that was not placed", name, got)
		}
	}
}

// One instance places a hold: a hold another instance began is left to it,
// and taken over only once that instance can no longer place it.
func TestRejoinHoldIsLeftToTheInstanceThatBeganIt(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	began, err := beginRejoinHold(context.Background(), cs, "w1", "uid-rejoin", "other", now)
	if err != nil || !began {
		t.Fatalf("beginRejoinHold = %t, %v", began, err)
	}

	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Fatal("a second instance held the node while the first's hold was in progress")
	}

	reconcileNodeClientCSRs(context.Background(), cs, now.Add(rejoinHoldTakeover+time.Second))
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("a hold its instance never finished was not taken over")
	}
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), nodeClientClaimName("w1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Data[rejoinHeldKey] != "uid-rejoin" || cm.Data[rejoinHoldingKey] != "" {
		t.Errorf("claim records held %q and in progress %q, want the hold recorded and ended", cm.Data[rejoinHeldKey], cm.Data[rejoinHoldingKey])
	}
}

// Of two instances that both read the claim without the hold, the one whose
// write loses does not hold; a later pass of its own reads the claim again.
func TestRejoinHoldIsNotPlacedByTheInstanceThatLosesTheClaim(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	lose := true
	cs.PrependReactor("update", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if lose {
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), nodeClientClaimName("w1"), errors.New("changed"))
		}
		return false, nil, nil
	})

	reconcileNodeClientCSRs(context.Background(), cs, now)
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Fatal("the instance whose claim write lost held the node")
	}

	lose = false
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("the next pass did not hold the node")
	}
}

// A hold another instance recorded after this pass listed the CSRs is of a
// CSR this pass never saw. Recording this pass's own hold must keep it, or
// that approval reads as unhandled and its released node is held again.
func TestRejoinHoldRecordKeepsAnotherInstancesLaterRecord(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	recorded := false
	cs.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if recorded {
			return false, nil, nil
		}
		recorded = true
		// Through the tracker: the clientset is locked while a reactor runs.
		later := rejoinCSR(t, "later", "w1", now, "KubectlApprove")
		if err := cs.Tracker().Create(certv1.SchemeGroupVersion.WithResource("certificatesigningrequests"), later, ""); err != nil {
			t.Error(err)
		}
		cms := corev1.SchemeGroupVersion.WithResource("configmaps")
		obj, err := cs.Tracker().Get(cms, metav1.NamespaceSystem, nodeClientClaimName("w1"))
		if err != nil {
			t.Error(err)
			return false, nil, nil
		}
		claim := obj.(*corev1.ConfigMap).DeepCopy()
		claim.Data[rejoinHeldKey] = "uid-later"
		if err := cs.Tracker().Update(cms, claim, metav1.NamespaceSystem); err != nil {
			t.Error(err)
		}
		return false, nil, nil
	})

	reconcileNodeClientCSRs(context.Background(), cs, now)

	if got := rejoinRecord(t, cs, "w1"); got != "uid-later uid-rejoin" {
		t.Fatalf("claim records %q, want the other instance's record kept beside this pass's", got)
	}
	if _, err := k8sutil.ReleaseNode(context.Background(), cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Error("the released node was held again for a CSR another instance had recorded")
	}
}

// A record that cannot list the CSRs drops nothing.
func TestRejoinHoldRecordDropsNothingWithoutACSRList(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	if err := recordRejoinHold(context.Background(), cs, "w1", "uid-gone"); err != nil {
		t.Fatal(err)
	}
	cs.PrependReactor("list", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if err := recordRejoinHold(context.Background(), cs, "w1", "uid-rejoin"); err != nil {
		t.Fatal(err)
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-gone uid-rejoin" {
		t.Errorf("claim records %q, want nothing dropped when the CSRs could not be listed", got)
	}
}

// A node someone already holds keeps that hold's record: the approval is
// recorded as handled, and who held the node and why are left as they were.
func TestRejoinHoldLeavesAnExistingHoldAsItIs(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	if err := k8sutil.HoldNode(context.Background(), cs, "w1", "alice", "replacing a failed GPU", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	reconcileNodeClientCSRs(context.Background(), cs, now)

	held, n := heldNode(t, cs, "w1")
	if !held || !strings.HasPrefix(n.Annotations[k8sutil.HeldAnnotation], "alice@") || n.Annotations[k8sutil.HeldReasonAnnotation] != "replacing a failed GPU" {
		t.Errorf("held %t by %q for %q, want alice's hold left as it was", held, n.Annotations[k8sutil.HeldAnnotation], n.Annotations[k8sutil.HeldReasonAnnotation])
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q, want the approval recorded as handled", got)
	}
}
