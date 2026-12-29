package ha

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// errNameHeldByToken marks the refusal of a node name a join token's
// certificate holds.
var errNameHeldByToken = errors.New("a client certificate issued to a join token holds this node's name")

// nameClaimBudget is how long a fresh join retries an API server that does not
// answer. adoptedNameClaimBudget is shorter: the cluster may need the adopted
// member before its API server can answer at all.
var (
	nameClaimBudget        = 2 * time.Minute
	adoptedNameClaimBudget = 10 * time.Second
)

// claimNodeNameForJoin reserves node for this control plane through the join
// server, so no join token is given a certificate for it from here on.
func claimNodeNameForJoin(ctx context.Context, server, node string) error {
	cs, err := joinServerClient(server)
	if err != nil {
		return fmt.Errorf("reserve the node name %s: %w", node, err)
	}
	return claimNodeName(ctx, cs, node)
}

func claimNodeName(ctx context.Context, cs kubernetes.Interface, node string) error {
	ctx, cancel := context.WithTimeout(ctx, nameClaimBudget)
	defer cancel()
	var last error
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		last = reserveNodeName(ctx, cs, node)
		if last != nil && transientAPIError(last) {
			return false, nil
		}
		return true, last
	})
	switch {
	case err == nil || errors.Is(err, errNameHeldByToken):
		return err
	case last != nil:
		return fmt.Errorf("reserve the node name %s: %w", node, last)
	}
	return fmt.Errorf("reserve the node name %s: %w", node, err)
}

// reserveNodeName makes one attempt. An approved request with no claim is one a
// person approved that the operator has not recorded, or never will because it
// is off.
func reserveNodeName(ctx context.Context, cs kubernetes.Interface, node string) error {
	claim, err := k8sutil.NodeClaim(ctx, cs, node)
	if err != nil {
		return err
	}
	if claim == nil {
		csr, err := k8sutil.ApprovedBootstrapCSR(ctx, cs, node)
		if err != nil {
			return err
		}
		if csr != nil {
			return nameHeldError(node, csr.Name)
		}
		if claim, err = k8sutil.ReserveNodeClaim(ctx, cs, node, k8sutil.NodeClaimJoinOwner, node); err != nil {
			return err
		}
	}
	if k8sutil.NodeClaimHeldByToken(claim.Data[k8sutil.NodeClaimOwnerKey]) {
		return nameHeldError(node, claim.Data[k8sutil.NodeClaimOwnerNameKey])
	}
	return nil
}

// nameHeldError says how to go on. The token's holder chose the request's name,
// so it is printed only when it is safe inside a command.
func nameHeldError(node, csr string) error {
	free := fmt.Sprintf("`stratum kubectl delete node %s --ignore-not-found` and `stratum kubectl -n kube-system delete configmap %s --ignore-not-found`",
		node, k8sutil.NodeClaimName(node))
	if k8sutil.SafeCSRName(csr) {
		free = fmt.Sprintf("`stratum kubectl delete csr %s --ignore-not-found`, ", csr) + free
	}
	return fmt.Errorf("%w: whoever has that certificate can act as node %[2]s, so a control plane must not join as %[2]s. "+
		"Give this host another name (`hostnamectl set-hostname <new-name>`), run `stratum uninstall --yes` on it and join again. "+
		"Use the name %[2]s only if that certificate was on a machine of yours that is wiped or uninstalled, since nothing you delete "+
		"in the cluster stops a certificate from working: run %[3]s on another control plane and re-run the join. If no machine "+
		"of yours joined as %[2]s, someone else has used a join token, and the name must stay unused",
		errNameHeldByToken, node, free)
}

// claimAdoptedNodeName claims the name for a member an earlier run already
// added. An API server that does not answer does not stop it: the cluster may
// be without quorum until this member starts, and the run that added the member
// claimed the name first.
func claimAdoptedNodeName(ctx context.Context, fx joinEffects, server, node string, memberID uint64) error {
	ctx, cancel := context.WithTimeout(ctx, adoptedNameClaimBudget)
	defer cancel()
	err := fx.claimNodeName(ctx, server, node)
	if errors.Is(err, errNameHeldByToken) {
		return fmt.Errorf("HA join: %w. An earlier run added this node to etcd: before you join it under another name, remove that "+
			"member with `stratum etcdctl member remove %x` on another control plane and delete %s here", err, memberID, joinIntentPath)
	}
	if err != nil {
		fmt.Fprintf(joinOut, "stratum HA join: WARN: cannot check that no join token holds this node's name (%v); "+
			"finishing the join an earlier run began\n", err)
	}
	return nil
}
