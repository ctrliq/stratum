package operator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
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

// operatorPasses runs what a leading operator runs between two ticks: the CSR
// approver every control plane runs, and the leader's rejoin hold.
func operatorPasses(cs *fake.Clientset, now time.Time) {
	reconcileNodeClientCSRs(context.Background(), cs, now)
	reconcileRejoinHolds(context.Background(), cs, now)
}

// A person approving a bootstrap CSR for a name that is registered is a
// reinstalled node rejoining: it is held once, and a release is not undone
// while the CSR is still there.
func TestApprovedRejoinHoldsTheNodeOnce(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"))

	operatorPasses(cs, now)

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
	operatorPasses(cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Error("a released node was held again for the same CSR")
	}
}

// The CSR approver runs on every control plane, so it places no hold: a
// standby's pass over an approved rejoin leaves the node and its claim as
// they are, and the leader's step holds.
func TestRejoinHoldIsPlacedByTheLeaderStepNotTheCSRPass(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(nodeCreatedAt("w1", now.Add(-24*time.Hour)), joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"))

	reconcileNodeClientCSRs(context.Background(), cs, now)
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(30*time.Second))
	if held, n := heldNode(t, cs, "w1"); held {
		t.Fatalf("the CSR pass held the node: %v", n.Spec.Taints)
	}
	if got := rejoinRecord(t, cs, "w1"); got != "" {
		t.Fatalf("the CSR pass recorded a hold for %q", got)
	}

	reconcileRejoinHolds(context.Background(), cs, now.Add(40*time.Second))
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("the leader's step did not hold the node")
	}
}

// The hold is wired into the leader's loop, with the cleanup step Run binds:
// the first pass of a new leader holds an approved rejoin.
func TestLeaderLoopHoldsAnApprovedRejoin(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			runLeaderLoop(ctx, testInterval, false, true, func(context.Context) {}, nil, nil, cleanupStepFor(cs))
		}()
		synctest.Wait()
		cancel()
		<-loopDone
	})
	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Error("the leader loop's first pass did not hold the rejoined node")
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
			operatorPasses(cs, now)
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

	operatorPasses(cs, now)
	if got := strings.Fields(rejoinRecord(t, cs, "w1")); len(got) != 2 {
		t.Fatalf("claim records %v, want both CSRs", got)
	}
	if _, n := heldNode(t, cs, "w1"); !strings.Contains(n.Annotations[k8sutil.HeldReasonAnnotation], "CSR first") {
		t.Errorf("held reason = %q, want the first CSR's hold left as it was by the second", n.Annotations[k8sutil.HeldReasonAnnotation])
	}
	if _, err := k8sutil.ReleaseNode(context.Background(), cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	operatorPasses(cs, now.Add(30*time.Second))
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
	operatorPasses(cs, now.Add(2*time.Minute))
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

	operatorPasses(cs, now)
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Fatal("the node was held although its update failed")
	}
	if got := rejoinRecord(t, cs, "w1"); got != "" {
		t.Fatalf("claim records %q for a hold that failed", got)
	}

	fail = false
	operatorPasses(cs, now.Add(30*time.Second))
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

// A hold survives a change of leader. The leader that placed it stopped
// before it wrote the record; the next leader finds the node held, records
// the approval, and leaves the hold as it was placed. Once recorded, a
// release is not undone by any later leader's pass.
func TestRejoinHoldPlacedByOneLeaderIsRecordedNotRepeatedByTheNext(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	ctx := context.Background()
	stopped := true
	cs.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if stopped {
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})

	reconcileRejoinHolds(ctx, cs, now)
	held, first := heldNode(t, cs, "w1")
	if !held {
		t.Fatal("the first leader did not hold the node")
	}
	if got := rejoinRecord(t, cs, "w1"); got != "" {
		t.Fatalf("claim records %q although the record was never written", got)
	}

	stopped = false
	reconcileRejoinHolds(ctx, cs, now.Add(20*time.Second))
	held, second := heldNode(t, cs, "w1")
	if !held || second.Annotations[k8sutil.HeldAnnotation] != first.Annotations[k8sutil.HeldAnnotation] {
		t.Errorf("held %t, stamped %q, want the first leader's hold %q left as it was",
			held, second.Annotations[k8sutil.HeldAnnotation], first.Annotations[k8sutil.HeldAnnotation])
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Fatalf("claim records %q, want the next leader to record the hold it found", got)
	}

	if _, err := k8sutil.ReleaseNode(ctx, cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	reconcileRejoinHolds(ctx, cs, now.Add(40*time.Second))
	if held, n := heldNode(t, cs, "w1"); held || !strings.HasPrefix(n.Annotations[k8sutil.VerifiedAnnotation], "alice@") {
		t.Errorf("a later leader's pass held the released node again: taints %v, verified %q", n.Spec.Taints, n.Annotations[k8sutil.VerifiedAnnotation])
	}
}

// The CSR approver claims every registered name, but on its own tick. A
// leader's step that runs before it makes the claim itself, as the approver
// would, so the hold neither waits for that pass nor goes unrecorded.
func TestRejoinHoldDoesNotWaitForTheCSRPassToClaimTheName(t *testing.T) {
	now := time.Now()
	node := nodeCreatedAt("w1", now.Add(-24*time.Hour))
	cs := fake.NewSimpleClientset(node, joinToken("abc123", now.Add(time.Hour)),
		rejoinCSR(t, "rejoin", "w1", now.Add(-time.Minute), "KubectlApprove"))

	reconcileRejoinHolds(context.Background(), cs, now)

	if held, _ := heldNode(t, cs, "w1"); !held {
		t.Fatal("the node was not held before the CSR pass had claimed its name")
	}
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(context.Background(), nodeClientClaimName("w1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Data[rejoinHeldKey] != "uid-rejoin" || cm.Data["csrUID"] != registeredNodeOwner(node) {
		t.Errorf("claim owner %q records %q, want the registered Node's claim with the hold recorded", cm.Data["csrUID"], cm.Data[rejoinHeldKey])
	}
	// The approver's next pass reads that claim as its own.
	reconcileNodeClientCSRs(context.Background(), cs, now.Add(10*time.Second))
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q after the CSR pass, want the hold's record kept", got)
	}
}

// A Node deleted and registered again is not the one the CSR rejoined, and is
// not held in its place: neither one made after the CSR, nor one registered
// between the hold's read and its write.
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

		reconcileRejoinHolds(context.Background(), cs, now)

		if held, n := heldNode(t, cs, "w1"); held || n.UID != "node-w1-second" {
			t.Errorf("%s: the replacement node %s was held: %v", name, n.UID, n.Spec.Taints)
		}
		if got := rejoinRecord(t, cs, "w1"); got != "" {
			t.Errorf("%s: claim records %q for a hold that was not placed", name, got)
		}
	}
}

// A record written after this pass read the claim, by a leader that has since
// been replaced, is of a CSR this pass never saw. Recording this pass's own
// hold must keep it, or that approval reads as unhandled and its released
// node is held again.
func TestRejoinHoldRecordKeepsALaterRecord(t *testing.T) {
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

	reconcileRejoinHolds(context.Background(), cs, now)

	if got := rejoinRecord(t, cs, "w1"); got != "uid-later uid-rejoin" {
		t.Fatalf("claim records %q, want the other record kept beside this pass's", got)
	}
	if _, err := k8sutil.ReleaseNode(context.Background(), cs, "w1", "alice", false, now); err != nil {
		t.Fatal(err)
	}
	operatorPasses(cs, now.Add(30*time.Second))
	if held, _ := heldNode(t, cs, "w1"); held {
		t.Error("the released node was held again for a CSR already recorded")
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

	reconcileRejoinHolds(context.Background(), cs, now)

	held, n := heldNode(t, cs, "w1")
	if !held || !strings.HasPrefix(n.Annotations[k8sutil.HeldAnnotation], "alice@") || n.Annotations[k8sutil.HeldReasonAnnotation] != "replacing a failed GPU" {
		t.Errorf("held %t by %q for %q, want alice's hold left as it was", held, n.Annotations[k8sutil.HeldAnnotation], n.Annotations[k8sutil.HeldReasonAnnotation])
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q, want the approval recorded as handled", got)
	}
}

// A hold a person places after the step read the Node is kept too: the step's
// own update conflicts with it, reads it, and leaves it as it was placed.
func TestRejoinHoldLeavesAHoldPlacedWhileItWasHolding(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	raced := false
	cs.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		// Through the tracker: the clientset is locked while a reactor runs.
		held := nodeCreatedAt("w1", now.Add(-24*time.Hour))
		held.Spec.Taints = []corev1.Taint{{Key: k8sutil.UnverifiedTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule}}
		held.Annotations = map[string]string{k8sutil.HeldAnnotation: "alice@now", k8sutil.HeldReasonAnnotation: "replacing a failed GPU"}
		if err := cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), held, ""); err != nil {
			t.Error(err)
		}
		return true, nil, apierrors.NewConflict(corev1.Resource("nodes"), "w1", errors.New("the object has been modified"))
	})

	reconcileRejoinHolds(context.Background(), cs, now)

	held, n := heldNode(t, cs, "w1")
	if !held || n.Annotations[k8sutil.HeldAnnotation] != "alice@now" || n.Annotations[k8sutil.HeldReasonAnnotation] != "replacing a failed GPU" {
		t.Errorf("held %t by %q for %q, want alice's hold left as it was", held, n.Annotations[k8sutil.HeldAnnotation], n.Annotations[k8sutil.HeldReasonAnnotation])
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q, want the approval recorded as handled", got)
	}
}

// A node held when the step read it and released before the step would write
// stays released: the approval is recorded as handled and the release, with
// its verified record, is left as it was made.
func TestRejoinHoldLeavesANodeReleasedAfterItWasReadHeld(t *testing.T) {
	now := time.Now()
	cs := rejoinCluster(t, now)
	released := nodeCreatedAt("w1", now.Add(-24*time.Hour))
	released.Annotations = map[string]string{k8sutil.VerifiedAnnotation: "alice@now"}
	if err := cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), released, ""); err != nil {
		t.Fatal(err)
	}
	read := false
	cs.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if read {
			return false, nil, nil
		}
		read = true
		held := released.DeepCopy()
		held.Spec.Taints = []corev1.Taint{{Key: k8sutil.UnverifiedTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule}}
		held.Annotations = map[string]string{k8sutil.HeldAnnotation: "alice@then", k8sutil.HeldReasonAnnotation: "replacing a failed GPU"}
		return true, held, nil
	})

	reconcileRejoinHolds(context.Background(), cs, now)

	held, n := heldNode(t, cs, "w1")
	if held || n.Annotations[k8sutil.VerifiedAnnotation] != "alice@now" || n.Annotations[k8sutil.HeldAnnotation] != "" {
		t.Errorf("held %t with annotations %v, want alice's release left as it was", held, n.Annotations)
	}
	if got := rejoinRecord(t, cs, "w1"); got != "uid-rejoin" {
		t.Errorf("claim records %q, want the approval recorded as handled", got)
	}
}

// A ConfigMap that carries the claim label under another name, or a claim's
// name for another node, is no claim to either reader.
func TestAForgedNodeClientClaimIsIgnored(t *testing.T) {
	claim := func(name, node string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: metav1.NamespaceSystem,
				Labels: map[string]string{nodeClientClaimLabel: "true"},
			},
			Data: map[string]string{"nodeName": node, "csrUID": "uid-" + node, rejoinHeldKey: "held-" + node},
		}
	}
	unnamed := claim("no-node", "")
	unnamed.Data = nil
	cs := fake.NewSimpleClientset(
		claim(nodeClientClaimName("w1"), "w1"),
		claim("forged", "w2"),
		claim(nodeClientClaimName("w3"), "w4"),
		unnamed,
	)

	owners, err := nodeClientClaims(t.Context(), cs)
	if err != nil {
		t.Fatal(err)
	}
	if len(owners) != 1 || owners["w1"] != "uid-w1" {
		t.Errorf("claims = %v, want w1's alone", owners)
	}
	held, err := rejoinHolds(t.Context(), cs)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || strings.Join(held["w1"], " ") != "held-w1" {
		t.Errorf("rejoin holds = %v, want w1's alone", held)
	}
}
