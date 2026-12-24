//go:build windows

package flock

import (
	"os"

	"golang.org/x/sys/windows"
)

// ErrWouldBlock is the error TryLock wraps when another holder has the lock.
var ErrWouldBlock error = windows.ERROR_LOCK_VIOLATION

// lockOffsetHigh places the one locked byte far past any content: a Windows
// byte-range lock is mandatory, and a holder's file must stay readable.
const lockOffsetHigh = 0x40000000

func region() *windows.Overlapped {
	return &windows.Overlapped{OffsetHigh: lockOffsetHigh}
}

// TryLock takes an exclusive lock on f without waiting.
func TryLock(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, region())
}

// Unlock releases the lock TryLock took on f.
func Unlock(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, region())
}
