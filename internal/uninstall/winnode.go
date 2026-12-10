package uninstall

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/supervisor"
	"github.com/ctrliq/stratum/internal/version"
)

// A Windows worker's footprint is not a Linux node's: a service in the
// Service Control Manager with its event-log source, rules in Windows
// Firewall, a network and an endpoint in the Host Networking Service, host
// routes with a record of the ones stratum added, and the three roots. There
// are no mounts, no Cilium datapath and no systemd unit to undo, so a Windows
// worker has its own teardown, which shares the Linux one's shape: a preview
// without --yes, refusals that change nothing, the containers stopped through
// the node's own containerd while it is still up, and then every removal
// attempted and its failure kept, so a second run finishes what the first
// could not.

// winEffects is one Windows teardown's host effects and probes. The runner
// reaches the host through nothing else.
type winEffects struct {
	elevated            func() bool
	acquireNodeLock     func() (func(), error)
	acquireEtcdDataLock func() (func(), error)
	// service is the node's service as the Service Control Manager has it,
	// and supervisorRunning whether a supervisor answers on the control
	// socket.
	service           func() (host.ServiceStatus, error)
	supervisorRunning func() bool
	supervisorStatus  func() (map[string]supervisor.ProcStatus, error)
	stopSupervised    func(name string) error
	startSupervised   func(name string) error
	ctrRun            func(args ...string) (string, error)
	// stopService stops the service and waits until it has: containerd, the
	// kubelet and kube-proxy end with it.
	stopService func() error
	// removeService deletes the service and its event-log source.
	removeService func() error
	// removeFirewallRules, removeNetwork and removeNodeRoutes each remove
	// only what stratum added, and the first two return what they removed.
	removeFirewallRules func() ([]string, error)
	removeNetwork       func() ([]string, error)
	removeNodeRoutes    func() error
	nodeMarker          func() (func(host string, at time.Time) error, error)
	loadNodeState       func() (*nodestate.NodeState, error)
	removeAll           func(path string) error

	// What the preview names: the firewall rules and the pod network.
	firewallRuleNames []string
	networkName       string
}

// The names of the files an upgrade or a rollback can leave beside the
// installed binary, after the backups stratumBinaryBackups lists.
var winBinaryLeftovers = []string{".new-", ".old-"}

// winTargets are the paths a Windows teardown deletes while it holds the
// node's locks: the three roots, and what upgrades left beside the installed
// binary. The installed binary itself is not one of them.
func winTargets() []string {
	targets := append([]string{version.DataDir, version.ConfDir, version.RunDir}, stratumBinaryBackups()...)
	if !filepath.IsAbs(version.StratumInstallPath) {
		return targets
	}
	dir, base := filepath.Dir(version.StratumInstallPath), filepath.Base(version.StratumInstallPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return targets
	}
	for _, e := range entries {
		for _, infix := range winBinaryLeftovers {
			if strings.HasPrefix(e.Name(), base+infix) && e.Type().IsRegular() {
				targets = append(targets, filepath.Join(dir, e.Name()))
			}
		}
	}
	return targets
}

// winLockFiles are the lock files stratum keeps beside its data and run
// roots, outside them so that removing a root does not remove a lock that is
// held. They go last, once this run has let go of the ones it holds.
func winLockFiles() []string {
	var locks []string
	for _, root := range []string{version.DataDir, version.RunDir} {
		dir, base := filepath.Dir(root), filepath.Base(root)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if e.Type().IsRegular() && strings.HasSuffix(name, ".lock") &&
				(strings.HasPrefix(name, base+"-") || strings.HasPrefix(name, base+".")) {
				locks = append(locks, filepath.Join(dir, name))
			}
		}
	}
	return locks
}

func winPreview(w io.Writer, fx *winEffects) {
	fmt.Fprintf(w, "stratum uninstall will STOP the %s service and irreversibly DELETE:\n", host.ServiceName)
	for _, t := range winTargets() {
		fmt.Fprintln(w, "  - "+t)
	}
	fmt.Fprintf(w, "  - the %s service and its event-log source\n", host.ServiceName)
	fmt.Fprintf(w, "  - the Windows Firewall rules %s\n", strings.Join(fx.firewallRuleNames, ", "))
	fmt.Fprintf(w, "  - the pod network %q in the Host Networking Service, with the host's endpoint on it\n", fx.networkName)
	fmt.Fprintln(w, "  - the host routes to other nodes' pods that Stratum added")
	fmt.Fprintln(w, "\nIt also stops every container on this node, and has Stratum's containerd delete them and their")
	fmt.Fprintln(w, "images. Removing the pod network puts the node's address back on the adapter the network was")
	fmt.Fprintln(w, "built on, so a remote session to this host can drop for a moment.")
	fmt.Fprintln(w, "Drain the node from a control plane first so its pods move gracefully:")
	fmt.Fprintln(w, "  kubectl drain <node> --ignore-daemonsets --delete-emptydir-data")
	fmt.Fprintln(w, "The Node object is then removed by the operator on the control plane about 2 minutes after the")
	fmt.Fprintln(w, "worker is gone; without an operator, remove it from a control plane.")
	fmt.Fprintf(w, "\n%s itself is not removed.\n", version.StratumInstallPath)
	fmt.Fprintln(w, "Re-run with --yes to proceed.")
}

// runWindowsUninstall is the Windows teardown. Without force it prints what
// would be removed.
func runWindowsUninstall(w io.Writer, force bool, fx *winEffects) error {
	if !force {
		winPreview(w, fx)
		return nil
	}
	if !fx.elevated() {
		return errors.New("stratum uninstall changes this host and must run elevated: start it from an Administrator PowerShell or command prompt")
	}
	releaseNode, err := fx.acquireNodeLock()
	if err != nil {
		return err
	}
	releaseData, err := fx.acquireEtcdDataLock()
	if err != nil {
		releaseNode()
		return fmt.Errorf("uninstall: %w", err)
	}
	held := true
	release := func() {
		if held {
			held = false
			releaseData()
			releaseNode()
		}
	}
	defer release()

	svc, err := fx.service()
	if err != nil {
		return fmt.Errorf("uninstall: %w; nothing was changed", err)
	}
	supervised := fx.supervisorRunning()
	if supervised && !svc.Running {
		return fmt.Errorf("uninstall: this node was started by hand, not by the %s service, and is still running. "+
			"Stop it (Ctrl-C in its console) and run `stratum uninstall --yes` again. Nothing was changed", host.ServiceName)
	}

	// Read before the state they come from is removed.
	var mark func() error
	node := ""
	if st, err := fx.loadNodeState(); err == nil && st.Hostname != "" {
		node = st.NodeName()
		if m, err := fx.nodeMarker(); err != nil {
			fmt.Fprintf(w, "  WARN: could not read kubelet's credential to mark Node %s for removal: %v\n", node, err)
		} else {
			mark = func() error { return m(node, time.Now()) }
		}
	}
	notices := &hostEffects{loadNodeState: fx.loadNodeState}
	markedNotice, unmarkedNotice := nodeNotice(notices, true), nodeNotice(notices, false)

	if supervised {
		if err := winStopPods(w, fx); err != nil {
			return err
		}
	}
	if svc.Installed {
		fmt.Fprintf(w, "  stopping the %s service\n", host.ServiceName)
		if err := fx.stopService(); err != nil {
			return fmt.Errorf("uninstall: %w. Nothing was removed; run `stratum uninstall --yes` again", err)
		}
	}

	// Past here every removal is attempted and its failure kept.
	var failed error
	keep := func(err error) {
		if err != nil {
			fmt.Fprintf(w, "  %v\n", err)
			failed = errors.Join(failed, err)
		}
	}
	if svc.Installed {
		if err := fx.removeService(); err != nil {
			keep(err)
		} else {
			fmt.Fprintf(w, "  removed the %s service and its event-log source\n", host.ServiceName)
		}
	}
	rules, err := fx.removeFirewallRules()
	if len(rules) > 0 {
		fmt.Fprintf(w, "  removed the Windows Firewall rules %s\n", strings.Join(rules, ", "))
	}
	keep(err)
	// Before the pod network goes: Windows drops the routes on its adapter
	// with it, and a route is removed while it is there to be reported. And
	// before the delete loop: the record is under the run root.
	routesErr := fx.removeNodeRoutes()
	if routesErr != nil {
		keep(fmt.Errorf("the host routes to other nodes' pods were not all removed: %w; kept %s for the record of them",
			routesErr, version.RunDir))
	}
	removed, err := fx.removeNetwork()
	if len(removed) > 0 {
		fmt.Fprintf(w, "  removed %s from the Host Networking Service\n", strings.Join(removed, " and "))
	}
	if err != nil {
		keep(fmt.Errorf("the pod network was not fully removed: %w", err))
	}
	stateRemoved := false
	for _, t := range winTargets() {
		if t == version.RunDir && routesErr != nil {
			continue
		}
		fmt.Fprintf(w, "  removing %s\n", t)
		if err := fx.removeAll(t); err != nil {
			keep(fmt.Errorf("could not remove %s: %w", t, err))
			continue
		}
		if t == version.DataDir {
			stateRemoved = true
		}
	}
	release()
	for _, lock := range winLockFiles() {
		if err := fx.removeAll(lock); err != nil {
			keep(fmt.Errorf("could not remove %s: %w", lock, err))
		}
	}
	// The directory the roots share goes only when nothing else is in it.
	if home := filepath.Dir(version.DataDir); failed == nil && dirEmpty(home) {
		if err := fx.removeAll(home); err != nil {
			keep(fmt.Errorf("could not remove %s: %w", home, err))
		}
	}

	notice := unmarkedNotice
	if mark != nil && stateRemoved {
		if err := mark(); err != nil {
			fmt.Fprintf(w, "  WARN: could not mark Node %s for removal by the control plane: %v\n", node, err)
		} else {
			fmt.Fprintf(w, "  marked Node %s for removal by the control plane once this worker is gone\n", node)
			notice = markedNotice
		}
	}
	if failed != nil {
		if stateRemoved && notice != "" {
			fmt.Fprintln(w, notice)
		}
		return fmt.Errorf("uninstall: %w. Fix what is reported and re-run `stratum uninstall --yes` to finish", failed)
	}
	fmt.Fprintln(w, "stratum uninstalled.")
	fmt.Fprintf(w, "%s was not removed: a running program cannot delete itself. Delete it, with its directory, when it is\n"+
		"no longer needed:\n  Remove-Item -Recurse \"%s\"\n", version.StratumInstallPath, filepath.Dir(version.StratumInstallPath))
	if notice != "" {
		fmt.Fprintln(w, notice)
	}
	return nil
}

func dirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// winStopPods stops the kubelet, so that nothing starts a container again,
// then stops every container and removes every pod sandbox through the
// node's containerd, which takes the pods' endpoints off the pod network
// before the network is removed, and last has containerd delete its
// containers and images: it alone can delete a Windows image layer. A
// failure up to the sandboxes starts the kubelet again and removes nothing.
func winStopPods(w io.Writer, fx *winEffects) error {
	fmt.Fprintln(w, "  stopping the kubelet")
	if err := fx.stopSupervised("kubelet"); err != nil {
		return fmt.Errorf("uninstall: stop the kubelet: %w; nothing was removed", err)
	}
	undo := func(cause error) error {
		if err := fx.startSupervised("kubelet"); err != nil {
			return fmt.Errorf("uninstall: %w; nothing was removed, and the kubelet could not be started again: %v", cause, err)
		}
		return fmt.Errorf("uninstall: %w; the kubelet was started again and nothing was removed", cause)
	}
	deadline := time.Now().Add(kubeletStopWait)
	for {
		procs, err := fx.supervisorStatus()
		if err != nil {
			return undo(fmt.Errorf("check that the kubelet stopped: %w", err))
		}
		if !procs["kubelet"].Running {
			break
		}
		if time.Now().After(deadline) {
			return undo(fmt.Errorf("the kubelet did not stop within %s", kubeletStopWait))
		}
		time.Sleep(pollInterval)
	}
	ctr := &hostEffects{ctrRun: fx.ctrRun}
	out, err := fx.ctrRun("namespaces", "ls", "-q")
	if err != nil {
		return undo(fmt.Errorf("list containerd namespaces: %w", err))
	}
	namespaces := strings.Fields(out)
	if err := stopTasks(w, ctr, namespaces); err != nil {
		return undo(err)
	}
	if err := removeSandboxes(w, ctr, namespaces); err != nil {
		return undo(err)
	}
	if err := winReleaseImages(fx, namespaces); err != nil {
		fmt.Fprintf(w, "  WARN: containerd did not delete every container and image: %v; an image layer it left under %s "+
			"may refuse to be removed below\n", err, version.DataDir)
	}
	return nil
}

// ctrBatch is how many names one ctr command line is given.
const ctrBatch = 20

// winReleaseImages has containerd delete every container record and every
// image in namespaces, the last synchronously, so that it removes their
// snapshots before it is stopped.
func winReleaseImages(fx *winEffects, namespaces []string) error {
	var failed error
	for _, ns := range namespaces {
		for _, kind := range []struct {
			list, remove []string
		}{
			{[]string{"containers", "ls", "-q"}, []string{"containers", "rm"}},
			{[]string{"images", "ls", "-q"}, []string{"images", "rm", "--sync"}},
		} {
			out, err := fx.ctrRun(append([]string{"-n", ns}, kind.list...)...)
			if err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			names := strings.Fields(out)
			for len(names) > 0 {
				n := min(len(names), ctrBatch)
				args := append(append([]string{"-n", ns}, kind.remove...), names[:n]...)
				if _, err := fx.ctrRun(args...); err != nil {
					failed = errors.Join(failed, err)
				}
				names = names[n:]
			}
		}
	}
	return failed
}
