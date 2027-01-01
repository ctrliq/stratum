package cluster

import (
	"strings"

	"github.com/ctrliq/stratum/internal/version"
)

// ConfigKey is a config key that some release a rollback can restore does not
// read. The config is strict, so such a release refuses a config that sets the
// key, at load, on every restart: `stratum rollback` reads this table to
// refuse restoring one.
type ConfigKey struct {
	// Key is the key's path in the config, as an operator writes it.
	Key string
	// Since is the first release that reads the key on each release line that
	// has one, as a release tag: one entry per Kubernetes minor the change was
	// released on, the line it landed on and each line it was backported to.
	// A release on a listed line reads the key from that line's entry on; one
	// on a line newer than every entry reads it; any other does not.
	//
	// Empty while no release carries the key: no build is then taken to read
	// it, so a rollback is refused whatever it restores. Set it in the change
	// that cuts the first release with the key, the first candidate included,
	// to that release's tag.
	Since []string
	// Present, when set, reports whether a loaded config sets the key in a
	// form the releases before Since refuse: for a key those releases read
	// some values of, as they read spec.vip.bgp as a bool. Without it the key
	// counts as set when the file has it, whatever its value, null included:
	// a release that does not know the key refuses it as an unknown field.
	Present func(*ClusterConfig) bool
	// Without is what the node does once the key is removed, for the operator
	// told to remove it.
	Without string
}

// configKeys is the table. A new key in ClusterConfig is added here in the
// same change: TestConfigKeysCoverEveryNewKey fails on one that is not. That
// includes a key added beneath an entry after the entry's first release, which
// the releases in between refuse: it gets an entry of its own.
//
// It does not reach back before itself: a key ClusterConfig had before the
// table existed is not in it, and a rollback onto a release that predates such
// a key is not refused. spec.snapshots.nodeState predates the table too, but is
// in it: no final had shipped with the key when the table was added.
var configKeys = []ConfigKey{
	{
		Key:     "spec.snapshots.nodeState",
		Since:   []string{"v1.35.11-stratum.0-rc.1", "v1.36.7-stratum.0-rc.1", "v1.37.3-stratum.0-rc.1"},
		Without: "snapshots are taken without a node-state bundle",
	},
	{
		Key:     "spec.vip.bgp",
		Since:   []string{"v1.35.11-stratum.0-rc.2", "v1.36.7-stratum.0-rc.2", "v1.37.3-stratum.0-rc.2"},
		Present: func(c *ClusterConfig) bool { return c.Spec.VIP.HasBGPBlock() },
		Without: "the VIP is announced over ARP, which reaches only controllers on one L2 segment",
	},
	{
		Key:     "spec.networkPolicy",
		Since:   []string{"v1.35.11-stratum.0-rc.2", "v1.36.7-stratum.0-rc.2", "v1.37.3-stratum.0-rc.2"},
		Without: "nothing is denied between the namespaces it listed",
	},
}

// ConfigKeys returns the table.
func ConfigKeys() []ConfigKey { return append([]ConfigKey(nil), configKeys...) }

// ConfigKeysIn returns the keys of the table that c sets.
func ConfigKeysIn(c *ClusterConfig) []ConfigKey {
	var set []ConfigKey
	for _, k := range configKeys {
		present := inDocument(c.doc, strings.Split(k.Key, "."))
		if k.Present != nil {
			present = k.Present(c)
		}
		if present {
			set = append(set, k)
		}
	}
	return set
}

// inDocument reports whether doc has the key at path, whatever its value.
// Keys match case-insensitively, as the strict decode does, and a list is
// searched element by element, for a key beneath one.
func inDocument(doc any, path []string) bool {
	if len(path) == 0 {
		return true
	}
	switch v := doc.(type) {
	case map[string]any:
		for k, child := range v {
			if strings.EqualFold(k, path[0]) && inDocument(child, path[1:]) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if inDocument(child, path) {
				return true
			}
		}
	}
	return false
}

// ReadBy reports whether release r reads the key. An entry of Since that is
// not a release version counts for nothing, so a mistyped one refuses a
// rollback rather than letting it through.
func (k ConfigKey) ReadBy(r version.Release) bool {
	var newest version.Release
	listed := false
	for _, s := range k.Since {
		first, ok := version.ParseRelease(s)
		if !ok {
			continue
		}
		if r.SameLine(first) {
			return r.Compare(first) >= 0
		}
		if !listed || first.LineAfter(newest) {
			newest, listed = first, true
		}
	}
	return listed && r.LineAfter(newest)
}

// FirstRead says which releases first read the key, for an error message.
func (k ConfigKey) FirstRead() string {
	if len(k.Since) == 0 {
		return "read by no release yet"
	}
	return "first read by " + strings.Join(k.Since, ", ")
}
