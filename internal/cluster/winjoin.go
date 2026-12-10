package cluster

import (
	"fmt"
	goruntime "runtime"
)

// CheckJoinRoutingMode checks --routing-mode, the Cilium routing mode a worker
// join line carries, for a worker on the operating system goos. Any worker
// refuses a mode Cilium does not have. A Windows worker also refuses a cluster
// that does not route natively: Cilium does not run on Windows, so its pods
// are reached over the node network, by routes to its pod range, and the pods
// of a tunnel-mode cluster never take those.
func CheckJoinRoutingMode(goos, mode string) error {
	switch mode {
	case "", "tunnel", "native":
	default:
		return fmt.Errorf("--routing-mode %q is not tunnel or native", mode)
	}
	if goos != "windows" || mode == "native" {
		return nil
	}
	given := "carries no --routing-mode, which is tunnel mode"
	if mode != "" {
		given = "carries --routing-mode " + mode
	}
	return fmt.Errorf("a Windows worker joins only a cluster whose Cilium routes pod traffic natively, and this join %s: "+
		"Cilium does not run on Windows, so the cluster reaches a Windows node's pods over the node network, which a "+
		"tunnel-mode cluster does not do. Set spec.network.cilium.routingMode: native, with ipv4NativeRoutingCIDR, in "+
		"every control plane's config file and restart `stratum up` on each; then run `stratum token create` on a "+
		"control plane and use the worker join line it prints, which carries --routing-mode native", given)
}

// joinOS is the operating system a worker join is checked for. A var so a
// test can check a Windows join on any host.
var joinOS = goruntime.GOOS
