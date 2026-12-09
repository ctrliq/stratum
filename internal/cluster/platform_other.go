//go:build !windows

package cluster

import (
	"context"
	"os"
)

// containerdServing reports whether containerd has created its socket.
func containerdServing(sock string) bool {
	_, err := os.Stat(sock)
	return err == nil
}

// importNodeImages loads the images the node's first pods start from into
// containerd, before the kubelet starts.
func importNodeImages(ctx context.Context) error { return importPayloadImages(ctx) }

// addWorkerHostTasks starts the tasks that keep a worker's host as its
// containers need it while the node runs.
func addWorkerHostTasks(tasks *runGroup) {
	tasks.add("AppArmor runc profile", appArmorProfileLoop)
}

// DefaultConfigPath is the declarative config file `stratum up` reads.
const DefaultConfigPath = "/etc/stratum/config.yaml"
