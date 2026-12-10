//go:build windows

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/windows"

	"github.com/ctrliq/stratum/internal/comps"
	"github.com/ctrliq/stratum/internal/etcdsnap"
	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/supervisor"
	"github.com/ctrliq/stratum/internal/version"
)

// windowsNode is this host.
func windowsNode() winNode {
	return winNode{
		elevated:        host.Elevated,
		trusted:         host.TrustedBinary,
		service:         host.QueryService,
		supervisorBuild: runningSupervisorBuild,
		ensureRestarts:  host.EnsureServiceRestarts,
		requestRestart: func(delay time.Duration) error {
			return supervisor.DialReExecAfter(version.ControlSocket, delay)
		},
		startService: host.StartService,
		move:         moveDurable,
		stamp:        etcdsnap.NowStamp,
	}
}

// runningSupervisorBuild asks the supervisor on the control socket for its
// build. One that answers the socket but not the question is running, on a
// build that cannot be this one.
func runningSupervisorBuild() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	build, err := supervisor.Build(ctx, version.ControlSocket)
	if err == nil {
		return build, true
	}
	return "", comps.SupervisorRunning()
}

// moveDurable renames from to to, which must not exist, and returns once the
// rename is on disk. It moves a binary that is running, which a write over
// it could not replace.
func moveDurable(from, to string) error {
	f, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(f, t, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// UpgradeWindowsNode upgrades this Windows worker to the executing binary:
// it installs the binary where the service starts it from and has the
// service restart on it.
func UpgradeWindowsNode(w io.Writer, o NodeOptions) error { return windowsNode().upgrade(w, o) }

// RollbackWindowsNode restores the binary the last upgrade of this Windows
// worker replaced and has the service restart on it.
func RollbackWindowsNode(w io.Writer, o RollbackOptions) error { return windowsNode().rollback(w, o) }

// HandOffWindows makes `stratum upgrade --from <new binary>` work when the
// installed binary runs it: the node is upgraded to the executing binary, so
// the staged one has to do it. Windows cannot replace a running process, so
// the staged binary runs as a child with the same arguments, and this
// process ends with its exit status. The staged binary is checked first: it
// runs with this process's rights.
//
// It returns nil without doing anything when from is empty or is this
// binary, and does not return once the child has run.
func HandOffWindows(w io.Writer, from string, args []string, _ bool) error {
	if from == "" {
		return nil
	}
	fi, err := os.Lstat(from)
	if err != nil {
		return fmt.Errorf("upgrade binary %s: %w", from, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file: --from takes the upgrade binary itself (the new stratum binary)", from)
	}
	self, err := selfExecutable()
	if err != nil {
		return fmt.Errorf("stratum upgrade: cannot tell whether --from %s is this binary: %w", from, err)
	}
	if selfFi, err := os.Stat(self); err == nil && os.SameFile(selfFi, fi) {
		return nil
	}
	if os.Getenv(handoffEnv) != "" {
		return fmt.Errorf("stratum upgrade: already handed off once, but %s is not the binary running (%s); refusing to hand off again", from, self)
	}
	if err := host.TrustedBinary(from); err != nil {
		return fmt.Errorf("stratum upgrade: %w. Nothing was changed", err)
	}
	fmt.Fprintf(w, "stratum upgrade: handing off to the upgrade binary %s, which carries the version being installed\n", from)
	cmd := exec.Command(from, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), handoffEnv+"=1")
	err = cmd.Run()
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		os.Exit(exited.ExitCode())
	}
	if err != nil {
		return fmt.Errorf("stratum upgrade: run %s: %w", from, err)
	}
	os.Exit(0)
	return nil
}
