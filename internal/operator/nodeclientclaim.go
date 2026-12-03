package operator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// nodeClientClaimLabel marks the ConfigMaps that hold node-name claims.
const nodeClientClaimLabel = "stratum.ciq.com/node-client-claim"

// A certificate remains usable after its CSR is garbage-collected. Keep the
// node-name claim independently so a later join cannot receive the same identity.
func nodeClientClaimName(nodeName string) string {
	return fmt.Sprintf("stratum-node-client-claim-%x", sha256.Sum256([]byte(nodeName)))
}

// registeredNodeOwner is the claim owner recorded for a node that registered
// without a bootstrap CSR this operator approved: a control plane, or a node
// joined before claims existed. Its name is held like any approved one, so
// deleting the Node does not hand the name to the next join token.
func registeredNodeOwner(n *corev1.Node) string { return "node/" + string(n.UID) }

// rejoinHeldKey is the claim's record of the approved bootstrap CSRs whose
// node this operator held: their UIDs, space-separated. rejoinHoldingKey is
// the one hold in progress: "<CSR UID> <operator instance> <RFC3339 time>".
const (
	rejoinHeldKey    = "rejoinHeldCSRUIDs"
	rejoinHoldingKey = "rejoinHolding"
)

// rejoinHoldTakeover is how long another instance's hold in progress is left
// alone. It is several times nodeClientPassTimeout, which ends that
// instance's own attempt: by the time a second instance takes the hold over,
// the first can no longer place it, so a release that follows the takeover is
// not undone by the instance that stalled.
const rejoinHoldTakeover = 2 * time.Minute

// rejoinHoldInstance tells this process's holds in progress from another
// instance's, and from those of this instance before a restart.
var rejoinHoldInstance = rand.Text()

// nodeClientClaims lists the persistent claims as node name to owner, and the
// CSR UIDs each claim records a rejoin hold for.
func nodeClientClaims(ctx context.Context, cs kubernetes.Interface) (owners map[string]string, held map[string][]string, err error) {
	list, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: nodeClientClaimLabel + "=true"})
	if err != nil {
		return nil, nil, err
	}
	owners = make(map[string]string, len(list.Items))
	held = map[string][]string{}
	for _, cm := range list.Items {
		owners[cm.Data["nodeName"]] = cm.Data["csrUID"]
		if uids := strings.Fields(cm.Data[rejoinHeldKey]); len(uids) > 0 {
			held[cm.Data["nodeName"]] = uids
		}
	}
	return owners, held, nil
}

// beginRejoinHold takes the hold of nodeName for the CSR uid, and reports
// whether this instance may place it. The CSR loop runs on every control
// plane, so the claim decides which instance holds: it is read now, not from
// the pass's earlier list, and the update carries the resourceVersion that
// was read, so of two instances that both find the CSR unhandled only one
// writes. It is false when the claim already records the hold, when another
// instance began it less than rejoinHoldTakeover ago, and when another writer
// changed the claim first; the next pass reads it again. An instance that
// finds its own hold in progress, or one left longer than that, goes on with
// it, which is how a hold survives a failed write or a stopped instance.
func beginRejoinHold(ctx context.Context, cs kubernetes.Interface, nodeName, uid, instance string, now time.Time) (bool, error) {
	client := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	claim, err := client.Get(ctx, nodeClientClaimName(nodeName), metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if slices.Contains(strings.Fields(claim.Data[rejoinHeldKey]), uid) {
		return false, nil
	}
	if f := strings.Fields(claim.Data[rejoinHoldingKey]); len(f) == 3 && f[1] != instance {
		if began, err := time.Parse(time.RFC3339Nano, f[2]); err == nil && now.Sub(began).Abs() < rejoinHoldTakeover {
			return false, nil
		}
	}
	if claim.Data == nil {
		claim.Data = map[string]string{}
	}
	claim.Data[rejoinHoldingKey] = uid + " " + instance + " " + now.UTC().Format(time.RFC3339Nano)
	if _, err := client.Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// recordRejoinHold writes onto nodeName's claim that the node was held for
// the CSR uid, ends the hold in progress, and drops the UIDs of CSRs that are
// gone. Whether one is gone is read from a CSR list fetched after the claim,
// on every attempt: a UID another instance recorded is of a CSR that existed
// before the claim was read, so one missing from a later list was deleted. A
// list that fails drops nothing. A node cannot write the claim, and the
// requester of a CSR cannot either, so neither can make a hold look done.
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
		if f := strings.Fields(claim.Data[rejoinHoldingKey]); len(f) > 0 && f[0] == uid {
			delete(claim.Data, rejoinHoldingKey)
		}
		_, err = client.Update(ctx, claim, metav1.UpdateOptions{})
		return err
	})
}

// reserveNodeClientName atomically assigns a node name to one CSR UID. A claim
// is intentionally retained after the CSR or Node is removed: neither event
// revokes an already issued client certificate.
func reserveNodeClientName(ctx context.Context, cs kubernetes.Interface, csr *certv1.CertificateSigningRequest, nodeName string) (bool, error) {
	if csr.UID == "" {
		return false, fmt.Errorf("CSR %s has no UID", csr.Name)
	}
	return reserveNodeClaim(ctx, cs, nodeName, string(csr.UID), csr.Name)
}

// reserveNodeClaim creates the claim for nodeName owned by owner, or reads the
// one that exists, and reports whether owner holds it.
func reserveNodeClaim(ctx context.Context, cs kubernetes.Interface, nodeName, owner, ownerName string) (bool, error) {
	client := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	name := nodeClientClaimName(nodeName)
	claim, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		claim, err = client.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: metav1.NamespaceSystem,
				Labels: map[string]string{nodeClientClaimLabel: "true"},
			},
			Data: map[string]string{
				"nodeName": nodeName,
				"csrName":  ownerName,
				"csrUID":   owner,
			},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			claim, err = client.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return false, err
	}
	if claim.Data["nodeName"] != nodeName {
		return false, fmt.Errorf("node-client claim %s has unexpected node name %q", name, claim.Data["nodeName"])
	}
	return claim.Data["csrUID"] == owner, nil
}
