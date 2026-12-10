package upgrade

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/nodejob"
	"github.com/ctrliq/stratum/internal/version"
)

const (
	testWindowsSHA  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testWindowsFrom = `C:\ProgramData\stratum\data\upgrade\stratum.exe`
)

// windowsNodeFixture is a Ready Windows worker behind the target.
func windowsNodeFixture(name, ip string) *corev1.Node {
	n := upgradeNodeFixture(name, false, ip)
	n.Status.NodeInfo.OperatingSystem = "windows"
	return n
}

// mixedNodesFixture is one control plane, one Linux worker and one Windows
// worker, all Ready and behind the target.
func mixedNodesFixture() []runtime.Object {
	return []runtime.Object{
		upgradeNodeFixture("cp1", true, "10.0.0.9"),
		upgradeNodeFixture("w1", false, "10.0.0.8"),
		windowsNodeFixture("win1", "10.0.0.7"),
	}
}

// ranJobs records every node Job a run dispatches, by kind.
type ranJobs struct {
	mu    sync.Mutex
	specs []nodejob.Spec
}

func (r *ranJobs) add(s nodejob.Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.specs = append(r.specs, s)
}

// on is the kinds of Job that ran on node, in order.
func (r *ranJobs) on(node string) (kinds []string, specs []nodejob.Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.specs {
		if s.Node == node {
			kinds = append(kinds, s.Kind)
			specs = append(specs, s)
		}
	}
	return kinds, specs
}

// recordEveryJob answers every node Job as fastOrchestrator does and records
// it. A Windows node's upgrade Job leaves the node as its restarted service
// would: its kubelet reporting restartsAt, which is the target unless a test
// says otherwise.
func recordEveryJob(t *testing.T, cs *fake.Clientset, restartsAt string) *ranJobs {
	t.Helper()
	fastOrchestrator(t, nil)
	swap(t, &windowsConfirmInterval, time.Millisecond)
	swap(t, &windowsConfirmAttempts, 3)
	swap(t, &holdSoak, func(context.Context, time.Duration) error { return nil })
	ran := &ranJobs{}
	swap(t, &runExitCodeLogs, func(_ context.Context, _ kubernetes.Interface, s nodejob.Spec) (int, string, error) {
		ran.add(s)
		return ExitUpgradeNeeded, "", nil
	})
	swap(t, &runExitCode, func(_ context.Context, _ kubernetes.Interface, s nodejob.Spec) (int, error) {
		ran.add(s)
		return ExitUpgradeNeeded, nil
	})
	swap(t, &runImageImport, func(_ context.Context, _ kubernetes.Interface, s nodejob.Spec) error {
		ran.add(s)
		return nil
	})
	swap(t, &runNodeJob, func(ctx context.Context, _ kubernetes.Interface, s nodejob.Spec) error {
		ran.add(s)
		if s.OS != nodejob.Windows {
			return nil
		}
		n, err := cs.CoreV1().Nodes().Get(ctx, s.Node, metav1.GetOptions{})
		if err != nil {
			return err
		}
		n.Status.NodeInfo.KubeletVersion = restartsAt
		_, err = cs.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{})
		return err
	})
	return ran
}

// TestStagedSHA256IsPinnedPerOSAndArchitecture: a Linux node of the
// orchestrator's architecture is held to the local --from's bytes, a Windows
// node to --windows-sha256, and a node of any other operating system and
// architecture to neither, as a foreign architecture always was.
func TestStagedSHA256IsPinnedPerOSAndArchitecture(t *testing.T) {
	o := ClusterOptions{expectSHA256: "linux-sum", arch: "arm64", WindowsSHA256: testWindowsSHA}
	for _, tc := range []struct {
		name string
		n    Node
		want string
	}{
		{"a Linux node of this architecture", Node{OS: "linux", Arch: "arm64"}, "linux-sum"},
		{"a node reporting no operating system", Node{Arch: "arm64"}, "linux-sum"},
		{"a Linux node of another architecture", Node{OS: "linux", Arch: "amd64"}, ""},
		{"a Windows node", Node{OS: "windows", Arch: "amd64"}, testWindowsSHA},
		{"a Windows node of an architecture the flag's binary is not built for", Node{OS: "windows", Arch: "arm64"}, ""},
	} {
		if got := o.stagedSHA256(tc.n); got != tc.want {
			t.Errorf("%s: pinned to %q, want %q", tc.name, got, tc.want)
		}
	}
	o.WindowsSHA256 = ""
	if got := o.stagedSHA256(Node{OS: "windows", Arch: "amd64"}); got != "" {
		t.Errorf("a Windows node is pinned to %q with no --windows-sha256; the Linux binary's hash must never reach it", got)
	}
}

// TestWindowsNodeArgv: a Windows node's Jobs exec the Windows staged binary
// directly, with the build pin every node gets and its own sha256, and with
// none of what a Linux node or a control plane takes: no nsenter, no shell,
// no verify script, no soak, snapshot or cordon flag.
func TestWindowsNodeArgv(t *testing.T) {
	o := ClusterOptions{
		From: "/var/lib/stratum/upgrade/stratum", Target: "v1.37.2",
		WindowsFrom: testWindowsFrom, WindowsSHA256: testWindowsSHA,
		expectBuild: "build-1", expectSHA256: "linux-sum", arch: "amd64",
		SoakSec: 30, SkipSnapshot: true, keepCPCordon: true, VerifyStagedOnNode: true,
	}
	win := Node{Name: "win1", OS: "windows", Arch: "amd64"}
	base := []string{
		testWindowsFrom, "upgrade", "--from", testWindowsFrom, "--target", "v1.37.2",
		"--expect-build", "build-1", "--expect-sha256", testWindowsSHA,
	}
	if got := nodeUpgradeArgv(o, win); !slices.Equal(got, base) {
		t.Errorf("upgrade argv = %q\n              want %q", got, base)
	}
	if got, want := nodeCheckArgv(o, win), append(slices.Clone(base), "--check"); !slices.Equal(got, want) {
		t.Errorf("check argv = %q\n            want %q", got, want)
	}

	linux := nodeUpgradeArgv(o, Node{Name: "w1", OS: "linux", Arch: "amd64"})
	if linux[0] != "nsenter" || !slices.Contains(linux, "/bin/sh") || !slices.Contains(linux, "--soak") || !slices.Contains(linux, "--skip-snapshot") {
		t.Errorf("a Linux node's argv lost its nsenter prefix, verify script or flags: %q", linux)
	}
	if slices.Contains(linux, testWindowsFrom) || slices.Contains(linux, testWindowsSHA) {
		t.Errorf("a Linux node's argv carries a Windows value: %q", linux)
	}
	if i := slices.Index(linux, "--expect-sha256"); i < 0 || linux[i+1] != "linux-sum" {
		t.Errorf("a Linux node of this architecture is not pinned to the local binary: %q", linux)
	}
}

// TestCheckWindowsOptions: a cluster with no Windows node needs no Windows
// option; one with any refuses a missing or malformed pin, a path that is not
// a Windows one, and a Windows node labeled a control plane, naming the flags.
func TestCheckWindowsOptions(t *testing.T) {
	linux := []Node{{Name: "cp1", IsCP: true}, {Name: "w1", OS: "linux"}}
	mixed := append(slices.Clone(linux), Node{Name: "win2", OS: "windows"}, Node{Name: "win1", OS: "windows"})

	o := ClusterOptions{}
	if err := checkWindowsOptions(&o, linux); err != nil {
		t.Errorf("a Linux cluster was refused: %v", err)
	}
	if o.WindowsFrom != testWindowsFrom || version.WindowsUpgradeStagePath != testWindowsFrom {
		t.Errorf("WindowsFrom defaults to %q, the staged path is %q, want both %q", o.WindowsFrom, version.WindowsUpgradeStagePath, testWindowsFrom)
	}

	for _, tc := range []struct {
		name string
		o    ClusterOptions
		want []string
	}{
		{"no pin", ClusterOptions{}, []string{"win1, win2", "--windows-sha256", "--windows-from", testWindowsFrom}},
		{"a pin that is not a sha256", ClusterOptions{WindowsSHA256: "abc"}, []string{"--windows-sha256", "64 hexadecimal digits"}},
		{"a Linux path", ClusterOptions{WindowsSHA256: testWindowsSHA, WindowsFrom: "/var/lib/stratum/upgrade/stratum.exe"}, []string{"--windows-from", "absolute Windows path"}},
	} {
		err := checkWindowsOptions(&tc.o, mixed)
		if !errors.Is(err, ErrWindowsOptions) {
			t.Errorf("%s: %v, want ErrWindowsOptions", tc.name, err)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal is missing %q: %v", tc.name, want, err)
			}
		}
	}

	ok := ClusterOptions{WindowsSHA256: "  " + strings.ToUpper(testWindowsSHA) + "\n"}
	if err := checkWindowsOptions(&ok, mixed); err != nil {
		t.Errorf("a valid pin was refused: %v", err)
	}
	if ok.WindowsSHA256 != testWindowsSHA {
		t.Errorf("the pin is %q, want it lowercased and trimmed to what a node's own hash prints", ok.WindowsSHA256)
	}

	cp := ClusterOptions{WindowsSHA256: testWindowsSHA}
	err := checkWindowsOptions(&cp, []Node{{Name: "win1", OS: "windows", IsCP: true}})
	if !errors.Is(err, ErrWindowsOptions) || !strings.Contains(err.Error(), k8sutil.ControlPlaneLabel) {
		t.Errorf("a Windows node labeled a control plane: %v, want a refusal naming the label", err)
	}
}

// TestUpgradeClusterRefusesWindowsNodesWithoutTheirPin: with a Windows node
// and no --windows-sha256 the run stops before its leases, with no Job and no
// cordon, and the dry run says it would.
func TestUpgradeClusterRefusesWindowsNodesWithoutTheirPin(t *testing.T) {
	cs := fake.NewSimpleClientset(mixedNodesFixture()...)
	ran := recordEveryJob(t, cs, "v1.37.1")

	var plan bytes.Buffer
	if err := UpgradeCluster(&plan, ClusterOptions{Target: "v1.37.1", From: stagedBinary(t), Client: cs, DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	for _, want := range []string{"this run would refuse", "--windows-sha256", "win1"} {
		if !strings.Contains(plan.String(), want) {
			t.Errorf("the dry run does not say %q:\n%s", want, plan.String())
		}
	}

	err := UpgradeCluster(io.Discard, ClusterOptions{Target: "v1.37.1", From: stagedBinary(t), Client: cs})
	if !errors.Is(err, ErrWindowsOptions) {
		t.Fatalf("UpgradeCluster = %v, want ErrWindowsOptions", err)
	}
	for _, want := range []string{"win1", "--windows-sha256", "--windows-from", "no node was cordoned or upgraded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is missing %q: %v", want, err)
		}
	}
	if len(ran.specs) != 0 {
		t.Errorf("the refused run started %d node Job(s)", len(ran.specs))
	}
	for _, a := range cs.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			t.Errorf("the refused run wrote to the cluster: %s %s", v, a.GetResource().Resource)
		}
	}
}

// TestUpgradeClusterRollsAWindowsWorker: on a mixed cluster the Linux nodes
// get every step they always did, and the Windows worker gets the build
// check and the upgrade through the Windows Job, with the steps that cannot
// apply to it skipped in one line each and the node finished only once its
// own Node reports the target.
func TestUpgradeClusterRollsAWindowsWorker(t *testing.T) {
	cs := fake.NewSimpleClientset(mixedNodesFixture()...)
	ran := recordEveryJob(t, cs, "v1.37.1")
	var soaked []time.Duration
	swap(t, &holdSoak, func(_ context.Context, d time.Duration) error { soaked = append(soaked, d); return nil })

	var out bytes.Buffer
	err := UpgradeCluster(&out, ClusterOptions{Target: "v1.37.1", From: stagedBinary(t), Client: cs,
		WindowsSHA256: testWindowsSHA, SoakSec: 7, VerifyStagedOnNode: true})
	if err != nil {
		t.Fatalf("UpgradeCluster: %v\n%s", err, out.String())
	}

	linuxKinds := []string{"prerequisite check", "image import", "build check", "per-node upgrade"}
	for _, node := range []string{"cp1", "w1"} {
		kinds, specs := ran.on(node)
		if !slices.Equal(kinds, linuxKinds) {
			t.Errorf("%s ran %q, want %q", node, kinds, linuxKinds)
		}
		for _, s := range specs {
			if s.OS == nodejob.Windows || s.Argv[0] != "nsenter" {
				t.Errorf("%s's %s Job is not a Linux Job: OS %q, argv %q", node, s.Kind, s.OS, s.Argv[:1])
			}
		}
	}

	kinds, specs := ran.on("win1")
	if want := []string{"build check", "per-node upgrade"}; !slices.Equal(kinds, want) {
		t.Fatalf("win1 ran %q, want only %q", kinds, want)
	}
	for _, s := range specs {
		if s.OS != nodejob.Windows {
			t.Errorf("win1's %s Job has OS %q, want windows", s.Kind, s.OS)
		}
		if s.Argv[0] != testWindowsFrom || !slices.Contains(s.Argv, testWindowsSHA) {
			t.Errorf("win1's %s Job does not run the pinned Windows binary: %q", s.Kind, s.Argv)
		}
		for _, linuxOnly := range []string{"nsenter", "/bin/sh", "--soak", "--skip-snapshot", "--keep-cordon", "--import-images"} {
			if slices.Contains(s.Argv, linuxOnly) {
				t.Errorf("win1's %s Job carries %s: %q", s.Kind, linuxOnly, s.Argv)
			}
		}
	}
	if !slices.Contains(specs[0].Argv, "--check") || slices.Contains(specs[1].Argv, "--check") {
		t.Errorf("win1's build check and upgrade are not --check then the upgrade: %q, %q", specs[0].Argv, specs[1].Argv)
	}

	for _, want := range []string{
		"win1 is a Windows node: the SELinux and AppArmor prerequisite checks do not apply and are not run",
		"win1 is a Windows node: no images are imported",
		"win1 upgraded to v1.37.1",
	} {
		if n := strings.Count(out.String(), want); n != 1 {
			t.Errorf("the output says %q %d time(s), want once:\n%s", want, n, out.String())
		}
	}
	if !slices.Equal(soaked, []time.Duration{7 * time.Second}) {
		t.Errorf("the run held %v for win1, want its --soak once", soaked)
	}
	if !strings.Contains(out.String(), "On SELinux nodes") {
		t.Errorf("the confinement steps were not printed although Linux nodes were upgraded")
	}

	n, err := cs.CoreV1().Nodes().Get(context.Background(), "win1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n.Spec.Unschedulable || n.Annotations[k8sutil.UpgradeInProgressAnnotation] != "" || n.Annotations[k8sutil.VersionAnnotation] == "" {
		t.Errorf("win1 was not finished: unschedulable=%v annotations=%v", n.Spec.Unschedulable, n.Annotations)
	}
}

// TestUpgradeClusterHoldsAWindowsNodeThatDoesNotComeBackAtTarget: the Job's
// success is not the node's. A Windows node whose kubelet never reports the
// target after its Job is a failed node, left cordoned and unstamped, and the
// re-run the error names carries the Windows pin.
func TestUpgradeClusterHoldsAWindowsNodeThatDoesNotComeBackAtTarget(t *testing.T) {
	cs := fake.NewSimpleClientset(mixedNodesFixture()...)
	recordEveryJob(t, cs, "v1.36.5")

	err := UpgradeCluster(io.Discard, ClusterOptions{Target: "v1.37.1", From: stagedBinary(t), Client: cs, WindowsSHA256: testWindowsSHA})
	if err == nil {
		t.Fatal("the run finished a Windows node that still reports the old version")
	}
	for _, want := range []string{"worker win1", "did not come back Ready at v1.37.1", "its kubelet reports v1.36.5", "--windows-sha256 " + testWindowsSHA} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error is missing %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "--windows-from") {
		t.Errorf("the re-run names --windows-from although it is the default: %v", err)
	}
	n, gerr := cs.CoreV1().Nodes().Get(context.Background(), "win1", metav1.GetOptions{})
	if gerr != nil {
		t.Fatal(gerr)
	}
	if !n.Spec.Unschedulable || n.Annotations[k8sutil.VersionAnnotation] != "" {
		t.Errorf("win1 was uncordoned or stamped: unschedulable=%v annotations=%v", n.Spec.Unschedulable, n.Annotations)
	}
}

// TestUpgradeClusterFailsAWindowsNodeWhoseJobFails: a failed Job is a failed
// node on Windows as on Linux, and the run does not wait on the Node for it.
func TestUpgradeClusterFailsAWindowsNodeWhoseJobFails(t *testing.T) {
	cs := fake.NewSimpleClientset(mixedNodesFixture()...)
	recordEveryJob(t, cs, "v1.37.1")
	boom := errors.New("per-node upgrade Job stratum-upgrade-win1 failed")
	prev := runNodeJob
	swap(t, &runNodeJob, func(ctx context.Context, c kubernetes.Interface, s nodejob.Spec) error {
		if s.Node == "win1" {
			return boom
		}
		return prev(ctx, c, s)
	})
	swap(t, &holdSoak, func(context.Context, time.Duration) error {
		t.Error("the run soaked a Windows node whose Job failed")
		return nil
	})
	err := UpgradeCluster(io.Discard, ClusterOptions{Target: "v1.37.1", From: stagedBinary(t), Client: cs, WindowsSHA256: testWindowsSHA})
	if !errors.Is(err, boom) {
		t.Fatalf("UpgradeCluster = %v, want the Job's failure", err)
	}
}

// TestPostChecksAreNotRunOnAWindowsNode: a declared check that selects a
// Windows node is named and skipped, not run and not a failure.
func TestPostChecksAreNotRunOnAWindowsNode(t *testing.T) {
	win := windowsNodeFixture("win1", "10.0.0.7")
	win.Labels["example.com/accel"] = "true"
	cs := fake.NewSimpleClientset(win)
	stubPostCheck(t, func(_ context.Context, _ kubernetes.Interface, s nodejob.Spec) error {
		t.Errorf("check %q ran on the Windows node %s", s.Kind, s.Node)
		return nil
	})
	var out bytes.Buffer
	o := ClusterOptions{Target: "v1.37.1", postChecks: []postCheck{gpuCheck(t)}}
	if err := runPostChecks(context.Background(), &out, cs, NodeFromAPI(win), "stratum-upgrade-win1", o); err != nil {
		t.Fatalf("runPostChecks: %v", err)
	}
	if want := "win1 is a Windows node: post-upgrade check accel-diag selects it and is not run"; strings.Count(out.String(), want) != 1 {
		t.Errorf("the output does not say %q once:\n%s", want, out.String())
	}
}

// TestNodeFromAPICarriesTheOperatingSystem: the plan's Node takes its
// operating system from status.nodeInfo, beside its architecture.
func TestNodeFromAPICarriesTheOperatingSystem(t *testing.T) {
	if n := NodeFromAPI(windowsNodeFixture("win1", "10.0.0.7")); n.OS != "windows" || !n.Windows() || n.Arch != "amd64" {
		t.Errorf("a Windows Node plans as %+v", n)
	}
	linux := upgradeNodeFixture("w1", false, "10.0.0.8")
	linux.Status.NodeInfo.OperatingSystem = "linux"
	if n := NodeFromAPI(linux); n.OS != "linux" || n.Windows() {
		t.Errorf("a Linux Node plans as %+v", n)
	}
	if (Node{}).Windows() {
		t.Error("a node reporting no operating system plans as Windows")
	}
}
