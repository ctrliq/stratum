//go:build unix

package uninstall

import "syscall"

func signalPID(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
