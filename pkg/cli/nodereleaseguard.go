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
	// Config reaches the API server the release itself acts on, as the person
	// who runs it: it is a copy of the config the release's own client was
	// built from. The guard reads what that person's role reads, and what it
	// cannot read it cannot allow.
	Config *rest.Config
}

// A NodeReleaseGuard decides whether `stratum node release` may release a
// node. It returns an empty refusal to allow the release, a refusal that
// tells the operator why the node must stay held, or an error when it could
// not decide. The command treats an error as a refusal, so a guard that
// cannot read what it judges on keeps the node held.
//
// A guard returns an error from the API server as it came, or wrapped with
// %w. The command then tells a read the API server refused the caller from
// any other failure, and answers it with the kubeconfig to act through
// rather than with --force.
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

// guardReaderRole is who a release names as able to act when the API server
// refused a guard's read.
const guardReaderRole = "a user whose role also reads what the release guard checks"

// errNodeReleaseGuarded is the refusal of a release a guard did not allow.
var errNodeReleaseGuarded = errors.New("a release guard did not allow the release")

// guardNodeRelease reads node and asks every guard about it. It returns the
// Node as it was when the guards were asked, which the caller's release is
// held to, and "" when all of them allow the release. When any does not, it
// returns what they said: as the error without force, and with force as the
// reason the caller records with the release. Without force the error ends
// with what to do about it: --force, unless the API server refused a guard
// its read, which a kubeconfig whose role reads it answers and overriding
// the guard does not. With no guards it reads nothing and returns no
// baseline. cfg is the config cs was built from, which each guard is handed a
// copy of, so a guard reads from the cluster and as the person the release
// writes to and as, whatever becomes of the kubeconfig file meanwhile.
// kubeconfig names that file in a remedy.
func guardNodeRelease(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, guards []NodeReleaseGuard, kubeconfig, node string, force bool) (base *k8sutil.ReleaseBaseline, overridden string, err error) {
	if len(guards) == 0 {
		return nil, "", nil
	}
	read, err := k8sutil.ReadReleaseBaseline(ctx, cs, node)
	if err != nil {
		return nil, "", err
	}
	var said []string
	var remedy string
	for _, g := range guards {
		refusal, err := g(ctx, NodeReleaseContext{Node: node, UID: read.UID, Config: rest.CopyConfig(cfg)})
		switch refusal = strings.TrimSpace(refusal); {
		case err != nil:
			said = append(said, fmt.Sprintf("the release guard could not check the node: %v", err))
			if remedy == "" {
				remedy = callerRemedy(err, kubeconfig, guardReaderRole)
			}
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
	if remedy == "" {
		remedy = "pass --force to release it anyway, which is recorded in the " + k8sutil.ReleaseForcedAnnotation + " annotation"
	}
	return nil, "", fmt.Errorf("release %s: %w: %s; nothing was changed; %s", node, errNodeReleaseGuarded, reason, remedy)
}
