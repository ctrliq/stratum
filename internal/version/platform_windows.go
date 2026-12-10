//go:build windows

package version

import "path/filepath"

// A Windows node has no /etc/containerd to share with a host containerd, so
// the registry files live under the stratum config root.
func setPlatformRoots() {
	CertsDir = filepath.Join(ConfDir, "containerd", "certs.d")
	ContainerdConfD = filepath.Join(ConfDir, "containerd", "conf.d", "stratum-registry.toml")
}

const (
	defaultConfDir     = `C:\ProgramData\stratum\etc`
	defaultDataDir     = `C:\ProgramData\stratum\data`
	defaultRunDir      = `C:\ProgramData\stratum\run`
	defaultInstallPath = `C:\Program Files\stratum\stratum.exe`

	// ContainerdSock is the CRI endpoint used in the kubelet config.
	ContainerdSock = "npipe:////./pipe/stratum-containerd"

	// ContainerdAddress is the same endpoint as a containerd client dials it.
	ContainerdAddress = `\\.\pipe\stratum-containerd`

	// ExeSuffix is what the operating system appends to an executable's name.
	ExeSuffix = ".exe"
)
