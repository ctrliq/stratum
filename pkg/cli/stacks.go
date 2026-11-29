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
					return nil, fmt.Errorf("importer stack file %s: %q is a cluster stack", rel, stack)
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

// ClusterStackOutcome is what one operator pass did with a ClusterStack: the
// files Render returned, whether the stack was held, and the error that held it.
type ClusterStackOutcome struct {
	Files []string
	Held  bool
	Err   error
}

// A ClusterStack is a manifest stack the operator leader renders from cluster
// state on every pass, then applies and prunes like a staged stack. Render
// returns files keyed "<Name>/<file>.yaml". The stack is held, nothing of it
// applied or pruned, when Render returns an error (ErrHoldStack to hold
// without logging one), a file fails to apply, or a file declares no objects.
// An empty map prunes everything the stack applied. Observe, when set, runs
// after each pass on the leader. Name follows the StackFunc rules, and no
// StackFunc may return files under it.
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
