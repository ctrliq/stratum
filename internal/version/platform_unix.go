//go:build !windows

package version

const (
	defaultConfDir     = "/etc/stratum"
	defaultDataDir     = "/var/lib/stratum"
	defaultRunDir      = "/run/stratum"
	defaultInstallPath = "/usr/local/bin/stratum"

	// ContainerdSock is the CRI endpoint used in the kubelet config.
	ContainerdSock = "unix:///run/stratum/containerd/containerd.sock"

	// ContainerdAddress is the same endpoint as a containerd client dials it.
	ContainerdAddress = "/run/stratum/containerd/containerd.sock"

	// ExeSuffix is what the operating system appends to an executable's name.
	ExeSuffix = ""
)

// setPlatformRoots does nothing: the containerd registry paths are the
// host's, not under the stratum roots.
func setPlatformRoots() {}
