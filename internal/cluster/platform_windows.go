//go:build windows

package cluster

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// containerdServing reports whether containerd serves its named pipe. A pipe
// whose every instance is taken by a client exists, and says so with
// ERROR_PIPE_BUSY.
func containerdServing(pipe string) bool {
	_, err := os.Stat(pipe)
	return err == nil || errors.Is(err, windows.ERROR_PIPE_BUSY)
}

// importNodeImages does nothing: the payload carries Linux images only, and a
// Windows node pulls what it runs.
func importNodeImages(context.Context) error { return nil }

// addWorkerHostTasks does nothing: the only such task keeps an AppArmor
// profile loaded.
func addWorkerHostTasks(*runGroup) {}

// DefaultConfigPath is the declarative config file `stratum up` reads.
const DefaultConfigPath = `C:\ProgramData\stratum\etc\config.yaml`
