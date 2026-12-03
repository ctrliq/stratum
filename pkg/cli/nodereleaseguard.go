package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// NodeReleaseContext is the node `stratum node release` is about to release.
type NodeReleaseContext struct {
	// Node is the name the operator gave, and UID the Node that carried it
	// when the command read it. Only that Node is released: one deleted and
	// registered again under the name while the guard decides is refused, and
	// so is that Node if it is held again meanwhile.
	Node string
	UID  types.UID
	// Config reaches the API server as this control plane's internal admin,
	// the identity the release itself writes with.
	Config *rest.Config
}

// A NodeReleaseGuard decides whether `stratum node release` may release a
// node. It returns an empty refusal to allow the release, a refusal that
// tells the operator why the node must stay held, or an error when it could
// not decide. The command treats an error as a refusal, so a guard that
// cannot read what it judges on keeps the node held.
//
// The guard runs on every release, with or without --force, before the Node
// is changed, and must not change the Node itself. Without --force a refusal
// or an error fails the command. With --force the node is released and the
// refusal, or the error, is recorded on the Node beside who forced it.
type NodeReleaseGuard func(context.Context, NodeReleaseContext) (refusal string, err error)

// WithNodeReleaseGuard adds a guard `stratum node release` consults before
// it releases a node. Every guard added must allow the release.
func WithNodeReleaseGuard(g NodeReleaseGuard) Option {
	return func(c *rootConfig) {
		if g != nil {
			c.nodeReleaseGuards = append(c.nodeReleaseGuards, g)
		}
	}
}

// nodeGateConfig is the rest.Config a release guard is handed: the kubeconfig
// nodeGateClientset reads.
var nodeGateConfig = func() (*rest.Config, error) {
	cfg, err := k8sutil.AdminRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("%w; run `stratum node` on a control plane", err)
	}
	return cfg, nil
}

// errNodeReleaseGuarded is the refusal of a release a guard did not allow.
var errNodeReleaseGuarded = errors.New("a release guard did not allow the release")

// guardNodeRelease reads node and asks every guard about it. It returns the
// Node as it was when the guards were asked, which the caller's release is
// held to, and "" when all of them allow the release. When any does not, it
// returns what they said: as the error without force, and with force as the
// reason the caller records with the release. With no guards it reads
// nothing and returns no baseline.
func guardNodeRelease(ctx context.Context, cs kubernetes.Interface, guards []NodeReleaseGuard, node string, force bool) (base *k8sutil.ReleaseBaseline, overridden string, err error) {
	if len(guards) == 0 {
		return nil, "", nil
	}
	cfg, err := nodeGateConfig()
	if err != nil {
		return nil, "", err
	}
	read, err := k8sutil.ReadReleaseBaseline(ctx, cs, node)
	if err != nil {
		return nil, "", err
	}
	var said []string
	for _, g := range guards {
		refusal, err := g(ctx, NodeReleaseContext{Node: node, UID: read.UID, Config: rest.CopyConfig(cfg)})
		switch refusal = strings.TrimSpace(refusal); {
		case err != nil:
			said = append(said, fmt.Sprintf("the release guard could not check the node: %v", err))
		case refusal != "":
			said = append(said, refusal)
		}
	}
	if len(said) == 0 {
		return &read, "", nil
	}
	reason := strings.Join(said, "; ")
	if force {
		return &read, reason, nil
	}
	return nil, "", fmt.Errorf("release %s: %w: %s; nothing was changed; pass --force to release it anyway, which is recorded in the %s annotation",
		node, errNodeReleaseGuarded, reason, k8sutil.ReleaseForcedAnnotation)
}
