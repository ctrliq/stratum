package operator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/stackpath"
)

// ErrHoldStack, returned by a ClusterStack's Render, keeps the stack as it is
// running: nothing of it is applied or pruned this pass.
var ErrHoldStack = errors.New("hold the stack as it is")

// ClusterStack is a stack the operator leader renders from cluster state each
// pass and applies and prunes like a staged one. Render and Observe run on the
// deployer pass and share its deadline (perIterationTimeout) with every other
// stack.
type ClusterStack struct {
	// Engine marks a stack the engine registers itself, under a name
	// reserved from importers (stackpath.Engine). pkg/cli never sets it on
	// an importer's stack.
	Engine  bool
	Name    string
	Render  func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error)
	Observe func(ctx context.Context, cfg *rest.Config, o ClusterStackOutcome)
}

// ClusterStackOutcome is what one pass did with a ClusterStack. Files are the
// files the pass applied or found unchanged. Held reports that nothing of the
// stack was pruned, and Err says why, naming each file that held it: Err is
// non-nil exactly when Held is true. Pruned reports that the pass deleted what
// the stack no longer renders and recorded what it applied; it is false when
// the stack was held, when the pass's pruning was suspended, while a delete
// waits for a retry, and when the pass could not write its record.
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
		if s.Engine {
			if !slices.Contains(stackpath.Engine, s.Name) {
				return fmt.Errorf("cluster stack %q: not an engine stack name", s.Name)
			}
		} else if err := stackpath.CheckName(s.Name); err != nil {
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
// file cannot be read or decoded, or declares no objects: the pass has not
// seen its intent.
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
	refs, n, err := d.applyManifestFile(ctx, data, stack, false)
	if err != nil {
		log.Printf("manifests: %s does not decode (pruning suspended this pass)", path)
		return nil, false
	}
	if n == 0 {
		// A file caught mid-write declares nothing yet; pruning on it would
		// delete what it declared before, as it would for a staged file.
		log.Printf("manifests: %s declares no objects (pruning suspended this pass)", path)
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
	check := stackpath.CheckIn
	if s.Engine {
		check = stackpath.CheckEngineIn
	}
	for _, rel := range sortedStringKeys(files) {
		if err := check(s.Name, rel); err != nil {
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
// refs the stack declares this pass: those of each file that is unchanged or
// applied, and of a file whose apply failed, those applied before the failure.
// A file's refs are recorded before it is applied, and it is not applied when
// they cannot be: an object applied and recorded nowhere could never be
// pruned. Refs recorded for objects the apply then did not reach are taken
// out of the record again.
func (d *manifestDeployer) applyClusterStack(ctx context.Context, s ClusterStack) (refs []objRef, out ClusterStackOutcome) {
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
		sum := sha256.Sum256(data)
		prev, seen := d.state[key]
		if seen && prev.sum == sum && now.Sub(prev.lastApply) < manifestResync {
			refs = appendUniqueRefs(refs, r)
			out.Files = append(out.Files, rel)
			continue
		}
		recorded, rerr := d.recordRefs(ctx, map[string][]objRef{s.Name: r}, false)
		if rerr != nil {
			delete(d.state, key)
			log.Printf("manifests: cluster stack %s: %s is not applied: its objects could not be recorded: %v (held this pass)", s.Name, rel, rerr)
			held = append(held, fmt.Errorf("record the objects of %s before applying it: %w", rel, rerr))
			continue
		}
		if tried, _, aerr := d.applyManifestFile(ctx, data, s.Name, true); aerr != nil {
			var applied []objRef
			if len(tried) > 0 {
				applied = tried[:len(tried)-1]
			}
			refs = appendUniqueRefs(refs, applied)
			unapplied := slices.DeleteFunc(slices.Clone(recorded[s.Name]), func(x objRef) bool { return slices.Contains(applied, x) })
			if ferr := d.forgetRefs(ctx, map[string][]objRef{s.Name: unapplied}); ferr != nil {
				log.Printf("manifests: cluster stack %s: take the objects %s did not apply out of the record: %v", s.Name, rel, ferr)
			}
			delete(d.state, key)
			log.Printf("manifests: cluster stack %s: apply %s: %v (held this pass)", s.Name, rel, aerr)
			held = append(held, fmt.Errorf("apply %s: %w", rel, aerr))
			continue
		}
		refs = appendUniqueRefs(refs, r)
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

	out.Held, out.Err = len(held) > 0, errors.Join(held...)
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
	return refs, out
}

// heldRefs returns what record holds for each held stack and the pass does
// not declare. The refs stay out of what the pass declares, so a held stack
// claims no object back from a loose file.
func (d *manifestDeployer) heldRefs(held map[string]bool, declared map[objIdentity]bool, record map[string][]objRef) map[string][]objRef {
	out := map[string][]objRef{}
	for stack := range held {
		for _, r := range record[stack] {
			if id, _, err := d.resolveRef(r); err == nil && declared[id] {
				continue
			}
			out[stack] = appendUniqueRefs(out[stack], []objRef{r})
		}
	}
	return out
}

// keepRefs adds the objects refs name to keep, so the prune deletes none of
// them.
func (d *manifestDeployer) keepRefs(keep map[objIdentity]bool, refs map[string][]objRef) {
	for id := range d.keepSet(refs, nil) {
		keep[id] = true
	}
}

// recordClusterStacks adds the refs the cluster stacks declared to this
// node's prune record on a pass whose prune did not finish. Each file's refs
// were recorded before it was applied; this covers a record a later write of
// the pass replaced. It deletes nothing and drops no ref.
func (d *manifestDeployer) recordClusterStacks(ctx context.Context, current map[string][]objRef) {
	declared := map[string][]objRef{}
	for _, s := range d.clusterStacks {
		if len(current[s.Name]) > 0 {
			declared[s.Name] = current[s.Name]
		}
	}
	if _, err := d.recordRefs(ctx, declared, true); err != nil {
		log.Printf("manifests: record the cluster stacks' objects: %v", err)
	}
}

// recordRefs adds declared to this node's prune record, the cluster inventory
// or, before there is one, the local record, and returns the refs the record
// did not hold. With reclaim, the declaration takes an object back from a
// loose file's handoff, as it does on a pruning pass; a record made before
// the apply leaves the handoff alone, since the apply may not happen. A
// record that already holds every ref is not written.
func (d *manifestDeployer) recordRefs(ctx context.Context, declared map[string][]objRef, reclaim bool) (map[string][]objRef, error) {
	if len(declared) == 0 {
		return nil, nil
	}
	missing := func(record map[string][]objRef) map[string][]objRef {
		added := map[string][]objRef{}
		for stack, refs := range declared {
			for _, r := range refs {
				if !slices.Contains(record[stack], r) {
					added[stack] = append(added[stack], r)
				}
			}
		}
		return added
	}
	inv, err := loadInventory(ctx, d.cs)
	switch {
	case apierrors.IsNotFound(err):
		idx := filepath.Join(d.dir, appliedRecordName)
		record, rerr := readMigrationRecord(idx)
		if rerr != nil && !os.IsNotExist(rerr) {
			return nil, rerr
		}
		added := missing(record)
		if len(added) == 0 {
			return nil, nil
		}
		if record == nil {
			record = map[string][]objRef{}
		}
		for stack, refs := range added {
			record[stack] = append(record[stack], refs...)
		}
		return added, writeLocalRecord(idx, record)
	case err != nil:
		return nil, err
	}
	owned := d.keepSet(declared, nil)
	handedOff := func(inv pruneInventory) bool {
		return reclaim && slices.ContainsFunc(inv.Unowned, func(o inventoryObject) bool {
			return owned[objIdentity{gr: o.Resource, namespace: o.Namespace, name: o.Name}]
		})
	}
	added := missing(inv.Nodes[d.node])
	if len(added) == 0 && !handedOff(inv) {
		return nil, nil
	}
	err = writeInventory(ctx, d.cs, func(inv pruneInventory) pruneInventory {
		added = missing(inv.Nodes[d.node])
		inv.addNode(d.node, declared)
		if reclaim {
			inv.Unowned = slices.DeleteFunc(slices.Clone(inv.Unowned), func(o inventoryObject) bool {
				return owned[objIdentity{gr: o.Resource, namespace: o.Namespace, name: o.Name}]
			})
		}
		return inv
	})
	return added, err
}

// forgetRefs takes refs out of this node's prune record again: the refs of
// objects a pass recorded and then could not apply, which a later prune must
// not delete.
func (d *manifestDeployer) forgetRefs(ctx context.Context, refs map[string][]objRef) error {
	if len(refs) == 0 {
		return nil
	}
	drop := func(record map[string][]objRef) {
		for stack, gone := range refs {
			kept := slices.DeleteFunc(slices.Clone(record[stack]), func(r objRef) bool { return slices.Contains(gone, r) })
			if len(kept) == 0 {
				delete(record, stack)
			} else {
				record[stack] = kept
			}
		}
	}
	_, err := loadInventory(ctx, d.cs)
	switch {
	case apierrors.IsNotFound(err):
		idx := filepath.Join(d.dir, appliedRecordName)
		record, rerr := readMigrationRecord(idx)
		if rerr != nil {
			return rerr
		}
		drop(record)
		return writeLocalRecord(idx, record)
	case err != nil:
		return err
	}
	return writeInventory(ctx, d.cs, func(inv pruneInventory) pruneInventory {
		if entry := inv.Nodes[d.node]; entry != nil {
			drop(entry)
		}
		return inv
	})
}

// writeLocalRecord replaces the local prune record at idx.
func writeLocalRecord(idx string, record map[string][]objRef) error {
	b, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(idx+".tmp", b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(idx+".tmp", idx); err != nil {
		_ = os.Remove(idx + ".tmp")
		return err
	}
	return nil
}
