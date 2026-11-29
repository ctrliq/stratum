package operator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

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

// ClusterStackOutcome is what one pass did with a ClusterStack. Files are the
// files the pass applied or found unchanged. Held reports that nothing of the
// stack was pruned, and Err says why, naming each file that held it. Pruned
// reports that the pass deleted what the stack no longer renders.
type ClusterStackOutcome struct {
	Files  []string
	Held   bool
	Err    error
	Pruned bool
}

// CheckClusterStacks refuses stack names that are invalid, bundled or
// repeated, and a stack with no Render.
func CheckClusterStacks(stacks []ClusterStack) error {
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

// collidingFile reads a staged file that sits in a cluster stack's directory.
// The file is not applied, but the objects it declares stay in the pass's
// keep-set for as long as it is on disk, so registering a cluster stack never
// deletes what a directory of the same name applied. ok is false when the
// file cannot be read or decoded: the pass has not seen its intent.
func (d *manifestDeployer) collidingFile(ctx context.Context, stack, path string) (refs []objRef, ok bool) {
	if !d.collided[path] {
		if d.collided == nil {
			d.collided = map[string]bool{}
		}
		d.collided[path] = true
		log.Printf("manifests: %s is in the directory of cluster stack %s; not applied, and the objects it declares are kept until it is removed", path, stack)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("manifests: read %s: %v", path, err)
		return nil, false
	}
	refs, _, err = d.applyManifestFile(ctx, data, stack, false)
	if err != nil {
		log.Printf("manifests: %s does not decode (pruning suspended this pass)", path)
		return nil, false
	}
	return refs, true
}

// renderClusterStack calls s.Render and checks the keys it returns. A panic
// in Render is an error like any other, so one stack cannot end the pass.
func renderClusterStack(ctx context.Context, cfg *rest.Config, s ClusterStack) (files map[string][]byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			files, err = nil, fmt.Errorf("render panicked: %v", r)
		}
	}()
	files, err = s.Render(ctx, cfg)
	if err != nil {
		return nil, err
	}
	for _, rel := range sortedStringKeys(files) {
		if err := stackpath.CheckIn(s.Name, rel); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// observeClusterStack hands o to s.Observe. A panic there is logged and goes
// no further.
func (d *manifestDeployer) observeClusterStack(ctx context.Context, s ClusterStack, o ClusterStackOutcome) {
	if s.Observe == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("manifests: cluster stack %s: observe panicked: %v", s.Name, r)
		}
	}()
	s.Observe(ctx, d.cfg, o)
}

// applyClusterStack renders s, applies its files under s.Name and returns the
// refs the stack declares this pass. A held stack declares the refs recorded
// for it as well, so none of them is pruned. ok is false when the recorded
// refs of a held stack cannot be read: the pass must not prune at all.
func (d *manifestDeployer) applyClusterStack(ctx context.Context, s ClusterStack) (refs []objRef, out ClusterStackOutcome, ok bool) {
	files, err := renderClusterStack(ctx, d.cfg, s)
	rendered := err == nil
	var held []error
	if err != nil {
		held = append(held, err)
		if !errors.Is(err, ErrHoldStack) {
			log.Printf("manifests: cluster stack %s: %v (held this pass)", s.Name, err)
		}
	}

	now := d.now()
	for _, rel := range sortedStringKeys(files) {
		data := files[rel]
		key := "cluster:" + rel
		d.yielded = false
		r, n, derr := d.applyManifestFile(ctx, data, s.Name, false)
		if derr != nil {
			delete(d.state, key)
			log.Printf("manifests: cluster stack %s: %s does not decode (held this pass)", s.Name, rel)
			held = append(held, fmt.Errorf("%s: a document does not decode into an object", rel))
			continue
		}
		if n == 0 {
			delete(d.state, key)
			log.Printf("manifests: cluster stack %s: %s declares no objects (held this pass)", s.Name, rel)
			held = append(held, fmt.Errorf("%s declares no objects", rel))
			continue
		}
		refs = appendUniqueRefs(refs, r)
		sum := sha256.Sum256(data)
		prev, seen := d.state[key]
		if seen && prev.sum == sum && now.Sub(prev.lastApply) < manifestResync {
			out.Files = append(out.Files, rel)
			continue
		}
		if _, _, aerr := d.applyManifestFile(ctx, data, s.Name, true); aerr != nil {
			delete(d.state, key)
			log.Printf("manifests: cluster stack %s: apply %s: %v (held this pass)", s.Name, rel, aerr)
			held = append(held, fmt.Errorf("apply %s: %w", rel, aerr))
			continue
		}
		out.Files = append(out.Files, rel)
		if d.yielded {
			delete(d.state, key)
			continue
		}
		d.state[key] = manifestFileState{sum: sum, lastApply: now}
		log.Printf("manifests: applied cluster stack %s file %s (%d docs)", s.Name, rel, n)
	}
	if rendered {
		for key := range d.state {
			if !strings.HasPrefix(key, "cluster:"+s.Name+"/") {
				continue
			}
			if _, still := files[strings.TrimPrefix(key, "cluster:")]; !still {
				delete(d.state, key)
			}
		}
	}

	ok = true
	out.Held, out.Err = len(held) > 0, errors.Join(held...)
	if out.Held {
		recorded, rerr := d.recordedRefs(ctx, s.Name)
		if rerr != nil {
			log.Printf("manifests: cluster stack %s: read its recorded objects: %v (pruning suspended this pass)", s.Name, rerr)
			ok = false
		}
		refs = appendUniqueRefs(refs, recorded)
	}
	switch {
	case out.Held:
		if d.heldStacks == nil {
			d.heldStacks = map[string]bool{}
		}
		d.heldStacks[s.Name] = true
	case d.heldStacks[s.Name]:
		delete(d.heldStacks, s.Name)
		log.Printf("manifests: cluster stack %s: no longer held", s.Name)
	}
	return refs, out, ok
}

// recordedRefs is every ref the prune record holds for stack: the cluster
// inventory's union over all nodes, or this node's local record before there
// is an inventory.
func (d *manifestDeployer) recordedRefs(ctx context.Context, stack string) ([]objRef, error) {
	inv, err := loadInventory(ctx, d.cs)
	if apierrors.IsNotFound(err) {
		return appendUniqueRefs(nil, readPruneRecord(d.dir)[stack]), nil
	}
	if err != nil {
		return nil, err
	}
	var refs []objRef
	for _, node := range sortedStringKeys(inv.Nodes) {
		refs = appendUniqueRefs(refs, inv.Nodes[node][stack])
	}
	return refs, nil
}
