package k8sutil

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// NodeClaimLabel marks the ConfigMaps that hold node-name claims.
const NodeClaimLabel = "stratum.ciq.com/node-client-claim"

// Keys of a claim: the owner is a bootstrap CSR's UID, or a value
// NodeClaimHeldByToken tells apart from one.
const (
	NodeClaimNodeKey      = "nodeName"
	NodeClaimOwnerKey     = "csrUID"
	NodeClaimOwnerNameKey = "csrName"
)

const nodeClaimNodePrefix = "node/"

// NodeClaimJoinOwner owns the claim a control-plane join makes: its kubelet
// certificate comes from the cluster CA on the node itself, not from a CSR.
const NodeClaimJoinOwner = nodeClaimNodePrefix + "control-plane-join"

// NodeClaimName is the ConfigMap that claims nodeName. A certificate remains
// usable after its CSR is garbage-collected, so the claim is kept apart from
// both the CSR and the Node.
func NodeClaimName(nodeName string) string {
	return fmt.Sprintf("stratum-node-client-claim-%x", sha256.Sum256([]byte(nodeName)))
}

// NodeClaimRegisteredOwner owns the claim of a Node that registered without a
// bootstrap CSR: a control plane, or a node joined before claims existed.
func NodeClaimRegisteredOwner(uid types.UID) string { return nodeClaimNodePrefix + string(uid) }

// NodeClaimHeldByToken reports whether owner is a certificate issued to a join
// token. An owner it does not know counts as one.
func NodeClaimHeldByToken(owner string) bool { return !strings.HasPrefix(owner, nodeClaimNodePrefix) }

// NodeClaim returns the claim on nodeName, or nil when nobody holds it.
func NodeClaim(ctx context.Context, cs kubernetes.Interface, nodeName string) (*corev1.ConfigMap, error) {
	claim, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, NodeClaimName(nodeName), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if claim.Data[NodeClaimNodeKey] != nodeName {
		return nil, fmt.Errorf("node-client claim %s has unexpected node name %q", claim.Name, claim.Data[NodeClaimNodeKey])
	}
	return claim, nil
}

// ReserveNodeClaim creates the claim for nodeName owned by owner, or returns
// the one that exists, whoever owns it. The create is atomic: of two callers
// one owns the name.
func ReserveNodeClaim(ctx context.Context, cs kubernetes.Interface, nodeName, owner, ownerName string) (*corev1.ConfigMap, error) {
	claim, err := NodeClaim(ctx, cs, nodeName)
	if claim != nil || err != nil {
		return claim, err
	}
	claim, err = cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: NodeClaimName(nodeName), Namespace: metav1.NamespaceSystem,
			Labels: map[string]string{NodeClaimLabel: "true"},
		},
		Data: map[string]string{
			NodeClaimNodeKey:      nodeName,
			NodeClaimOwnerNameKey: ownerName,
			NodeClaimOwnerKey:     owner,
		},
	}, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return claim, err
	}
	exists := err
	if claim, err = NodeClaim(ctx, cs, nodeName); claim == nil && err == nil {
		return nil, exists
	}
	return claim, err
}
