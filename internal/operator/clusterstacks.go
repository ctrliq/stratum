package operator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/stackpath"
)

// ErrHoldStack, returned by a ClusterStack's Render, keeps the stack as it is
// running: nothing of it is applied or pruned this pass.
var ErrHoldStack = errors.New("hold the stack as it is")

// ClusterStack is a stack the operator leader renders from cluster state each
// pass and applies and prunes like a staged one.
type ClusterStack struct {
	Name    string
	Render  func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error)
	Observe func(ctx context.Context, cfg *rest.Config, o ClusterStackOutcome)
}

// ClusterStackOutcome is what one pass did with a ClusterStack.
type ClusterStackOutcome struct {
	Files []string
	Held  bool
	Err   error
}

// checkClusterStacks refuses stack names that are invalid, bundled or repeated.
func checkClusterStacks(stacks []ClusterStack) error {
	seen := map[string]bool{}
	for _, s := range stacks {
		if err := stackpath.CheckName(s.Name); err != nil {
			return fmt.Errorf("cluster stack: %w", err)
		}
		if s.Render == nil {
			return fmt.Errorf("cluster stack %q: no Render", s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("cluster stack %q registered twice", s.Name)
		}
		seen[s.Name] = true
	}
	return nil
}

func (d *manifestDeployer) isClusterStack(name string) bool {
	for _, s := range d.clusterStacks {
		if s.Name == name {
			return true
		}
	}
	return false
}

// skipCollision reports whether a staged file belongs to a cluster stack's
// name, logging it once.
func (d *manifestDeployer) skipCollision(stack, path string) bool {
	if stack == "" || !d.isClusterStack(stack) {
		return false
	}
	if !d.collided[path] {
		if d.collided == nil {
			d.collided = map[string]bool{}
		}
		d.collided[path] = true
		log.Printf("manifests: %s is in the directory of cluster stack %s; not applied", path, stack)
	}
	return true
}

// applyClusterStack renders s, applies its files under s.Name and returns the
// refs the stack declares this pass. A held stack declares the refs recorded
// for it as well, so none of them is pruned. ok is false when the recorded
// refs of a held stack cannot be read: the pass must not prune at all.
func (d *manifestDeployer) applyClusterStack(ctx context.Context, s ClusterStack) (refs, loose []objRef, ok bool) {
	out := ClusterStackOutcome{}
	files, err := s.Render(ctx, d.cfg)
	if err == nil {
		for rel := range files {
			if err = stackpath.CheckIn(s.Name, rel); err != nil {
				break
			}
		}
	}
	if err != nil {
		out.Held, out.Err = true, err
		if !errors.Is(err, ErrHoldStack) {
			log.Printf("manifests: cluster stack %s: %v (held this pass)", s.Name, err)
		}
		files = nil
	}

	now := d.now()
	for _, rel := range sortedStringKeys(files) {
		out.Files = append(out.Files, rel)
		data := files[rel]
		key := "cluster:" + rel
		sum := sha256.Sum256(data)
		prev, seen := d.state[key]
		unchanged := seen && prev.sum == sum && now.Sub(prev.lastApply) < manifestResync
		d.yielded = false
		d.foreignRefs = nil
		r, n, aerr := d.applyManifestFile(ctx, data, s.Name, !unchanged)
		loose = append(loose, d.foreignRefs...)
		refs = append(refs, r...)
		if aerr != nil {
			log.Printf("manifests: cluster stack %s: apply %s: %v (held this pass)", s.Name, rel, aerr)
			out.Held, out.Err = true, aerr
			continue
		}
		if n == 0 {
			log.Printf("manifests: cluster stack %s: %s declares no objects (held this pass)", s.Name, rel)
			out.Held = true
			continue
		}
		switch {
		case d.yielded:
			delete(d.state, key)
		case !unchanged:
			d.state[key] = manifestFileState{sum: sum, lastApply: now}
			log.Printf("manifests: applied cluster stack %s file %s (%d docs)", s.Name, rel, n)
		}
	}

	ok = true
	if out.Held {
		recorded, rerr := d.recordedRefs(ctx, s.Name)
		if rerr != nil {
			log.Printf("manifests: cluster stack %s: read its recorded objects: %v (pruning suspended this pass)", s.Name, rerr)
			ok = false
		}
		refs = append(refs, recorded...)
	}
	if s.Observe != nil {
		s.Observe(ctx, d.cfg, out)
	}
	return refs, loose, ok
}

// recordedRefs is every ref the prune record holds for stack: the cluster
// inventory's union over all nodes, or this node's local record before there
// is an inventory.
func (d *manifestDeployer) recordedRefs(ctx context.Context, stack string) ([]objRef, error) {
	inv, err := loadInventory(ctx, d.cs)
	if apierrors.IsNotFound(err) {
		return readPruneRecord(d.dir)[stack], nil
	}
	if err != nil {
		return nil, err
	}
	var refs []objRef
	for _, node := range sortedStringKeys(inv.Nodes) {
		refs = append(refs, inv.Nodes[node][stack]...)
	}
	return refs, nil
}
