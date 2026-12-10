//go:build windows

package cli

import (
	"github.com/ctrliq/stratum/internal/uninstall"
	"github.com/ctrliq/stratum/internal/upgrade"
)

// What upgrade, rollback and uninstall do to this node: a Windows worker's
// own, which replace the binary the service runs and remove what a Windows
// node leaves on its host.
var (
	upgradeNode  = upgrade.UpgradeWindowsNode
	handOff      = upgrade.HandOffWindows
	rollbackNode = upgrade.RollbackWindowsNode
	runUninstall = uninstall.RunWindows
)
