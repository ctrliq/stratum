//go:build unix

package flock

import (
	"os"
	"syscall"
)

// ErrWouldBlock is the error TryLock wraps when another holder has the lock.
var ErrWouldBlock error = syscall.EWOULDBLOCK

// TryLock takes an exclusive lock on f without waiting.
func TryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// Unlock releases the lock TryLock took on f.
func Unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
