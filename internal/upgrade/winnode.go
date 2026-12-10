package upgrade

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ctrliq/stratum/internal/assets"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/version"
)

// A Windows worker runs from one file: the service starts the installed
// stratum binary, which stages the kubelet, containerd, kube-proxy and the
// CNI plugins it carries before it starts them. So the node is upgraded, and
// rolled back, by putting another binary at the install path and restarting
// the service. Windows does not let a running binary be written over, but
// lets it be renamed, so the binary in place is moved aside and the new one
// moved in.

// winRestartDelay is how long the running service waits, after it has
// accepted a restart, before it stops its components. An upgrade started in a
// container on the node is a descendant of the service and ends with them:
// the delay lets it exit, and the kubelet report that it did, first.
const winRestartDelay = 10 * time.Second

// winNode is the Windows worker an upgrade or a rollback acts on, with what
// a test replaces.
type winNode struct {
	// elevated reports whether this process may change the host.
	elevated func() bool
	// trusted refuses a binary that someone other than an administrator or
	// the system could have changed.
	trusted func(path string) error
	// service is the node's service as the Service Control Manager has it.
	service func() (host.ServiceStatus, error)
	// supervisorBuild is the build of the supervisor that answers on the
	// control socket, and whether one answers at all.
	supervisorBuild func() (build string, running bool)
	// ensureRestarts sets the service to be started again when it ends on
	// its own, which requestRestart relies on.
	ensureRestarts func() error
	// requestRestart asks the running service to stop its components after
	// delay and end, for the Service Control Manager to start it again.
	requestRestart func(delay time.Duration) error
	// startService starts the stopped service and waits until it runs.
	startService func() error
	// move renames a file to a name nothing has, and returns once the rename
	// is on disk.
	move func(from, to string) error
	// stamp names this run's backup.
	stamp func() string
}

// winRestart is how the node gets onto the installed binary.
type winRestart int

const (
	// winRestartService has the running service restart itself.
	winRestartService winRestart = iota
	// winStartService starts the service, which is stopped.
	winStartService
	// winNoService leaves the start to the administrator: the host has no
	// service.
	winNoService
)

// restartPlan decides how the node will be put on the installed binary, and
// refuses, before anything is changed, a node that could not be.
func (n winNode) restartPlan(cmd string) (winRestart, error) {
	svc, err := n.service()
	if err != nil {
		return 0, fmt.Errorf("stratum %s: %w; nothing was changed", cmd, err)
	}
	_, running := n.supervisorBuild()
	if svc.Installed && !host.SameWindowsPath(svc.Exe, stratumInstallPath) {
		return 0, fmt.Errorf("stratum %s: the %s service starts %s, not %s, which is the binary this command replaces, so a "+
			"restart would start the same build again. Stop the node, copy its stratum binary to %s and start the node "+
			"from there (`\"%s\" up --worker`), which points the service at it; then run this again. Nothing was changed",
			cmd, host.ServiceName, svc.Exe, stratumInstallPath, stratumInstallPath, stratumInstallPath)
	}
	switch {
	case running && svc.Running:
		return winRestartService, nil
	case running:
		return 0, fmt.Errorf("stratum %s: this node was started by hand, not by the %s service, so nothing would start it "+
			"again on another binary. Stop it (Ctrl-C in its console) and run this again: it then starts the service. "+
			"Nothing was changed", cmd, host.ServiceName)
	case svc.Running:
		return 0, fmt.Errorf("stratum %s: the %s service is running but its supervisor does not answer on %s, so it cannot "+
			"be asked to restart. If it is still starting, wait for it and run this again; otherwise stop it "+
			"(`Stop-Service %s`) and run this again, which starts it. Nothing was changed",
			cmd, host.ServiceName, version.ControlSocket, host.ServiceName)
	case svc.Installed:
		return winStartService, nil
	}
	return winNoService, nil
}

func (r winRestart) preview() string {
	switch r {
	case winRestartService:
		return fmt.Sprintf("would ask the running %s service to restart on it", host.ServiceName)
	case winStartService:
		return fmt.Sprintf("would start the %s service, which is stopped, on it", host.ServiceName)
	}
	return fmt.Sprintf("would start nothing: this host has no %s service", host.ServiceName)
}

// restart puts the node on the installed binary as plan says.
func (n winNode) restart(w io.Writer, plan winRestart) error {
	byHand := fmt.Sprintf("%s is in place and runs once the service is restarted: `Restart-Service %s`",
		stratumInstallPath, host.ServiceName)
	switch plan {
	case winRestartService:
		k8sutil.Step(w, fmt.Sprintf("Restart the %s service on %s", host.ServiceName, stratumInstallPath))
		if err := n.ensureRestarts(); err != nil {
			return fmt.Errorf("set the %s service to start again after it ends: %w; %s", host.ServiceName, err, byHand)
		}
		if err := n.requestRestart(winRestartDelay); err != nil {
			return fmt.Errorf("ask the %s service to restart: %w; %s", host.ServiceName, err, byHand)
		}
		fmt.Fprintf(w, "  the service stops containerd, the kubelet and kube-proxy in %v and ends; the Service Control Manager\n"+
			"  then starts it on %s, which stages the binaries it carries and starts them\n", winRestartDelay, stratumInstallPath)
		fmt.Fprintf(w, "  this command does not wait for that: a run inside a container on this node ends with the restart.\n"+
			"  Watch the Node become Ready, and %s if it does not\n", filepath.Join(version.LogDir, "stratum.log"))
	case winStartService:
		k8sutil.Step(w, fmt.Sprintf("Start the %s service on %s", host.ServiceName, stratumInstallPath))
		if err := n.startService(); err != nil {
			return fmt.Errorf("start the %s service: %w; %s is in place", host.ServiceName, err, stratumInstallPath)
		}
		fmt.Fprintf(w, "  the %s service is running\n", host.ServiceName)
	default:
		fmt.Fprintf(w, "this host has no %s service to start; start the node with `\"%s\" up --worker`\n",
			host.ServiceName, stratumInstallPath)
	}
	return nil
}

// replaceInstalled puts a copy of src at the install path. The binary that
// is there, which the service may be running, is first moved to aside; moved
// reports whether there was one. The copy is written beside the install path,
// so it takes that directory's access list and not the one src has, and is
// compared with src before anything is moved. If the copy cannot be moved in,
// the binary moved aside is moved back.
func (n winNode) replaceInstalled(w io.Writer, src, aside, ts string) (moved bool, err error) {
	if err := os.MkdirAll(filepath.Dir(stratumInstallPath), 0o755); err != nil {
		return false, err
	}
	staged := stratumInstallPath + winStagedInfix + ts
	discard := func(cause error) error {
		if rmErr := os.Remove(staged); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("%w; and %s could not be removed: %v", cause, staged, rmErr)
		}
		return cause
	}
	if err := copyFile(w, src, staged, 0o755); err != nil {
		return false, discard(fmt.Errorf("copy %s to %s: %w", src, staged, err))
	}
	same, err := sameContent(src, staged)
	if err != nil {
		return false, discard(fmt.Errorf("check the copy %s against %s: %w", staged, src, err))
	}
	if !same {
		return false, discard(fmt.Errorf("the copy %s does not hold what %s does", staged, src))
	}
	switch _, err := os.Lstat(stratumInstallPath); {
	case err == nil:
		if err := n.move(stratumInstallPath, aside); err != nil {
			return false, discard(fmt.Errorf("move %s aside to %s: %w", stratumInstallPath, aside, err))
		}
		moved = true
	case !errors.Is(err, fs.ErrNotExist):
		return false, discard(err)
	}
	if err := n.move(staged, stratumInstallPath); err != nil {
		cause := fmt.Errorf("move %s into place as %s: %w", staged, stratumInstallPath, err)
		if !moved {
			return false, discard(cause)
		}
		if backErr := n.move(aside, stratumInstallPath); backErr != nil {
			return true, fmt.Errorf("%w; and the binary that was there could not be moved back (%v): it is at %s, and the "+
				"service cannot start until it, or %s, is moved to %s", cause, backErr, aside, staged, stratumInstallPath)
		}
		return false, discard(fmt.Errorf("%w; the binary that was there is back in place", cause))
	}
	return moved, nil
}

// The names of the files an upgrade or a rollback leaves beside the install
// path while it works: the copy on its way in, and the binary a rollback
// moved out, which Windows keeps until the service that runs it has ended.
const (
	winStagedInfix   = ".new-"
	winReplacedInfix = ".old-"
)

// sweepLeftovers removes what an earlier upgrade or rollback could not: a
// copy an interrupted run left, and a binary a rollback moved out while the
// service was running it. One still in use stays for the next run.
func sweepLeftovers() {
	dir, base := filepath.Dir(stratumInstallPath), filepath.Base(stratumInstallPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		for _, infix := range []string{winStagedInfix, winReplacedInfix} {
			if ts, ok := strings.CutPrefix(e.Name(), base+infix); ok && validStamp(ts) && e.Type().IsRegular() {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
}

// upgrade is the per-node upgrade of a Windows worker to the executing
// binary: the checks, which change nothing, then the binary swap, then the
// restart. It ends once the restart is asked for and the swap is on disk.
func (n winNode) upgrade(w io.Writer, o NodeOptions) error {
	if err := requireRunningFrom(o.From); err != nil {
		return err
	}
	if o.Target == "" {
		o.Target = version.K8sVersion
	}
	if o.Target != version.K8sVersion {
		return targetMismatch(o.Target, o.From)
	}
	if err := checkPinnedBuild(o); err != nil {
		return err
	}
	self, err := selfExecutable()
	if err != nil {
		return fmt.Errorf("stratum upgrade: identify the executing binary: %w", err)
	}
	if err := n.trusted(self); err != nil {
		return fmt.Errorf("stratum upgrade: %w. Nothing was changed", err)
	}
	if err := stagedPayload(self); err != nil {
		if errors.Is(err, assets.ErrNoPayload) {
			return fmt.Errorf("stratum upgrade: %s carries no embedded payload, so the node would keep the kubelet and "+
				"containerd it has; use the packaged Windows binary. Nothing was changed", self)
		}
		return fmt.Errorf("stratum upgrade: read the payload of %s: %w", self, err)
	}
	if o.ImportImages {
		fmt.Fprintln(w, "stratum upgrade: a Windows node pulls the images it runs; there is nothing to import")
		return nil
	}
	if !o.DryRun {
		if !o.Check && !n.elevated() {
			return errors.New("stratum upgrade changes this host and must run elevated: start it from an Administrator PowerShell or command prompt")
		}
		op := "upgrade"
		if o.Check {
			op = "upgrade --check"
		}
		release, err := lockNode(op)
		if err != nil {
			return err
		}
		defer release()
	}
	installed, err := installedIsThisBuild()
	if err != nil {
		return fmt.Errorf("stratum upgrade: compare %s with this build: %w; nothing was changed", stratumInstallPath, err)
	}
	build, running := n.supervisorBuild()
	if installed && running && build == version.BuildID {
		fmt.Fprintf(w, "stratum upgrade: this node already runs Kubernetes %s on this build; nothing to do\n", o.Target)
		return nil
	}
	if o.Check {
		if installed {
			fmt.Fprintf(w, "stratum upgrade: %s is this build, but the node does not run it yet\n", stratumInstallPath)
		}
		return ErrUpgradeNeeded
	}
	plan, err := n.restartPlan("upgrade")
	if err != nil {
		return err
	}
	if o.DryRun {
		if installed {
			fmt.Fprintf(w, "%s is already this build\n", stratumInstallPath)
		} else {
			fmt.Fprintf(w, "would move %s aside to %s.bak-<stamp> and install %s in its place\n", stratumInstallPath, stratumInstallPath, self)
		}
		fmt.Fprintln(w, plan.preview())
		return nil
	}
	sweepLeftovers()
	if installed {
		fmt.Fprintf(w, "stratum upgrade: %s is already this build\n", stratumInstallPath)
	} else {
		k8sutil.Step(w, fmt.Sprintf("Install %s as %s", self, stratumInstallPath))
		ts := n.stamp()
		bak := stratumInstallPath + ".bak-" + ts
		if _, err := os.Lstat(bak); err == nil {
			return fmt.Errorf("stratum upgrade: the backup %s already exists; run the upgrade again. Nothing was changed", bak)
		}
		moved, err := n.replaceInstalled(w, self, bak, ts)
		if err != nil {
			return fmt.Errorf("stratum upgrade: %w", err)
		}
		if moved {
			fmt.Fprintf(w, "  the binary that was installed is kept as %s; `stratum rollback` restores it\n", bak)
		}
		if err := pruneOldBackups(filepath.Dir(stratumInstallPath), keepBackupSets,
			backupPattern{prefix: filepath.Base(stratumInstallPath) + ".bak-"}); err != nil {
			fmt.Fprintf(w, "  WARN: could not remove older backups beside %s: %v\n", stratumInstallPath, err)
		}
	}
	return n.restart(w, plan)
}

// rollback puts the binary the last upgrade replaced back at the install
// path and restarts the node on it. The backup stays, so a second rollback
// restores the same binary.
func (n winNode) rollback(w io.Writer, o RollbackOptions) error {
	if o.EtcdSnapshot != "" {
		return errors.New("stratum rollback: --etcd-snapshot restores a control plane's etcd, and a Windows node is a worker")
	}
	if !o.DryRun {
		if !n.elevated() {
			return errors.New("stratum rollback changes this host and must run elevated: start it from an Administrator PowerShell or command prompt")
		}
		release, err := lockNode("rollback")
		if err != nil {
			return err
		}
		defer release()
	}
	sets, err := scanBackupSets()
	if err != nil {
		return fmt.Errorf("stratum rollback: %w; nothing was changed", err)
	}
	_, items := newestSet(sets)
	bak := ""
	for _, it := range items {
		if it.dst == stratumInstallPath {
			bak = it.bak
		}
	}
	if bak == "" {
		return fmt.Errorf("stratum rollback: no backup to roll back to: an upgrade keeps the binary it replaced as %s.bak-<stamp>, "+
			"and there is none", stratumInstallPath)
	}
	if err := n.trusted(bak); err != nil {
		return fmt.Errorf("stratum rollback: %w. Nothing was changed", err)
	}
	restored := false
	if _, err := os.Lstat(stratumInstallPath); err == nil {
		if restored, err = sameContent(bak, stratumInstallPath); err != nil {
			return fmt.Errorf("stratum rollback: compare %s with %s: %w; nothing was changed", stratumInstallPath, bak, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stratum rollback: %w; nothing was changed", err)
	}
	plan, err := n.restartPlan("rollback")
	if err != nil {
		return err
	}
	if o.DryRun {
		if restored {
			fmt.Fprintf(w, "%s already holds what the backup %s does\n", stratumInstallPath, bak)
		} else {
			fmt.Fprintf(w, "would restore %s from %s\n", stratumInstallPath, bak)
		}
		fmt.Fprintln(w, plan.preview())
		return nil
	}
	sweepLeftovers()
	if restored {
		fmt.Fprintf(w, "stratum rollback: %s already holds what the backup %s does\n", stratumInstallPath, bak)
	} else {
		k8sutil.Step(w, fmt.Sprintf("Restore %s from %s", stratumInstallPath, bak))
		ts := n.stamp()
		aside := stratumInstallPath + winReplacedInfix + ts
		moved, err := n.replaceInstalled(w, bak, aside, ts)
		if err != nil {
			return fmt.Errorf("stratum rollback: %w", err)
		}
		if moved {
			if err := os.Remove(aside); err != nil {
				fmt.Fprintf(w, "  the binary that was installed is at %s while the service still runs it; the next upgrade or rollback removes it\n", aside)
			}
		}
	}
	return n.restart(w, plan)
}
