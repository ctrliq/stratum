package cluster

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/version"
)

func TestNodeSpecValidate(t *testing.T) {
	good := NodeSpec{
		Labels:          map[string]string{"topology.kubernetes.io/zone": "rack-1", "gpu": ""},
		Taints:          []string{"stratum.ciq.com/unverified=true:NoSchedule", "dedicated:NoExecute"},
		RuntimeHandlers: map[string]string{"nvidia": "/usr/bin/nvidia-container-runtime"},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("a well-formed spec.node was refused: %v", err)
	}
	for name, n := range map[string]NodeSpec{
		"label key":              {Labels: map[string]string{"bad key": "x"}},
		"label value":            {Labels: map[string]string{"zone": "rack 1"}},
		"control-plane label":    {Labels: map[string]string{"stratum.ciq.com/control-plane": "true"}},
		"handler label":          {Labels: map[string]string{"runtime.stratum.ciq.com/nvidia": "true"}},
		"taint without effect":   {Taints: []string{"dedicated=gpu"}},
		"taint effect":           {Taints: []string{"dedicated=gpu:NoRun"}},
		"taint two colons":       {Taints: []string{"a:b:NoSchedule"}},
		"taint key":              {Taints: []string{"bad key:NoSchedule"}},
		"taint value":            {Taints: []string{"dedicated=bad value:NoSchedule"}},
		"engine taint":           {Taints: []string{"runtime.stratum.ciq.com/nvidia=true:NoSchedule"}},
		"taint declared twice":   {Taints: []string{"dedicated=a:NoSchedule", "dedicated=b:NoSchedule"}},
		"handler named runc":     {RuntimeHandlers: map[string]string{"runc": "/usr/bin/runc"}},
		"handler relative path":  {RuntimeHandlers: map[string]string{"nvidia": "nvidia-container-runtime"}},
		"handler metacharacters": {RuntimeHandlers: map[string]string{"nvidia": "/usr/bin/$(id)"}},
		"node-role label":        {Labels: map[string]string{"node-role.kubernetes.io/worker": ""}},
		"node-restriction label": {Labels: map[string]string{"node-restriction.kubernetes.io/tenant": "a"}},
		"deprecated zone label":  {Labels: map[string]string{"failure-domain.beta.kubernetes.io/zone": "r1"}},
		"deprecated type label":  {Labels: map[string]string{"beta.kubernetes.io/instance-type": "h200"}},
		"kubelet-owned hostname": {Labels: map[string]string{"kubernetes.io/hostname": "other"}},
		"k8s.io namespace":       {Labels: map[string]string{"example.k8s.io/x": "y"}},
	} {
		if err := n.Validate(); err == nil {
			t.Errorf("%s: %+v was accepted", name, n)
		}
	}
	selfLabels := NodeSpec{Labels: map[string]string{
		"topology.kubernetes.io/region": "eu", "foo.node.kubernetes.io/pool": "gpu", "kubelet.kubernetes.io/x": "y",
		"node.kubernetes.io/instance-type": "h200", "example.com/team": "ml",
	}}
	if err := selfLabels.Validate(); err != nil {
		t.Errorf("labels NodeRestriction lets a node set on itself were refused: %v", err)
	}
	same := NodeSpec{Taints: []string{"dedicated=a:NoSchedule", "dedicated=a:NoExecute"}}
	if err := same.Validate(); err != nil {
		t.Errorf("one key with two effects is two taints, and was refused: %v", err)
	}
}

func TestParseKeyValues(t *testing.T) {
	got, err := ParseKeyValues("--node-label", []string{"zone=rack-1", "gpu=", "a=b=c"})
	want := map[string]string{"zone": "rack-1", "gpu": "", "a": "b=c"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ParseKeyValues = %v, %v; want %v", got, err, want)
	}
	if got, err := ParseKeyValues("--node-label", nil); got != nil || err != nil {
		t.Errorf("no values = %v, %v; want nil, which a restart reads as not given", got, err)
	}
	for _, bad := range [][]string{{"zone"}, {"=rack-1"}, {"zone=a", "zone=b"}} {
		if _, err := ParseKeyValues("--node-label", bad); err == nil || !strings.Contains(err.Error(), "--node-label") {
			t.Errorf("ParseKeyValues(%q) = %v; want a refusal naming the flag", bad, err)
		}
	}
}

func TestMergeNodeSpecLetsAFlagReplaceTheFilesEntry(t *testing.T) {
	file := NodeSpec{
		Labels:          map[string]string{"zone": "rack-1", "team": "ml"},
		Taints:          []string{"dedicated=ml:NoSchedule", "stratum.ciq.com/unverified=true:NoSchedule"},
		RuntimeHandlers: map[string]string{"nvidia": "/usr/bin/nvidia-container-runtime"},
	}
	flags := NodeSpec{
		Labels:          map[string]string{"zone": "rack-2"},
		Taints:          []string{"dedicated=gpu:NoSchedule"},
		RuntimeHandlers: map[string]string{"gvisor": "/usr/local/bin/runsc"},
	}
	got := mergeNodeSpec(file, flags)
	want := NodeSpec{
		Labels:          map[string]string{"zone": "rack-2", "team": "ml"},
		Taints:          []string{"stratum.ciq.com/unverified=true:NoSchedule", "dedicated=gpu:NoSchedule"},
		RuntimeHandlers: map[string]string{"nvidia": "/usr/bin/nvidia-container-runtime", "gvisor": "/usr/local/bin/runsc"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mergeNodeSpec = %+v, want %+v", got, want)
	}
	if file.Labels["zone"] != "rack-1" {
		t.Error("the merge modified the config file's labels in place")
	}
	if got := mergeNodeSpec(NodeSpec{}, NodeSpec{}); !reflect.DeepEqual(got, NodeSpec{}) {
		t.Errorf("merging nothing = %+v, want the zero spec.node", got)
	}
}

func TestLoadConfigRefusesABadSpecNode(t *testing.T) {
	for name, yaml := range map[string]string{
		"engine label":         "spec:\n  node:\n    labels:\n      stratum.ciq.com/control-plane: \"true\"\n",
		"bad taint":            "spec:\n  node:\n    taints: [dedicated]\n",
		"handler named runc":   "spec:\n  node:\n    runtimeHandlers:\n      runc: /usr/bin/runc\n",
		"runtime class":        "spec:\n  runtimeClasses: [Nvidia]\n",
		"runtime class twice":  "spec:\n  runtimeClasses: [nvidia, nvidia]\n",
		"runtime class runc":   "spec:\n  runtimeClasses: [runc]\n",
		"misspelled node key":  "spec:\n  node:\n    label:\n      zone: a\n",
		"runtime classes list": "spec:\n  runtimeClasses: nvidia\n",
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("%s: LoadConfig accepted\n%s", name, yaml)
		}
	}
}

// executable writes an executable file standing in for a handler's runtime.
func executable(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nvidia-container-runtime")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWorkerJoinSavesItsNodeFacts(t *testing.T) {
	redirectJoinDirs(t)
	stubJoinHost(t, "gpu-1", "10.80.0.5", []byte("-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----\n"))
	recordTrust(t)
	bin := executable(t)

	_, err := PrepareWorker(context.Background(), WorkerOptions{
		Server: "https://cp:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa",
		ConfigNode: NodeSpec{Labels: map[string]string{"zone": "rack-1"}, RuntimeHandlers: map[string]string{"nvidia": bin}},
		Node:       NodeSpec{Taints: []string{"stratum.ciq.com/unverified=true:NoSchedule"}},
	})
	if err != nil {
		t.Fatalf("PrepareWorker = %v", err)
	}
	st := mustLoadState(t)
	if !reflect.DeepEqual(st.NodeLabels, map[string]string{"zone": "rack-1"}) ||
		!reflect.DeepEqual(st.NodeTaints, []string{"stratum.ciq.com/unverified=true:NoSchedule"}) ||
		!reflect.DeepEqual(st.RuntimeHandlers, map[string]string{"nvidia": bin}) {
		t.Errorf("saved node facts = labels %v, taints %v, handlers %v; want the file's and the flags'", st.NodeLabels, st.NodeTaints, st.RuntimeHandlers)
	}
	if !st.NodeTaintsCheckPending {
		t.Error("a join with taints saved no pending check that its Node carries them")
	}
}

// A build's default taints apply only to a join that names no taint, from its
// flags or its file; a join that names one registers with exactly its own.
func TestJoinNodeSpecDefaultTaints(t *testing.T) {
	const hold, own = "stratum.ciq.com/unverified=true:NoSchedule", "dedicated=ml:NoSchedule"
	for name, tc := range map[string]struct {
		file, flags NodeSpec
		defaults    []string
		want        []string
	}{
		"no defaults":         {},
		"defaults":            {defaults: []string{hold}, want: []string{hold}},
		"a flag taint":        {flags: NodeSpec{Taints: []string{own}}, defaults: []string{hold}, want: []string{own}},
		"a file taint":        {file: NodeSpec{Taints: []string{own}}, defaults: []string{hold}, want: []string{own}},
		"labels alone":        {flags: NodeSpec{Labels: map[string]string{"zone": "a"}}, defaults: []string{hold}, want: []string{hold}},
		"no taints, no build": {flags: NodeSpec{Labels: map[string]string{"zone": "a"}}},
	} {
		got, err := JoinNodeSpec(tc.file, tc.flags, tc.defaults)
		if err != nil || !reflect.DeepEqual(got.Taints, tc.want) {
			t.Errorf("%s: JoinNodeSpec taints = %v, %v; want %v", name, got.Taints, err, tc.want)
		}
	}
	defaults := []string{hold}
	got, _ := JoinNodeSpec(NodeSpec{}, NodeSpec{}, defaults)
	got.Taints[0] = "changed"
	if defaults[0] != hold {
		t.Error("the join's taints share the build's default slice")
	}
	if _, err := JoinNodeSpec(NodeSpec{}, NodeSpec{}, []string{"dedicated"}); err == nil {
		t.Error("JoinNodeSpec accepted a default taint with no effect")
	}
	if err := ValidateDefaultJoinTaints([]string{"dedicated"}); err == nil || !strings.Contains(err.Error(), "default join taints") {
		t.Errorf("ValidateDefaultJoinTaints = %v, want the default join taints refused", err)
	}
	if err := ValidateDefaultJoinTaints(nil); err != nil {
		t.Errorf("ValidateDefaultJoinTaints(nil) = %v", err)
	}
}

// A join that names no taint saves the build's default taints as it saves an
// operator's, with the check that its Node carries them; a join that names one
// saves only its own.
func TestWorkerJoinSavesTheDefaultTaints(t *testing.T) {
	const hold = "stratum.ciq.com/unverified=true:NoSchedule"
	for name, tc := range map[string]struct {
		node NodeSpec
		want []string
	}{
		"none named": {want: []string{hold}},
		"one named":  {node: NodeSpec{Taints: []string{"dedicated=ml:NoSchedule"}}, want: []string{"dedicated=ml:NoSchedule"}},
	} {
		t.Run(name, func(t *testing.T) {
			redirectJoinDirs(t)
			stubJoinHost(t, "gpu-1", "10.80.0.5", []byte("-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----\n"))
			recordTrust(t)
			if _, err := PrepareWorker(context.Background(), WorkerOptions{
				Server: "https://cp:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa",
				Node: tc.node, DefaultTaints: []string{hold},
			}); err != nil {
				t.Fatalf("PrepareWorker = %v", err)
			}
			st := mustLoadState(t)
			if !reflect.DeepEqual(st.NodeTaints, tc.want) || !st.NodeTaintsCheckPending {
				t.Errorf("saved taints %v (check pending %t), want %v with the check pending", st.NodeTaints, st.NodeTaintsCheckPending, tc.want)
			}
		})
	}
}

// A join refuses a bad or uninstalled spec.node before it touches the host:
// the host-preparation and directory seams fail the test if reached.
func TestWorkerJoinRefusesBadNodeFactsBeforeTheHost(t *testing.T) {
	for name, o := range map[string]WorkerOptions{
		"engine-owned label": {Node: NodeSpec{Labels: map[string]string{"runtime.stratum.ciq.com/x": "true"}}},
		"bad taint":          {ConfigNode: NodeSpec{Taints: []string{"dedicated"}}},
		"missing binary":     {Node: NodeSpec{RuntimeHandlers: map[string]string{"nvidia": "/nonexistent/nvidia-container-runtime"}}},
	} {
		t.Run(name, func(t *testing.T) {
			redirectJoinDirs(t)
			stubJoinHost(t, "gpu-1", "10.80.0.5", nil)
			hostDirs = func() error { t.Fatal("the join created directories before refusing spec.node"); return nil }
			hostPrereqs = func(host.PrereqOptions) error {
				t.Fatal("the join prepared the host before refusing spec.node")
				return nil
			}
			o.Server, o.Token, o.CAHash = "https://cp:6443", "abcdef.0123456789abcdef", "sha256:aa"
			if _, err := PrepareWorker(context.Background(), o); err == nil {
				t.Fatal("PrepareWorker accepted it")
			}
		})
	}
}

func TestWorkerRestartNodeFacts(t *testing.T) {
	bin := executable(t)
	saved := &NodeState{Role: "worker", Hostname: "w1", NodeIP: "192.0.2.8", KubeletNodeIP: "192.0.2.8",
		NodeLabels: map[string]string{"zone": "rack-1"}, NodeTaints: []string{"dedicated=ml:NoSchedule"},
		RuntimeHandlers: map[string]string{"nvidia": bin}}

	t.Run("a bare restart keeps what the join saved", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		st, err := PrepareWorker(context.Background(), WorkerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got := mustLoadState(t)
		for _, s := range []*NodeState{st, got} {
			if !reflect.DeepEqual(s.NodeLabels, saved.NodeLabels) || !reflect.DeepEqual(s.NodeTaints, saved.NodeTaints) || !reflect.DeepEqual(s.RuntimeHandlers, saved.RuntimeHandlers) {
				t.Errorf("node facts = %v %v %v, want the saved ones kept", s.NodeLabels, s.NodeTaints, s.RuntimeHandlers)
			}
		}
	})

	t.Run("a flag replaces its field and the others stay", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		moved := map[string]string{"nvidia": bin, "gvisor": bin}
		st, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{RuntimeHandlers: moved}})
		if err != nil {
			t.Fatal(err)
		}
		got := mustLoadState(t)
		for _, s := range []*NodeState{st, got} {
			if !reflect.DeepEqual(s.RuntimeHandlers, moved) {
				t.Errorf("runtime handlers = %v, want the restart's %v", s.RuntimeHandlers, moved)
			}
			if !reflect.DeepEqual(s.NodeLabels, saved.NodeLabels) || !reflect.DeepEqual(s.NodeTaints, saved.NodeTaints) {
				t.Errorf("labels %v, taints %v; want the fields no flag gave kept", s.NodeLabels, s.NodeTaints)
			}
		}
	})

	t.Run("a restart's --node-label replaces the saved labels", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		moved := map[string]string{"zone": "rack-2"}
		st, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{Labels: moved}})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*NodeState{st, mustLoadState(t)} {
			if !reflect.DeepEqual(s.NodeLabels, moved) || !reflect.DeepEqual(s.RuntimeHandlers, saved.RuntimeHandlers) {
				t.Errorf("labels %v, handlers %v; want the restart's labels and the saved handlers", s.NodeLabels, s.RuntimeHandlers)
			}
		}
	})

	t.Run("a restart's --node-label keeps the handlers saved while it started", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		applied := map[string]string{"gvisor": bin}
		hostPrereqs = func(host.PrereqOptions) error {
			return nodestate.Mutate(func(cur *NodeState) error { cur.RuntimeHandlers = applied; return nil })
		}
		moved := map[string]string{"zone": "rack-2"}
		st, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{Labels: moved}})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*NodeState{st, mustLoadState(t)} {
			if !reflect.DeepEqual(s.NodeLabels, moved) || !reflect.DeepEqual(s.RuntimeHandlers, applied) {
				t.Errorf("labels %v, handlers %v; want the restart's labels and the handlers saved meanwhile", s.NodeLabels, s.RuntimeHandlers)
			}
		}
	})

	t.Run("a restart refuses taints other than those it joined with", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		hostPrereqs = func(host.PrereqOptions) error {
			t.Fatal("the restart prepared the host before refusing --node-taint")
			return nil
		}
		_, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{Taints: []string{"dedicated=gpu:NoSchedule"}}})
		if err == nil || !strings.Contains(err.Error(), "stratum kubectl taint node w1") {
			t.Fatalf("PrepareWorker = %v, want a refusal pointing at kubectl taint", err)
		}
		if got := mustLoadState(t); !reflect.DeepEqual(got.NodeTaints, saved.NodeTaints) {
			t.Errorf("taints = %v, want the joined ones untouched", got.NodeTaints)
		}
		stubWorkerStartHost(t)
		if _, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{Taints: saved.NodeTaints}}); err != nil {
			t.Errorf("repeating the joined taints was refused: %v", err)
		}
	})

	t.Run("a bad value refuses before the host and saves nothing", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		hostPrereqs = func(host.PrereqOptions) error {
			t.Fatal("the restart prepared the host before refusing spec.node")
			return nil
		}
		_, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{Labels: map[string]string{"stratum.ciq.com/control-plane": "true"}}})
		if err == nil || !strings.Contains(err.Error(), "nothing was saved") {
			t.Fatalf("PrepareWorker = %v, want a refusal", err)
		}
		if got := mustLoadState(t); !reflect.DeepEqual(got.NodeLabels, saved.NodeLabels) {
			t.Errorf("labels = %v, want the saved ones untouched", got.NodeLabels)
		}
	})

	t.Run("a missing binary does not refuse a restart", func(t *testing.T) {
		workerScratchHost(t)
		stubWorkerStartHost(t)
		if err := SaveState(saved); err != nil {
			t.Fatal(err)
		}
		gone := map[string]string{"nvidia": "/nonexistent/nvidia-container-runtime"}
		if _, err := PrepareWorker(context.Background(), WorkerOptions{Node: NodeSpec{RuntimeHandlers: gone}}); err != nil {
			t.Fatalf("PrepareWorker = %v; a restart must not refuse a handler whose binary is mid-reinstall", err)
		}
		if got := mustLoadState(t); !reflect.DeepEqual(got.RuntimeHandlers, gone) {
			t.Errorf("runtime handlers = %v, want %v saved", got.RuntimeHandlers, gone)
		}
	})
}

// A worker restart reads only spec.selinux from its file; a spec.node it
// ignores, valid or not, must not cost it that setting.
func TestWorkerSELinuxIgnoresSpecNode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "spec:\n  selinux: false\n  node:\n    labels:\n      stratum.ciq.com/control-plane: \"true\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	optOut, set, err := WorkerSELinux(path)
	if err != nil || !set || !optOut {
		t.Errorf("WorkerSELinux = %v, %v, %v; want spec.selinux: false read despite a spec.node the restart ignores", optOut, set, err)
	}
	if _, err := LoadWorkerConfig(path); err == nil {
		t.Error("a worker join accepted the engine-owned label")
	}
}

func TestSameTaintsComparesTheSetNotTheSpelling(t *testing.T) {
	joined := []string{"dedicated:NoSchedule", "stratum.ciq.com/unverified=true:NoSchedule"}
	for _, same := range [][]string{
		{"stratum.ciq.com/unverified=true:NoSchedule", "dedicated:NoSchedule"},
		{"dedicated=:NoSchedule", "stratum.ciq.com/unverified=true:NoSchedule"},
	} {
		if !sameTaints(same, joined) {
			t.Errorf("sameTaints(%v, %v) = false; they declare the same taints", same, joined)
		}
	}
	for _, other := range [][]string{
		{"dedicated:NoSchedule"},
		{"dedicated:NoExecute", "stratum.ciq.com/unverified=true:NoSchedule"},
		{"dedicated=gpu:NoSchedule", "stratum.ciq.com/unverified=true:NoSchedule"},
	} {
		if sameTaints(other, joined) {
			t.Errorf("sameTaints(%v, %v) = true; they differ", other, joined)
		}
	}
}

func TestControlPlaneRestartWarnsOnceWhenItsTaintsChange(t *testing.T) {
	cases := []struct {
		name string
		prev *NodeState
		cfg  []string
		warn bool
	}{
		{"first boot registers the file's taints", nil, []string{"stratum.ciq.com/unverified=true:NoSchedule"}, false},
		{"a changed list warns", &NodeState{NodeTaints: []string{"dedicated=gpu:NoSchedule"}}, []string{"stratum.ciq.com/unverified=true:NoSchedule"}, true},
		{"an added taint warns", &NodeState{}, []string{"stratum.ciq.com/unverified=true:NoSchedule"}, true},
		{"the same set in another order and spelling does not warn",
			&NodeState{NodeTaints: []string{"b:NoExecute", "dedicated=:NoSchedule"}}, []string{"dedicated:NoSchedule", "b:NoExecute"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &NodeState{Hostname: "cp1", NodeTaints: tc.cfg}
			var w strings.Builder
			warnChangedTaints(&w, st, tc.prev)
			if got := strings.Contains(w.String(), "stratum kubectl taint node cp1"); got != tc.warn {
				t.Errorf("warned %v (%q), want %v", got, w.String(), tc.warn)
			}
			if !reflect.DeepEqual(st.NodeTaints, tc.cfg) {
				t.Errorf("NodeTaints = %q, want the file's %q: a Node that registers again takes it", st.NodeTaints, tc.cfg)
			}
		})
	}
}

func TestWorkerRestartSaysWhatItReplaces(t *testing.T) {
	bin := executable(t)
	saved := &NodeState{Role: "worker", Hostname: "w1", NodeIP: "192.0.2.8", KubeletNodeIP: "192.0.2.8",
		NodeLabels: map[string]string{"zone": "rack-1"}, RuntimeHandlers: map[string]string{"nvidia": bin}}
	for name, tc := range map[string]struct {
		node       NodeSpec
		want       string
		wantLabels map[string]string
	}{
		"--node-label": {
			node:       NodeSpec{Labels: map[string]string{"zone": "rack-2"}},
			want:       "stratum: --node-label replaces the labels this worker saved (zone=rack-1 -> zone=rack-2)\n",
			wantLabels: map[string]string{"zone": "rack-2"},
		},
		"--runtime-handler": {
			node:       NodeSpec{RuntimeHandlers: map[string]string{"gvisor": bin}},
			want:       "stratum: --runtime-handler replaces the runtime handlers this worker saved (nvidia=" + bin + " -> gvisor=" + bin + ")\n",
			wantLabels: saved.NodeLabels,
		},
		"--clear-node-labels": {
			node:       NodeSpec{Labels: map[string]string{}},
			want:       "stratum: --clear-node-labels removes the labels this worker saved (zone=rack-1)\n",
			wantLabels: nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			workerScratchHost(t)
			stubWorkerStartHost(t)
			if err := SaveState(saved); err != nil {
				t.Fatal(err)
			}
			out := captureWorkerOutput(t, func() {
				if _, err := PrepareWorker(context.Background(), WorkerOptions{Node: tc.node}); err != nil {
					t.Error(err)
				}
			})
			if !strings.Contains(out, tc.want) {
				t.Errorf("output %q does not say %q", out, tc.want)
			}
			if got := mustLoadState(t).NodeLabels; !reflect.DeepEqual(got, tc.wantLabels) {
				t.Errorf("saved labels = %v, want %v", got, tc.wantLabels)
			}
		})
	}
}

func TestWorkerRejoinKeepsTheLabelsItAppliedToPrune(t *testing.T) {
	redirectJoinDirs(t)
	ca := []byte("-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----\n")
	stubJoinHost(t, "gpu-1", "10.80.0.5", ca)
	recordTrust(t)
	if err := os.MkdirAll(version.PKIDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version.PKIDir, pki.RootCAName+".crt"), ca, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveState(&NodeState{Role: "worker", Hostname: "gpu-1", AppliedNodeLabels: []string{"pool"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareWorker(context.Background(), WorkerOptions{
		Server: "https://cp:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa",
	}); err != nil {
		t.Fatalf("PrepareWorker = %v", err)
	}
	if got := mustLoadState(t).AppliedNodeLabels; !slices.Equal(got, []string{"pool"}) {
		t.Errorf("AppliedNodeLabels = %v after a rejoin, want [pool] kept so the Node's old label is pruned", got)
	}
}

// Reusing a worker's hostname in another cluster must not let its old label
// record remove labels another writer placed on that cluster's Node.
func TestWorkerJoinToAnotherClusterDropsTheLabelRecord(t *testing.T) {
	redirectJoinDirs(t)
	stubJoinHost(t, "gpu-1", "10.80.0.5", []byte("-----BEGIN CERTIFICATE-----\nnew-ca\n-----END CERTIFICATE-----\n"))
	recordTrust(t)
	if err := os.MkdirAll(version.PKIDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version.PKIDir, pki.RootCAName+".crt"), []byte("-----BEGIN CERTIFICATE-----\nold-ca\n-----END CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveState(&NodeState{Role: "worker", Hostname: "gpu-1", ClusterDNSIP: "10.0.0.10", AppliedNodeLabels: []string{"pool"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareWorker(context.Background(), WorkerOptions{
		Server: "https://cp:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa",
	}); err != nil {
		t.Fatalf("PrepareWorker = %v", err)
	}
	st := mustLoadState(t)
	if len(st.AppliedNodeLabels) != 0 || st.ClusterDNSIP != "" {
		t.Errorf("new cluster inherited label ownership %v and DNS IP %q", st.AppliedNodeLabels, st.ClusterDNSIP)
	}
}

// A worker rejoining under a new hostname registers a new Node, so the record
// of the labels it put on the old one is dropped, not pruned from the new one.
func TestWorkerRejoinUnderANewHostnameDropsTheLabelRecord(t *testing.T) {
	redirectJoinDirs(t)
	stubJoinHost(t, "gpu-2", "10.80.0.5", []byte("-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----\n"))
	recordTrust(t)
	if err := SaveState(&NodeState{Role: "worker", Hostname: "gpu-1", AppliedNodeLabels: []string{"pool"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareWorker(context.Background(), WorkerOptions{
		Server: "https://cp:6443", Token: "abcdef.0123456789abcdef", CAHash: "sha256:aa",
	}); err != nil {
		t.Fatalf("PrepareWorker = %v", err)
	}
	st := mustLoadState(t)
	if st.Hostname != "gpu-2" || st.AppliedNodeLabels != nil {
		t.Errorf("hostname %q, AppliedNodeLabels = %v after a rejoin as gpu-2, want no record from gpu-1", st.Hostname, st.AppliedNodeLabels)
	}
}
