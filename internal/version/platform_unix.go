//go:build !windows

package version

const (
	defaultConfDir     = "/etc/stratum"
	defaultDataDir     = "/var/lib/stratum"
	defaultRunDir      = "/run/stratum"
	defaultInstallPath = "/usr/local/bin/stratum"

	// ContainerdSock is the CRI endpoint used in the kubelet config.
	ContainerdSock = "unix:///run/stratum/containerd/containerd.sock"

	// ExeSuffix is what the operating system appends to an executable's name.
	ExeSuffix = ""
)
