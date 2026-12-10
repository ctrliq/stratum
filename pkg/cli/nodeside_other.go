//go:build !windows

package cli

import (
	"github.com/ctrliq/stratum/internal/uninstall"
	"github.com/ctrliq/stratum/internal/upgrade"
)

// What upgrade, rollback and uninstall do to this node, behind seams. The
// node upgrade needs a real node, so a test can pin `upgrade --check`'s
// sentinel (*ErrExitCode) only by supplying the outcome itself.
var (
	upgradeNode  = upgrade.UpgradeNode
	handOff      = upgrade.HandOff
	rollbackNode = upgrade.RollbackNode
	runUninstall = uninstall.RunWithOptions
)
