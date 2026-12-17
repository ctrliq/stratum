package ha

import (
	"fmt"

	"github.com/ctrliq/stratum/internal/nodestate"
)

// checkJoinVIPMode refuses a joining control plane that would announce the
// cluster's VIP differently from the cluster: only the lease holder
// announces it, so a mismatch leaves the VIP unreachable whenever the odd
// node holds the lease. grantMode is the mode the join bundle's metadata
// records, "" from a publisher that predates it, which leaves the joiner's
// config in charge. Peering is per node and never compared.
func checkJoinVIPMode(grantMode string, joiner nodestate.VIP) error {
	if grantMode == "" || joiner.Address == "" {
		return nil
	}
	switch mode := joiner.Mode(); {
	case grantMode == nodestate.VIPModeBGP && mode != nodestate.VIPModeBGP:
		return fmt.Errorf("HA join: the cluster announces its VIP %s over BGP, but this control plane's spec.vip has no bgp block: "+
			"give it spec.vip.bgp with its own localASN and peers and re-run the join (no certificates were issued and etcd is untouched)", joiner.Address)
	case grantMode == nodestate.VIPModeARP && mode == nodestate.VIPModeBGP:
		return fmt.Errorf("HA join: the cluster announces its VIP %s over ARP, but this control plane's spec.vip sets bgp: "+
			"remove spec.vip.bgp and re-run the join (no certificates were issued and etcd is untouched)", joiner.Address)
	}
	return nil
}
