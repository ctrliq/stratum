package uninstall

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/supervisor"
	"github.com/ctrliq/stratum/internal/version"
)

// winHost is a Windows worker's host for a teardown: it records what the
// teardown does to it, in order, and plays the node's containerd.
type winHost struct {
	events     []string
	unelevated bool
	svc        host.ServiceStatus
	supervised bool
	kubelet    bool
	tasks      map[string]string
	sandboxes  []string
	containers []string
	images     []string
	fail       map[string]error
}

func (h *winHost) record(e string) error {
	h.events = append(h.events, e)
	return h.fail[e]
}

func (h *winHost) ctr(args ...string) (string, error) {
	cmd := strings.Join(args, " ")
	if err := h.fail["ctr "+cmd]; err != nil {
		return "", err
	}
	switch {
	case cmd == "namespaces ls -q":
		return "k8s.io\n", nil
	case cmd == "-n k8s.io tasks ls":
		out := "TASK    PID    STATUS\n"
		for _, id := range slices.Sorted(func(yield func(string) bool) {
			for id := range h.tasks {
				if !yield(id) {
					return
				}
			}
		}) {
			out += id + "    100    " + h.tasks[id] + "\n"
		}
		return out, nil
	case strings.HasPrefix(cmd, "-n k8s.io tasks kill"):
		h.events = append(h.events, "ctr "+cmd)
		h.tasks[args[len(args)-1]] = "STOPPED"
		return "", nil
	case strings.HasPrefix(cmd, "-n k8s.io tasks delete"):
		h.events = append(h.events, "ctr "+cmd)
		delete(h.tasks, args[len(args)-1])
		return "", nil
	case cmd == "-n k8s.io sandboxes ls":
		return "ID    CREATED    SANDBOXER\n" + strings.Join(h.sandboxes, "    now    podsandbox\n") + "\n", nil
	case strings.HasPrefix(cmd, "-n k8s.io sandboxes rm"):
		h.events = append(h.events, "ctr "+cmd)
		id := args[len(args)-1]
		h.sandboxes = slices.DeleteFunc(h.sandboxes, func(s string) bool { return s == id })
		return "", nil
	case cmd == "-n k8s.io containers ls -q":
		return strings.Join(h.containers, "\n"), nil
	case cmd == "-n k8s.io images ls -q":
		return strings.Join(h.images, "\n"), nil
	case strings.HasPrefix(cmd, "-n k8s.io containers rm"):
		h.events = append(h.events, "ctr "+cmd)
		h.containers = nil
		return "", nil
	case strings.HasPrefix(cmd, "-n k8s.io images rm"):
		h.events = append(h.events, "ctr "+cmd)
		h.images = nil
		return "", nil
	}
	return "", errors.New("the fake containerd has no answer for: ctr " + cmd)
}

func (h *winHost) effects() *winEffects {
	return &winEffects{
		elevated: func() bool { return !h.unelevated },
		acquireNodeLock: func() (func(), error) {
			return func() { h.events = append(h.events, "release the node lock") }, h.fail["node lock"]
		},
		acquireEtcdDataLock: func() (func(), error) { return func() {}, h.fail["data lock"] },
		service:             func() (host.ServiceStatus, error) { return h.svc, h.fail["query the service"] },
		supervisorRunning:   func() bool { return h.supervised },
		supervisorStatus: func() (map[string]supervisor.ProcStatus, error) {
			return map[string]supervisor.ProcStatus{"kubelet": {Name: "kubelet", Running: h.kubelet}}, nil
		},
		stopSupervised: func(name string) error {
			h.kubelet = false
			return h.record("stop " + name)
		},
		startSupervised: func(name string) error {
			h.kubelet = true
			return h.record("start " + name)
		},
		ctrRun: h.ctr,
		stopService: func() error {
			h.supervised = false
			return h.record("stop the service")
		},
		removeService: func() error { return h.record("remove the service") },
		removeFirewallRules: func() ([]string, error) {
			return []string{"stratum-kubelet"}, h.record("remove the firewall rules")
		},
		removeNetwork: func() ([]string, error) {
			return []string{"the pod network stratum"}, h.record("remove the pod network")
		},
		removeNodeRoutes: func() error { return h.record("remove the node routes") },
		nodeMarker: func() (func(string, time.Time) error, error) {
			return func(node string, _ time.Time) error { return h.record("mark " + node) }, nil
		},
		loadNodeState: func() (*nodestate.NodeState, error) {
			return &nodestate.NodeState{Role: "worker", Hostname: "win-1"}, nil
		},
		removeAll: func(path string) error {
			if err := h.record("remove " + path); err != nil {
				return err
			}
			return os.RemoveAll(path)
		},
		firewallRuleNames: []string{"stratum-kubelet", "stratum-nodeports-tcp", "stratum-nodeports-udp"},
		networkName:       "stratum",
	}
}

// winWorkerLayout lays a Windows worker's files out under a temp directory:
// the three roots in the directory they share, the lock files beside them,
// and the installed binary with what upgrades left beside it. It returns the
// shared directory.
func winWorkerLayout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "ProgramData", "stratum")
	swap(t, &version.DataDir, filepath.Join(home, "data"))
	swap(t, &version.ConfDir, filepath.Join(home, "etc"))
	swap(t, &version.RunDir, filepath.Join(home, "run"))
	swap(t, &version.StratumInstallPath, filepath.Join(root, "Program Files", "stratum", "stratum.exe"))
	swap(t, &kubeletStopWait, time.Second)
	swap(t, &containerGrace, time.Second)
	swap(t, &pollInterval, time.Millisecond)
	for _, f := range []string{
		filepath.Join(version.DataDir, "kubeconfig", "kubelet.kubeconfig"),
		filepath.Join(version.ConfDir, "config.yaml"),
		filepath.Join(version.RunDir, "node-routes.json"),
		filepath.Join(home, "run-upgrade.lock"),
		filepath.Join(home, "run-start.lock"),
		filepath.Join(home, "run.stratum.sock.lock"),
		filepath.Join(home, "data-etcd.lock"),
		version.StratumInstallPath,
		version.StratumInstallPath + ".bak-20260102-030405",
		version.StratumInstallPath + ".old-20260103-000000",
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func runningWinWorker(t *testing.T) (*winHost, string) {
	t.Helper()
	home := winWorkerLayout(t)
	return &winHost{
		svc:        host.ServiceStatus{Installed: true, Running: true, Exe: version.StratumInstallPath},
		supervised: true,
		kubelet:    true,
		tasks:      map[string]string{"app": "RUNNING", "pause": "RUNNING"},
		sandboxes:  []string{"pause"},
		containers: []string{"app", "pause"},
		images:     []string{"registry.example/app:1", "registry.example/pause:3"},
		fail:       map[string]error{},
	}, home
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestWindowsUninstallWithoutYesOnlySaysWhatItWouldRemove(t *testing.T) {
	winWorkerLayout(t)
	fx := &winEffects{firewallRuleNames: []string{"stratum-kubelet"}, networkName: "stratum"}
	var out bytes.Buffer
	if err := runWindowsUninstall(&out, false, fx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{version.DataDir, version.ConfDir, version.RunDir, version.StratumInstallPath + ".bak-20260102-030405",
		"stratum-kubelet", "event-log source", `pod network "stratum"`, "host routes", "--yes", version.StratumInstallPath + " itself is not removed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the preview does not name %q:\n%s", want, out.String())
		}
	}
	if !exists(version.DataDir) {
		t.Error("a preview removed the node's data")
	}
}

func TestWindowsUninstallStopsThePodsThenTheServiceThenRemovesWhatStratumAdded(t *testing.T) {
	h, home := runningWinWorker(t)
	var out bytes.Buffer
	if err := runWindowsUninstall(&out, true, h.effects()); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out.String())
	}
	want := []string{
		"stop kubelet",
		"ctr -n k8s.io tasks kill --all --signal SIGTERM app",
		"ctr -n k8s.io tasks kill --all --signal SIGTERM pause",
		"ctr -n k8s.io tasks delete --force app",
		"ctr -n k8s.io tasks delete --force pause",
		"ctr -n k8s.io sandboxes rm --force pause",
		"ctr -n k8s.io containers rm app pause",
		"ctr -n k8s.io images rm --sync registry.example/app:1 registry.example/pause:3",
		"stop the service",
		"remove the service",
		"remove the firewall rules",
		"remove the node routes",
		"remove the pod network",
		"remove " + version.DataDir,
		"remove " + version.ConfDir,
		"remove " + version.RunDir,
		"remove " + version.StratumInstallPath + ".bak-20260102-030405",
		"remove " + version.StratumInstallPath + ".old-20260103-000000",
		"release the node lock",
		"remove " + filepath.Join(home, "data-etcd.lock"),
		"remove " + filepath.Join(home, "run-start.lock"),
		"remove " + filepath.Join(home, "run-upgrade.lock"),
		"remove " + filepath.Join(home, "run.stratum.sock.lock"),
		"remove " + home,
		"mark win-1",
	}
	if !slices.Equal(h.events, want) {
		t.Errorf("events:\n  %s\nwant:\n  %s", strings.Join(h.events, "\n  "), strings.Join(want, "\n  "))
	}
	if exists(home) {
		t.Errorf("%s is still there", home)
	}
	if !exists(version.StratumInstallPath) {
		t.Error("the installed binary was removed; it is left for the administrator")
	}
	for _, want := range []string{"stratum uninstalled.", "was not removed", "kubectl delete node win-1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not say %q:\n%s", want, out.String())
		}
	}
}

func TestWindowsUninstallRunsAgainOnAHostItAlreadyCleared(t *testing.T) {
	h, home := runningWinWorker(t)
	if err := runWindowsUninstall(&bytes.Buffer{}, true, h.effects()); err != nil {
		t.Fatal(err)
	}
	h.events, h.svc = nil, host.ServiceStatus{}
	if err := runWindowsUninstall(&bytes.Buffer{}, true, h.effects()); err != nil {
		t.Fatalf("a second uninstall: %v", err)
	}
	for _, e := range h.events {
		if strings.HasPrefix(e, "stop ") || strings.HasPrefix(e, "ctr ") || e == "remove the service" {
			t.Errorf("a second run did %q on a host with no node and no service", e)
		}
	}
	for _, want := range []string{"remove the firewall rules", "remove the pod network", "remove the node routes"} {
		if !slices.Contains(h.events, want) {
			t.Errorf("a second run skipped %q, which a first run may have failed at", want)
		}
	}
	if exists(home) {
		t.Errorf("a second run left %s behind", home)
	}
}

func TestWindowsUninstallRefusesBeforeItChangesAnything(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(h *winHost)
		want    string
	}{
		"a session that is not elevated":   {func(h *winHost) { h.unelevated = true }, "elevated"},
		"another maintenance operation":    {func(h *winHost) { h.fail["node lock"] = errors.New("upgrade is already running") }, "already running"},
		"a node started by hand":           {func(h *winHost) { h.svc.Running = false }, "started by hand"},
		"a service that cannot be asked":   {func(h *winHost) { h.fail["query the service"] = errors.New("the RPC server is unavailable") }, "RPC server"},
		"a kubelet that cannot be stopped": {func(h *winHost) { h.fail["stop kubelet"] = errors.New("connection refused") }, "stop the kubelet"},
	} {
		t.Run(name, func(t *testing.T) {
			h, home := runningWinWorker(t)
			tt.prepare(h)
			err := runWindowsUninstall(&bytes.Buffer{}, true, h.effects())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("uninstall = %v, want a refusal naming %q", err, tt.want)
			}
			for _, e := range h.events {
				if strings.HasPrefix(e, "remove ") || e == "stop the service" {
					t.Errorf("the refusal came after %q", e)
				}
			}
			if !exists(version.DataDir) || !exists(filepath.Join(home, "run-upgrade.lock")) {
				t.Error("a refused uninstall removed part of the node")
			}
		})
	}
}

func TestWindowsUninstallStartsTheKubeletAgainWhenAContainerCannotBeStopped(t *testing.T) {
	h, _ := runningWinWorker(t)
	h.fail["ctr -n k8s.io sandboxes ls"] = errors.New("ctr: context deadline exceeded")
	err := runWindowsUninstall(&bytes.Buffer{}, true, h.effects())
	if err == nil || !strings.Contains(err.Error(), "kubelet was started again") {
		t.Fatalf("uninstall = %v, want the failure with the kubelet started again", err)
	}
	if h.events[len(h.events)-2] != "start kubelet" {
		t.Errorf("events = %q; want the kubelet started again last, before the locks go", h.events)
	}
	if slices.Contains(h.events, "stop the service") || !exists(version.DataDir) {
		t.Errorf("events = %q; a node whose pods could not be stopped must be left running", h.events)
	}
}

func TestWindowsUninstallKeepsGoingPastARemovalThatFailsAndReportsIt(t *testing.T) {
	h, home := runningWinWorker(t)
	h.fail["remove the pod network"] = errors.New("HNS DELETE /networks/x: the network is in use")
	h.fail["remove the node routes"] = errors.New("DeleteIpForwardEntry2: access is denied")
	var out bytes.Buffer
	err := runWindowsUninstall(&out, true, h.effects())
	if err == nil || !strings.Contains(err.Error(), "network is in use") || !strings.Contains(err.Error(), "access is denied") ||
		!strings.Contains(err.Error(), "re-run") {
		t.Fatalf("uninstall = %v, want both failures and how to finish", err)
	}
	if exists(version.DataDir) || exists(version.ConfDir) {
		t.Error("a failed removal stopped the ones after it")
	}
	if !exists(filepath.Join(version.RunDir, "node-routes.json")) {
		t.Error("the record of the routes was removed although the routes were not")
	}
	if !exists(home) {
		t.Errorf("%s was removed with the run root still in it", home)
	}
	if strings.Contains(out.String(), "stratum uninstalled.") {
		t.Errorf("a run with failures said it uninstalled:\n%s", out.String())
	}
}

func TestWindowsUninstallOfAStoppedNodeSkipsThePodsAndRemovesTheRest(t *testing.T) {
	h, home := runningWinWorker(t)
	h.svc.Running, h.supervised = false, false
	if err := runWindowsUninstall(&bytes.Buffer{}, true, h.effects()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(h.events, "stop kubelet") {
		t.Errorf("events = %q; there is no kubelet to stop on a stopped node", h.events)
	}
	if i, j := slices.Index(h.events, "stop the service"), slices.Index(h.events, "remove the service"); i < 0 || j < i {
		t.Errorf("events = %q; want the service stopped, then removed", h.events)
	}
	if exists(home) {
		t.Errorf("%s is still there", home)
	}
}

func TestWinReleaseImagesNamesThemInBatches(t *testing.T) {
	h, _ := runningWinWorker(t)
	h.images = nil
	for i := range 2*ctrBatch + 1 {
		h.images = append(h.images, "registry.example/app:"+strings.Repeat("v", i+1))
	}
	var removes []int
	fx := h.effects()
	fx.ctrRun = func(args ...string) (string, error) {
		if len(args) > 4 && args[2] == "images" && args[3] == "rm" {
			if args[4] != "--sync" {
				t.Errorf("images are removed without --sync: %q", args)
			}
			removes = append(removes, len(args)-5)
			return "", nil
		}
		return h.ctr(args...)
	}
	if err := winReleaseImages(fx, []string{"k8s.io"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removes, []int{ctrBatch, ctrBatch, 1}) {
		t.Errorf("images were removed in batches of %v, want %d, %d and 1", removes, ctrBatch, ctrBatch)
	}
}
