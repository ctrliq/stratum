// rejoinhold.go — hold a reinstalled worker that joins again under the name
// its Node still holds. Its kubelet registers onto the Node that is there, and
// a kubelet applies its taints only when it creates the Node, so the taints
// the join declares never land. A join token cannot take a registered name, so
// such a join waits for a person to approve its bootstrap CSR; that approval
// is what this acts on.
package operator

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// rejoinHoldActor is who a rejoin hold is recorded as.
const rejoinHoldActor = "stratum-operator"

// rejoinHeldKey is the claim's record of the approved bootstrap CSRs whose
// node the operator held: their UIDs, space-separated.
const rejoinHeldKey = "rejoinHeldCSRUIDs"

// reconcileRejoinHolds holds the node of each bootstrap CSR a person approved
// for a name that was already registered. The hold is the startup taint
// `stratum node hold` adds, so `stratum node release` lifts it.
//
// It is a step of the leader's loop, so the operator's leader Lease decides
// which instance holds: the CSR approver runs on every control plane, and a
// hold placed from there could follow another instance's hold and undo a
// release made in between. The node's claim records each CSR once its node is
// held, so a node released while the CSR still exists is not held again, by
// this leader or the next.
func reconcileRejoinHolds(ctx context.Context, cs kubernetes.Interface, now time.Time) {
	list, err := cs.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{
		FieldSelector: "spec.signerName=" + certv1.KubeAPIServerClientKubeletSignerName,
	})
	if err != nil {
		log.Printf("stratum-operator: rejoin holds: list CSRs: %v", err)
		return
	}
	type rejoin struct {
		csr  *certv1.CertificateSigningRequest
		node string
	}
	var approved []rejoin
	for i := range list.Items {
		csr := &list.Items[i]
		if !k8sutil.IsBootstrapNodeClientCSR(csr) || !k8sutil.CSRApproved(csr) || approvedByOperator(csr) || csr.UID == "" {
			continue
		}
		if name, named := k8sutil.CSRNodeName(csr); named {
			approved = append(approved, rejoin{csr, name})
		}
	}
	if len(approved) == 0 {
		return
	}
	held, err := rejoinHolds(ctx, cs)
	if err != nil {
		log.Printf("stratum-operator: rejoin holds: list node-name claims: %v", err)
		return
	}
	for _, r := range approved {
		recorded, claimed := held[r.node]
		if slices.Contains(recorded, string(r.csr.UID)) {
			continue
		}
		if holdRejoined(ctx, cs, r.csr, r.node, claimed, now) {
			held[r.node] = append(held[r.node], string(r.csr.UID))
		}
	}
}

// approvedByOperator reports whether the CSR's approval is this operator's.
func approvedByOperator(csr *certv1.CertificateSigningRequest) bool {
	return slices.ContainsFunc(csr.Status.Conditions, func(c certv1.CertificateSigningRequestCondition) bool {
		return c.Type == certv1.CertificateApproved && c.Reason == nodeClientApproveReason
	})
}

// rejoinHolds lists, for every claimed node name, the CSR UIDs its claim
// records a rejoin hold for. A name with a claim and no hold maps to nothing.
func rejoinHolds(ctx context.Context, cs kubernetes.Interface) (map[string][]string, error) {
	list, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: k8sutil.NodeClaimLabel + "=true"})
	if err != nil {
		return nil, err
	}
	held := make(map[string][]string, len(list.Items))
	for _, cm := range list.Items {
		held[cm.Data["nodeName"]] = strings.Fields(cm.Data[rejoinHeldKey])
	}
	return held, nil
}

// holdRejoined holds the node an approved CSR rejoined and records the hold,
// and reports whether the record was written. A CSR made before its Node was
// created is the join that registered it, not a rejoin, and holds nothing.
//
// The hold is pinned to the UID of the Node read here, so a Node registered
// under the name since is not held in its place. A node that already carries
// the hold is left as it is, with the reason its holder gave, whether a
// person placed it or an earlier CSR for the same name did. That holds for a
// hold seen on this read and for one placed before the write: a node held on
// this read and released since is not held again.
// A hold placed but not recorded, by a pass that was stopped or could not
// write, is recorded by the next pass, this leader's or another's, while the
// node is still held; only if the node was released before that pass is it
// held a second time. Recording first would instead leave a rejoined node
// unheld when the hold then failed.
func holdRejoined(ctx context.Context, cs kubernetes.Interface, csr *certv1.CertificateSigningRequest, name string, claimed bool, now time.Time) bool {
	n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			log.Printf("stratum-operator: rejoin holds: read node %s (CSR %s): %v", name, csr.Name, err)
		}
		return false
	}
	if !n.CreationTimestamp.Before(&csr.CreationTimestamp) {
		return false
	}
	// The CSR approver claims the name for this CSR, on its own tick. Until it
	// has, the claim is made here as it makes it, so the hold has its record
	// and does not wait for that pass.
	if !claimed {
		if _, err := reserveNodeClientName(ctx, cs, csr, name); err != nil {
			log.Printf("stratum-operator: rejoin holds: claim registered node %s (CSR %s): %v", name, csr.Name, err)
			return false
		}
	}
	hold := corev1.Taint{Key: k8sutil.UnverifiedTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule}
	placed := false
	if !slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return hold.MatchTaint(&t) && t.Value == hold.Value }) {
		reason := "rejoined under a registered node name: bootstrap CSR " + csr.Name + " was approved by hand"
		placed, err = k8sutil.HoldNodeUnlessHeld(ctx, cs, name, n.UID, rejoinHoldActor, reason, now)
	}
	switch {
	case err != nil:
		log.Printf("stratum-operator: hold rejoined node %s (CSR %s): %v", name, csr.Name, err)
		return false
	case placed:
		log.Printf("stratum-operator: held node %s behind %s: CSR %s for its registered name was approved by hand; "+
			"release it with `stratum node release %s` once it is verified", name, k8sutil.UnverifiedTaint, csr.Name, name)
	default:
		log.Printf("stratum-operator: node %s is already held behind %s, so the approval of CSR %s for its registered name changes nothing on it",
			name, k8sutil.UnverifiedTaint, csr.Name)
	}
	if err := recordRejoinHold(ctx, cs, name, string(csr.UID)); err != nil {
		log.Printf("stratum-operator: record that node %s was held for CSR %s: %v; the next pass records it", name, csr.Name, err)
		return false
	}
	return true
}

// recordRejoinHold writes onto nodeName's claim that the node was held for
// the CSR uid, and drops the UIDs of CSRs that are gone. Whether one is gone
// is read from a CSR list fetched after the claim, on every attempt: a UID on
// the claim is of a CSR that existed before the claim was read, so one missing
// from a later list was deleted. A list that fails drops nothing. A node
// cannot write the claim, and the requester of a CSR cannot either, so neither
// can make a hold look done.
func recordRejoinHold(ctx context.Context, cs kubernetes.Interface, nodeName, uid string) error {
	client := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claim, err := client.Get(ctx, nodeClientClaimName(nodeName), metav1.GetOptions{})
		if err != nil {
			return err
		}
		uids := slices.DeleteFunc(strings.Fields(claim.Data[rejoinHeldKey]), func(u string) bool { return u == uid })
		if csrs, err := cs.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{}); err == nil {
			uids = slices.DeleteFunc(uids, func(u string) bool {
				return !slices.ContainsFunc(csrs.Items, func(c certv1.CertificateSigningRequest) bool { return string(c.UID) == u })
			})
		}
		if claim.Data == nil {
			claim.Data = map[string]string{}
		}
		claim.Data[rejoinHeldKey] = strings.Join(append(uids, uid), " ")
		_, err = client.Update(ctx, claim, metav1.UpdateOptions{})
		return err
	})
}
