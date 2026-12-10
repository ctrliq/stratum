package version

// The layout of a Windows node, readable by a build for any operating system:
// a control plane is Linux, and names these paths in the Jobs it runs on a
// Windows worker. The Windows build takes its own roots from them.
const (
	WindowsConfDir     = `C:\ProgramData\stratum\etc`
	WindowsDataDir     = `C:\ProgramData\stratum\data`
	WindowsRunDir      = `C:\ProgramData\stratum\run`
	WindowsInstallPath = `C:\Program Files\stratum\stratum.exe`

	// WindowsUpgradeStagePath is where a cluster upgrade expects the Windows
	// upgrade binary on every Windows node unless it is told another path: in
	// the node's UpgradeStageDir.
	WindowsUpgradeStagePath = WindowsDataDir + `\upgrade\stratum.exe`

	// WindowsOS is status.nodeInfo.operatingSystem on a Windows node.
	WindowsOS = "windows"
)
