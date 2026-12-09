//go:build unix

package interrupt

import (
	"os"
	"syscall"
)

func killSelf() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }
