package operator

import (
	"context"
	"fmt"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

func nodeClientClaimName(nodeName string) string { return k8sutil.NodeClaimName(nodeName) }

// registeredNodeOwner is the claim owner recorded for a node that registered
// without a bootstrap CSR this operator approved: a control plane, or a node
// joined before claims existed. Its name is held like any approved one, so
// deleting the Node does not hand the name to the next join token.
func registeredNodeOwner(n *corev1.Node) string { return k8sutil.NodeClaimRegisteredOwner(n.UID) }

// nodeClientClaims lists the persistent claims as node name to owner.
func nodeClientClaims(ctx context.Context, cs kubernetes.Interface) (map[string]string, error) {
	list, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: k8sutil.NodeClaimLabel + "=true"})
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string, len(list.Items))
	for _, cm := range list.Items {
		owners[cm.Data[k8sutil.NodeClaimNodeKey]] = cm.Data[k8sutil.NodeClaimOwnerKey]
	}
	return owners, nil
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

// reserveNodeClaim claims nodeName for owner, and reports whether owner holds it.
func reserveNodeClaim(ctx context.Context, cs kubernetes.Interface, nodeName, owner, ownerName string) (bool, error) {
	claim, err := k8sutil.ReserveNodeClaim(ctx, cs, nodeName, owner, ownerName)
	if err != nil {
		return false, err
	}
	return claim.Data[k8sutil.NodeClaimOwnerKey] == owner, nil
}

// handOverNodeClaim makes an approved bootstrap CSR the owner of a claim that
// names no token certificate, when the approval came after the claim: a person
// gave the join token that identity. An approval older than the claim was there
// when the claim was made, and does not take the name back.
func handOverNodeClaim(ctx context.Context, cs kubernetes.Interface, csr *certv1.CertificateSigningRequest, nodeName string) (bool, error) {
	client := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	handed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claim, err := client.Get(ctx, nodeClientClaimName(nodeName), metav1.GetOptions{})
		if err != nil {
			return err
		}
		at := csrApprovedAt(csr)
		if at.IsZero() || at.Before(&claim.CreationTimestamp) || k8sutil.NodeClaimHeldByToken(claim.Data[k8sutil.NodeClaimOwnerKey]) {
			return nil
		}
		claim.Data[k8sutil.NodeClaimOwnerKey] = string(csr.UID)
		claim.Data[k8sutil.NodeClaimOwnerNameKey] = csr.Name
		if _, err := client.Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
			return err
		}
		handed = true
		return nil
	})
	return handed, err
}
