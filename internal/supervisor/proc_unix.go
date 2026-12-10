//go:build unix

package supervisor

import (
	"os"
	"os/exec"
	"syscall"
)

// execProcess is syscall.Exec, indirected so a test can see the re-exec
// without replacing the test binary.
var execProcess = syscall.Exec

// canExecute reports whether the regular file fi may be executed.
func canExecute(fi os.FileInfo) bool { return fi.Mode().Perm()&0o111 != 0 }

// setGroup gives cmd its own process group, so a stop signals the
// component's children too.
func setGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func adoptGroup(*exec.Cmd) error { return nil }

func releaseGroup(int) {}

func terminateGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGTERM) }

func killGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
