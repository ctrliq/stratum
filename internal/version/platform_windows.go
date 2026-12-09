//go:build windows

package version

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
