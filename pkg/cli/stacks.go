package cli

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/cluster"
	"github.com/ctrliq/stratum/internal/operator"
)

// StackContext is the cluster an importer's stacks are rendered for.
type StackContext struct {
	ClusterDomain string
	ServiceCIDR   string
}

// A StackFunc returns manifest stacks keyed "<stack>/<file>.yaml" (or .yml):
// one directory level, a stack name that is a DNS-1123 label and not a bundled
// one, and no file name starting with a dot. On every control-plane `stratum up`
// they are staged beside the bundled add-ons, which the operator applies and
// prunes; a file no longer returned is removed, and its objects pruned. Only
// the operator leader's copy is applied, so return the same bytes on every
// control plane. An error, or a key that breaks these rules, fails the start.
type StackFunc func(StackContext) (map[string][]byte, error)

// WithStacks adds an importer's manifest stacks to every control-plane start.
func WithStacks(f StackFunc) Option {
	return func(c *rootConfig) {
		if f != nil {
			c.stacks = append(c.stacks, f)
		}
	}
}

func importerStacks(fs []StackFunc, clusterStacks ...ClusterStack) func(cluster.StackContext) (map[string][]byte, error) {
	if len(fs) == 0 {
		return nil
	}
	rendered := map[string]bool{}
	for _, s := range clusterStacks {
		rendered[s.Name] = true
	}
	return func(c cluster.StackContext) (map[string][]byte, error) {
		all := map[string][]byte{}
		for _, f := range fs {
			stacks, err := f(StackContext(c))
			if err != nil {
				return nil, err
			}
			for rel, content := range stacks {
				if stack, _, _ := strings.Cut(rel, "/"); rendered[stack] {
					return nil, fmt.Errorf("importer stack file %q: %q is a cluster stack", rel, stack)
				}
				if _, dup := all[rel]; dup {
					return nil, fmt.Errorf("two importer stack functions return %s", rel)
				}
				all[rel] = content
			}
		}
		return all, nil
	}
}

// ClusterStackContext is the cluster a ClusterStack is rendered against.
type ClusterStackContext struct {
	// Config reaches the API server as the operator.
	Config *rest.Config
}

// ClusterStackOutcome is what one operator pass did with a ClusterStack.
// Files are the files the pass applied or found unchanged; it is empty when
// Render held the stack. Held reports that nothing of the stack was pruned,
// and Err says why, naming each file that held it: Err is non-nil exactly
// when Held is true. Pruned reports that the pass deleted what the stack no
// longer renders and recorded what it applied; it is false when the stack
// was held, when anything suspended the pass's pruning, while any object the
// pass should delete is still waiting for a retry, and when the pass could
// not write its record.
type ClusterStackOutcome struct {
	Files  []string
	Held   bool
	Err    error
	Pruned bool
}

// A ClusterStack is a manifest stack the operator leader renders from cluster
// state, then applies and prunes like a staged stack. Render returns files
// keyed "<Name>/<file>.yaml".
//
// A held stack has nothing of it pruned. Render holds the whole stack, with
// nothing applied, when it returns an error (ErrHoldStack to hold without
// logging one), panics, or returns a key outside "<Name>/". A file that does
// not decode, declares no objects, fails to apply, or whose objects cannot be
// recorded for pruning before it is applied holds the stack too, but
// the stack's other files are still applied.
//
// A map with no files, nil included, lets the next pass that prunes delete
// everything the stack applied (see ClusterStackOutcome.Pruned). Return
// ErrHoldStack until there is state to render from.
//
// Observe, when set, runs on the leader after the pass has applied and
// pruned. Neither Render nor Observe runs on a pass that stops before
// applying anything, such as one with no manifests directory, one that
// cannot reach API discovery or list the staged files, one that cannot read
// the migration record or the desired generation, or one whose staged files
// do not match the recorded generation.
//
// Render and Observe run on the leader's deployer pass and share its
// 30-second deadline with the staged files and every other cluster stack;
// they have no deadline of their own, so keep them fast and honour ctx.
//
// Name follows the StackFunc rules, and no StackFunc may return files under
// it. A bad Name, a repeated one or a nil Render fails the start.
//
// A leader running a binary without the stack treats it as a hand-dropped one:
// it deletes the stack's objects only if its own control plane recorded them,
// as after a rollback, and otherwise keeps them. So dropping a stack from the
// binary does not reliably remove its objects. To retire one, keep it
// registered with a Render that returns no files on every control plane, and
// drop it only after Observe then reports Pruned.
type ClusterStack struct {
	Name    string
	Render  func(context.Context, ClusterStackContext) (map[string][]byte, error)
	Observe func(context.Context, ClusterStackContext, ClusterStackOutcome)
}

// ErrHoldStack, returned by a ClusterStack's Render, keeps the stack as it is.
var ErrHoldStack = operator.ErrHoldStack

// WithClusterStacks adds stacks the operator leader renders each pass.
func WithClusterStacks(stacks ...ClusterStack) Option {
	return func(c *rootConfig) {
		c.clusterStacks = append(c.clusterStacks, stacks...)
	}
}

func checkClusterStacks(stacks []ClusterStack) error {
	return operator.CheckClusterStacks(operatorClusterStacks(stacks))
}

func operatorClusterStacks(stacks []ClusterStack) []operator.ClusterStack {
	out := make([]operator.ClusterStack, 0, len(stacks))
	for _, s := range stacks {
		op := operator.ClusterStack{Name: s.Name}
		if s.Render != nil {
			op.Render = func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
				return s.Render(ctx, ClusterStackContext{Config: cfg})
			}
		}
		if s.Observe != nil {
			op.Observe = func(ctx context.Context, cfg *rest.Config, o operator.ClusterStackOutcome) {
				s.Observe(ctx, ClusterStackContext{Config: cfg}, ClusterStackOutcome(o))
			}
		}
		out = append(out, op)
	}
	return out
}
