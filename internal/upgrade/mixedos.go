package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/nodejob"
	"github.com/ctrliq/stratum/internal/version"
)

// windowsArch is the one architecture the Windows worker binary is built
// for, so the one whose Windows nodes --windows-sha256 can pin.
const windowsArch = "amd64"

// ErrWindowsOptions marks a cluster upgrade refused, before any node is
// touched, because the cluster has Windows nodes and the run's Windows options
// cannot upgrade them.
var ErrWindowsOptions = errors.New("the cluster has Windows nodes this run cannot upgrade")

// Windows reports whether n is a Windows node. Any other operating system,
// and none reported, is taken for Linux, as every node was before a Node
// carried one.
func (n Node) Windows() bool { return n.OS == version.WindowsOS }

// stagedPath is where the upgrade binary n runs is staged on it: o.From on a
// Linux node, o.WindowsFrom on a Windows one.
func (o ClusterOptions) stagedPath(n Node) string {
	if n.Windows() {
		return o.WindowsFrom
	}
	return o.From
}

// stagedSHA256 is the sha256 n's staged upgrade binary must have, or "" when
// the run has no pin for n's operating system and architecture. A Linux node
// of this orchestrator's architecture runs the bytes of the local --from; a
// Windows node runs the bytes --windows-sha256 names, its only pin; any
// other node runs another binary of the same build, which only the build ID
// can pin.
func (o ClusterOptions) stagedSHA256(n Node) string {
	switch {
	case n.Windows() && n.Arch == windowsArch:
		return o.WindowsSHA256
	case !n.Windows() && n.Arch == o.arch:
		return o.expectSHA256
	}
	return ""
}

var (
	sha256Hex       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	windowsAbsolute = regexp.MustCompile(`^[A-Za-z]:\\[^\\]`)
)

// checkWindowsOptions defaults and validates o's Windows options against the
// cluster's nodes. A cluster with no Windows node needs none. One with any
// needs the sha256 of the Windows upgrade binary: the orchestrator is a Linux
// binary and cannot hash or run the Windows one, so nothing else says what a
// Windows node must find staged. That sha256 names one binary, built for
// windowsArch, so a Windows node of another architecture is refused: nothing
// would pin what it ran. The error wraps ErrWindowsOptions.
func checkWindowsOptions(o *ClusterOptions, nodes []Node) error {
	if o.WindowsFrom == "" {
		o.WindowsFrom = version.WindowsUpgradeStagePath
	}
	o.WindowsSHA256 = strings.ToLower(strings.TrimSpace(o.WindowsSHA256))
	var windows, cps, foreign []string
	for _, n := range nodes {
		if !n.Windows() {
			continue
		}
		windows = append(windows, n.Name)
		if n.IsCP {
			cps = append(cps, n.Name)
		}
		if n.Arch != windowsArch {
			foreign = append(foreign, fmt.Sprintf("%s (%s)", n.Name, n.Arch))
		}
	}
	if len(windows) == 0 {
		return nil
	}
	sort.Strings(windows)
	names := strings.Join(windows, ", ")
	switch {
	case len(cps) > 0:
		sort.Strings(cps)
		return fmt.Errorf("%w: Windows node(s) %s carry the control-plane label %s=true, and a Windows node is always a worker; remove the label and retry",
			ErrWindowsOptions, strings.Join(cps, ", "), k8sutil.ControlPlaneLabel)
	case len(foreign) > 0:
		sort.Strings(foreign)
		return fmt.Errorf("%w: Windows node(s) %s are not %s, the one architecture the Windows upgrade binary is built for and --windows-sha256 pins; "+
			"drain and delete them from the cluster and retry",
			ErrWindowsOptions, strings.Join(foreign, ", "), windowsArch)
	case o.WindowsSHA256 == "":
		return fmt.Errorf("%w: Windows node(s) %s upgrade from the Windows upgrade binary, staged on each of them at --windows-from (%s), "+
			"and --windows-sha256 is not set. This node cannot read that binary, so the sha256 is what holds every Windows node to the same one: "+
			"stage it on every Windows node and pass --windows-sha256 <its sha256> (and --windows-from <path> if it is staged elsewhere)",
			ErrWindowsOptions, names, o.WindowsFrom)
	case !sha256Hex.MatchString(o.WindowsSHA256):
		return fmt.Errorf("%w: --windows-sha256 %q is not a sha256 (64 hexadecimal digits), which Windows node(s) %s need to check their staged upgrade binary",
			ErrWindowsOptions, o.WindowsSHA256, names)
	case !windowsAbsolute.MatchString(o.WindowsFrom):
		return fmt.Errorf("%w: --windows-from %q is not an absolute Windows path (such as %s), which Windows node(s) %s run their upgrade from",
			ErrWindowsOptions, o.WindowsFrom, version.WindowsUpgradeStagePath, names)
	}
	return nil
}

// windowsFlags is the Windows half of a re-run's command line: empty for a
// run that was given no Windows pin, and without --windows-from when it is
// the default.
func windowsFlags(o ClusterOptions) string {
	if o.WindowsSHA256 == "" {
		return ""
	}
	flags := " --windows-sha256 " + shellQuote(o.WindowsSHA256)
	if o.WindowsFrom != "" && o.WindowsFrom != version.WindowsUpgradeStagePath {
		flags = " --windows-from " + shellQuote(o.WindowsFrom) + flags
	}
	return flags
}

// windowsCheckRefused is the exit code of a Windows node's --check that
// refuses the staged binary.
const windowsCheckRefused = 1

// The window a Windows node has after its upgrade Job to come back and to
// run the new build: as long as the Ready wait a Linux node gets, polled at
// the same interval. Vars so tests can shorten them.
var (
	windowsConfirmAttempts = 60
	windowsConfirmInterval = 5 * time.Second
)

// confirmWindowsNode waits for a Windows node to come back from its upgrade:
// Ready with its kubelet reporting target, its running stratum service the
// staged build, and Ready at target again after soak. A Windows node's upgrade
// Job cannot wait for that itself. The stratum service must restart to run the
// new binary, and the restart ends the Job's own container, so the Job swaps
// the binary, leaves the restart to follow, and exits; its success says only
// that the swap was made.
//
// The Node cannot say the service restarted when the new binary's kubelet
// reports the version the old one did, so running asks the node: it runs the
// staged binary's --check and returns its exit code, which is 0 only once the
// running service is that build. The old service runs on for a while after
// the Job exits, the check's pod cannot start while the kubelet is down, and
// a check that is running when the service restarts is killed with whatever
// exit code that leaves it. So every answer but 0 is asked again until the
// window that began with the Ready wait ends, with one exception: exit 1 is
// the node's refusal, which waiting cannot change, and two in a row end the
// wait. One alone may be a casualty of the restart too.
func confirmWindowsNode(ctx context.Context, cs kubernetes.Interface, name, target string, soak time.Duration, running func(context.Context) (int, error)) error {
	at := func(ctx context.Context) (bool, string) {
		gctx, cancel := context.WithTimeout(ctx, apiCallTimeout)
		defer cancel()
		n, err := cs.CoreV1().Nodes().Get(gctx, name, metav1.GetOptions{})
		if err != nil {
			return false, "its Node could not be read: " + err.Error()
		}
		got := NodeKubeletVersion(n.Status.NodeInfo.KubeletVersion)
		switch {
		case !nodejob.Ready(n):
			return false, "it is not Ready"
		case got != target:
			return false, "its kubelet reports " + got
		}
		return true, ""
	}
	wait := func(ctx context.Context) error {
		why := ""
		for i := 0; i < windowsConfirmAttempts; i++ {
			var ok bool
			if ok, why = at(ctx); ok {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(windowsConfirmInterval):
			}
		}
		return fmt.Errorf("Windows node %s did not come back Ready at %s in time after its upgrade Job (%s); "+
			"its stratum service restarts to run the new binary once the Job exits, so check the service and its log on the node", name, target, why)
	}
	deadline := time.Now().Add(time.Duration(windowsConfirmAttempts) * windowsConfirmInterval)
	if err := wait(ctx); err != nil {
		return err
	}
	refusals := 0
	for {
		code, err := running(ctx)
		if err == nil && code == 0 {
			break
		}
		if err == nil && code == windowsCheckRefused {
			refusals++
		} else {
			refusals = 0
		}
		if refusals == 2 {
			return fmt.Errorf("Windows node %s refused the check of its running build twice after its upgrade Job (exit %d; logs: kubectl -n %s logs job/%s)",
				name, code, cuNamespace, jobName(name))
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if !time.Now().Before(deadline) {
			last := fmt.Sprintf("the last check of it exited %d", code)
			switch {
			case err != nil:
				last = "the last check of it failed: " + err.Error()
			case code == ExitUpgradeNeeded:
				last = "the node's last answer was that it still needs the upgrade"
			}
			return fmt.Errorf("Windows node %s did not restart its service onto the new build in time after its upgrade Job, although the node is Ready at %s (%s). "+
				"Check the service and its log on the node; `stratum.exe rollback` on the node puts back the binary the upgrade replaced", name, target, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(windowsConfirmInterval):
		}
	}
	if err := holdSoak(ctx, soak); err != nil {
		return err
	}
	return wait(ctx)
}

// holdSoak waits out a Windows node's soak; a var so a test need not.
var holdSoak = func(ctx context.Context, soak time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(soak):
		return nil
	}
}

// windowsSoak is the run's --soak as confirmWindowsNode holds it: the node
// upgrade's own default when unset.
func windowsSoak(o ClusterOptions) time.Duration {
	if o.SoakSec == 0 {
		return 15 * time.Second
	}
	return time.Duration(o.SoakSec) * time.Second
}

// skipOnWindows prints the one line that says a step of the rollout is not
// run on a Windows node, and why.
func skipOnWindows(w io.Writer, n Node, why string) {
	fmt.Fprintf(w, "  %s is a Windows node: %s\n", n.Name, why)
}

// printWindowsPlan is the plan's line for the cluster's Windows nodes: what
// they upgrade from, and the steps of the rollout that are not run on them.
func printWindowsPlan(w io.Writer, o ClusterOptions, nodes []Node) {
	var names []string
	for _, n := range nodes {
		if n.Windows() {
			names = append(names, n.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	fmt.Fprintf(w, "  Windows node(s) %s: each upgrades from %s on the node, held to --windows-sha256; no images are imported on them, "+
		"the SELinux and AppArmor prerequisite checks and the post-upgrade checks are not run on them, and each is confirmed by its Node "+
		"reporting Ready at %s and its restarted stratum service reporting the new build\n", strings.Join(names, ", "), o.WindowsFrom, o.Target)
}
