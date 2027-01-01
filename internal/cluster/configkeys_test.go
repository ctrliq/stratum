package cluster

import (
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/version"
)

// baselineConfigKeys are the keys ClusterConfig had before configKeys existed,
// which the table does not cover. It only ever shrinks, when a key is removed
// from ClusterConfig or moved into configKeys with the releases that first
// read it: a key added to ClusterConfig goes in configKeys, never here.
var baselineConfigKeys = []string{
	"apiVersion",
	"kind",
	"spec",
	"spec.certRenew",
	"spec.cis",
	"spec.dashboard",
	"spec.dashboard.enableNodeShell",
	"spec.dashboard.enabled",
	"spec.dashboard.nodePort",
	"spec.dashboard.publicURL",
	"spec.dashboard.tlsSecretName",
	"spec.dashboard.tokenSecrets",
	"spec.network",
	"spec.network.cilium",
	"spec.network.cilium.autoDirectNodeRoutes",
	"spec.network.cilium.bgpControlPlane",
	"spec.network.cilium.devices",
	"spec.network.cilium.ipv4NativeRoutingCIDR",
	"spec.network.cilium.ipv6NativeRoutingCIDR",
	"spec.network.cilium.mtu",
	"spec.network.cilium.routingMode",
	"spec.network.clusterDomain",
	"spec.network.nodeIP",
	"spec.network.podCIDR",
	"spec.network.serviceCIDR",
	"spec.node",
	"spec.node.labels",
	"spec.node.runtimeHandlers",
	"spec.node.taints",
	"spec.operator",
	"spec.profile",
	"spec.runtimeClasses",
	"spec.selinux",
	"spec.snapshots",
	"spec.snapshots.dir",
	"spec.snapshots.disabled",
	"spec.snapshots.intervalHours",
	"spec.snapshots.retain",
	"spec.snapshots.s3",
	"spec.snapshots.s3.bucket",
	"spec.snapshots.s3.endpoint",
	"spec.snapshots.s3.pathStyle",
	"spec.snapshots.s3.prefix",
	"spec.snapshots.s3.region",
	"spec.storage",
	"spec.storage.default",
	"spec.vip",
	"spec.vip.address",
	"spec.vip.interface",
}

// coveredConfigKeys are, for each key of configKeys, the keys beneath it that
// its first release already reads, so its entry speaks for them. A key added
// beneath one later is read by a later release than its parent, and a release
// between the two refuses it: it gets its own entry in configKeys, with its own
// first release, and is never added here.
var coveredConfigKeys = map[string][]string{
	"spec.snapshots.nodeState": {
		"spec.snapshots.nodeState.recipients",
	},
	"spec.vip.bgp": {
		"spec.vip.bgp.holdTime",
		"spec.vip.bgp.keepaliveTime",
		"spec.vip.bgp.localASN",
		"spec.vip.bgp.peers",
		"spec.vip.bgp.peers.address",
		"spec.vip.bgp.peers.asn",
		"spec.vip.bgp.peers.multihop",
		"spec.vip.bgp.peers.port",
		"spec.vip.bgp.routerID",
		"spec.vip.bgp.sourceAddress",
	},
	"spec.networkPolicy": {
		"spec.networkPolicy.defaultDeny",
		"spec.networkPolicy.defaultDeny.namespaces",
	},
}

// configKeyPaths is every key ClusterConfig decodes, by its path in the file.
func configKeyPaths(t reflect.Type, prefix string, into *[]string) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "" || name == "-" {
			continue
		}
		path := prefix + name
		*into = append(*into, path)
		configKeyPaths(f.Type, path+".", into)
	}
}

// under reports whether path is key or a key beneath it.
func under(path, key string) bool {
	return path == key || strings.HasPrefix(path, key+".")
}

// TestConfigKeysCoverEveryNewKey: the config is strict, so a release that does
// not read a key refuses a config that sets it, and a rollback onto one leaves
// a control plane that never starts. Every key is therefore either one that
// predates the table the rollback consults, or in it: as an entry of its own,
// or as a key its parent's entry was first released with. A key merely beneath
// an entry is not covered by it, since it can be newer than the entry.
func TestConfigKeysCoverEveryNewKey(t *testing.T) {
	var paths []string
	configKeyPaths(reflect.TypeFor[ClusterConfig](), "", &paths)
	sort.Strings(paths)

	tabled := func(p string) bool {
		return slices.ContainsFunc(configKeys, func(k ConfigKey) bool {
			return p == k.Key || slices.Contains(coveredConfigKeys[k.Key], p)
		})
	}
	for _, p := range paths {
		if !tabled(p) && !slices.Contains(baselineConfigKeys, p) {
			t.Errorf("config key %s is new: add it to configKeys with the first release that reads it "+
				"(not to baselineConfigKeys or coveredConfigKeys), so `stratum rollback` refuses a build that would refuse it", p)
		}
	}
	for key, covered := range coveredConfigKeys {
		if !slices.ContainsFunc(configKeys, func(k ConfigKey) bool { return k.Key == key }) {
			t.Errorf("coveredConfigKeys lists keys beneath %s, which configKeys does not have", key)
		}
		for _, p := range covered {
			if !slices.Contains(paths, p) {
				t.Errorf("coveredConfigKeys lists %s, which ClusterConfig no longer has: remove it", p)
			}
			if p == key || !under(p, key) {
				t.Errorf("coveredConfigKeys lists %s for %s, which it is not beneath", p, key)
			}
			if slices.ContainsFunc(configKeys, func(k ConfigKey) bool { return k.Key == p }) {
				t.Errorf("coveredConfigKeys lists %s, which has its own entry in configKeys: it is in one or the other", p)
			}
		}
	}
	for _, p := range baselineConfigKeys {
		if !slices.Contains(paths, p) {
			t.Errorf("baselineConfigKeys lists %s, which ClusterConfig no longer has: remove it", p)
		}
		for _, k := range configKeys {
			if under(p, k.Key) {
				t.Errorf("baselineConfigKeys lists %s, which configKeys covers as %s: it is in one or the other", p, k.Key)
			}
		}
	}
	for _, k := range configKeys {
		if !slices.Contains(paths, k.Key) {
			t.Errorf("configKeys lists %s, which ClusterConfig does not have", k.Key)
		}
	}
}

// TestConfigKeysTableIsWellFormed: every entry names its key and says what
// removing it costs, and each Since is a
// release tag, one per release line. A mistyped tag would otherwise count for
// nothing and refuse every rollback of a config with the key.
func TestConfigKeysTableIsWellFormed(t *testing.T) {
	for _, k := range ConfigKeys() {
		if k.Key == "" || k.Without == "" {
			t.Errorf("configKeys entry %+v needs a Key and a Without", k)
		}
		var lines []version.Release
		for _, s := range k.Since {
			r, ok := version.ParseRelease(s)
			if !ok {
				t.Errorf("%s: Since %q is not a release tag", k.Key, s)
				continue
			}
			if slices.ContainsFunc(lines, r.SameLine) {
				t.Errorf("%s: Since lists two releases on %q's release line; keep the first", k.Key, s)
			}
			lines = append(lines, r)
		}
	}
}

func TestConfigKeysIn(t *testing.T) {
	load := func(doc string) *ClusterConfig {
		t.Helper()
		c, err := LoadConfig(writeCfg(t, doc))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	keys := func(c *ClusterConfig) []string {
		var got []string
		for _, k := range ConfigKeysIn(c) {
			got = append(got, k.Key)
		}
		return got
	}
	if got := keys(load("spec:\n  vip:\n    address: 10.0.0.20\n")); len(got) != 0 {
		t.Errorf("a config without the block sets %v, want no tabled key", got)
	}
	// `bgp: false` is the bool every release reads.
	if got := keys(load("spec:\n  vip:\n    address: 10.0.0.20\n    bgp: false\n")); len(got) != 0 {
		t.Errorf("a config with bgp: false sets %v, want no tabled key", got)
	}
	block := "spec:\n  vip:\n    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 10.0.0.1, asn: 64500}]\n"
	if got := keys(load(block)); !slices.Equal(got, []string{"spec.vip.bgp"}) {
		t.Errorf("a config with a spec.vip.bgp block sets %v, want spec.vip.bgp", got)
	}
	// A key with no Present counts whatever its value: this build loads a
	// null or bare spec.networkPolicy as no block, and a release that does
	// not know the key refuses it all the same.
	for _, doc := range []string{
		"spec:\n  networkPolicy:\n    defaultDeny:\n      namespaces: [tenant-a]\n",
		"spec:\n  networkPolicy: {}\n",
		"spec:\n  networkPolicy: null\n",
		"spec:\n  networkPolicy:\n",
	} {
		if got := keys(load(doc)); !slices.Equal(got, []string{"spec.networkPolicy"}) {
			t.Errorf("%q sets %v, want spec.networkPolicy", doc, got)
		}
	}
	if got := keys(load("spec:\n  snapshots:\n    nodeState: {}\n")); !slices.Equal(got, []string{"spec.snapshots.nodeState"}) {
		t.Errorf("a config with a spec.snapshots.nodeState block sets %v, want spec.snapshots.nodeState", got)
	}
	if got := keys(load("spec:\n  snapshots:\n    retain: 3\n")); len(got) != 0 {
		t.Errorf("a config with other snapshot keys sets %v, want no tabled key", got)
	}
	if got := keys(&ClusterConfig{}); len(got) != 0 {
		t.Errorf("a config built in code, with no file, sets %v, want no tabled key", got)
	}
}

// TestInDocument: a key is found by its path whatever its value, in any
// letter case, and beneath a list; a key of the same name elsewhere is not it.
func TestInDocument(t *testing.T) {
	for _, tc := range []struct {
		name, doc, key string
		want           bool
	}{
		{"null", "spec:\n  networkPolicy: null\n", "spec.networkPolicy", true},
		{"other case", "Spec:\n  NetworkPolicy: {}\n", "spec.networkPolicy", true},
		{"beneath a list", "spec:\n  vip:\n    bgp:\n      peers:\n      - address: 10.0.0.1\n      - bfd: true\n", "spec.vip.bgp.peers.bfd", true},
		{"absent", "spec:\n  vip:\n    address: 10.0.0.20\n", "spec.networkPolicy", false},
		{"elsewhere", "spec:\n  network:\n    networkPolicy: x\n", "spec.networkPolicy", false},
		{"empty file", "", "spec.networkPolicy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := yaml.Unmarshal([]byte(tc.doc), &doc); err != nil {
				t.Fatal(err)
			}
			if got := inDocument(doc, strings.Split(tc.key, ".")); got != tc.want {
				t.Errorf("inDocument(%s) = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
}

// TestConfigKeyReadBy: a release reads a key from its own line's first release
// on, a candidate of that release included; a line newer than every listed one
// has it from its first release; a line the change was never released on does
// not, however late its patch.
func TestConfigKeyReadBy(t *testing.T) {
	parse := func(s string) version.Release {
		t.Helper()
		r, ok := version.ParseRelease(s)
		if !ok {
			t.Fatalf("ParseRelease(%q) refused", s)
		}
		return r
	}
	for _, tc := range []struct {
		since []string
		build string
		want  bool
	}{
		{nil, "v1.37.3-stratum.0", false},
		{nil, "v1.99.0-stratum.0", false},

		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.3-stratum.0-rc.1", false},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.3-stratum.0-rc.2", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.3-stratum.0-rc.10", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.3-stratum.0", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.3-stratum.1-rc.1", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.2-stratum.0", false},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.2-stratum.4", false},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.37.4-stratum.0-rc.1", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.38.0-stratum.0-rc.1", true},
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v2.0.0-stratum.0-rc.1", true},
		// An older line's later patch never got the change.
		{[]string{"v1.37.3-stratum.0-rc.2"}, "v1.36.99-stratum.0", false},

		{[]string{"v1.37.3-stratum.0"}, "v1.37.3-stratum.0-rc.9", false},
		{[]string{"v1.37.3-stratum.1"}, "v1.37.3-stratum.0", false},

		// Landed on 1.38 and backported to 1.37, not to 1.36.
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.37.4-stratum.0", false},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.37.5-stratum.0", true},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.38.0-stratum.0", false},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.38.1-stratum.0-rc.1", false},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.38.1-stratum.0", true},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.39.0-stratum.0-rc.1", true},
		{[]string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}, "v1.36.9-stratum.0", false},
		// Backported past a line: the line between has no release with it.
		{[]string{"v1.38.1-stratum.0", "v1.36.9-stratum.0"}, "v1.37.9-stratum.0", false},

		// A mistyped entry counts for nothing.
		{[]string{"1.37.3"}, "v1.38.0-stratum.0", false},
		{[]string{"v1.37.3-stratum.0", "typo"}, "v1.37.3-stratum.0", true},
	} {
		k := ConfigKey{Key: "spec.x", Since: tc.since}
		if got := k.ReadBy(parse(tc.build)); got != tc.want {
			t.Errorf("a key first read by %v, read by %s = %v, want %v", tc.since, tc.build, got, tc.want)
		}
	}
}

func TestConfigKeyFirstRead(t *testing.T) {
	if got := (ConfigKey{}).FirstRead(); got != "read by no release yet" {
		t.Errorf("FirstRead with no release = %q", got)
	}
	k := ConfigKey{Since: []string{"v1.38.1-stratum.0", "v1.37.5-stratum.0"}}
	if got := k.FirstRead(); got != "first read by v1.38.1-stratum.0, v1.37.5-stratum.0" {
		t.Errorf("FirstRead = %q", got)
	}
}
