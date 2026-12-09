//go:build windows

package uninstall

import (
	"os"
	"syscall"
)

// signalPID ends the process: Windows delivers neither SIGTERM nor SIGKILL to
// another process, so both mean terminate.
func signalPID(pid int, _ syscall.Signal) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }()
	return p.Kill()
}
