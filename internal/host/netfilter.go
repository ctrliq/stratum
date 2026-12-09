package host

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ciliumRuleModules are the kernel modules the iptables rules of the shipped
// Cilium configuration use. The agent installs its rules in one pass that
// stops at the first failure, and it keeps running without them. One of the
// rules marks the packets of the node's own processes: without the mark
// Cilium takes them for traffic from outside the cluster, and a network
// policy that admits the node drops the kubelet's probes.
//
// The agent also uses the socket match when the kernel has xt_socket, and
// installs its rules without it otherwise, so xt_socket is not in the list.
//
// The cilium-config keys that select those rules are pinned by
// TestCiliumIptablesRuleSetIsTheOneHostPreparationChecks in internal/addons.
var ciliumRuleModules = []string{"xt_mark", "xt_comment", "xt_CT", "xt_TPROXY", "xt_addrtype"}

// iptablesBackendModules are the two ways those rules reach the kernel:
// through nf_tables, or through the legacy tables. Either one serves.
var iptablesBackendModules = []string{"nft_compat", "ip_tables"}

var (
	sysModule        = "/sys/module"
	kernelModuleTree = func() string { return filepath.Join("/lib/modules", kernelRelease()) }
	runModprobe      = func(module string) error { return hostCmd("modprobe", module).Run() }
)

// moduleAvailable reports whether the kernel holds module or can load it.
func moduleAvailable(module string) bool {
	if _, err := os.Stat(filepath.Join(sysModule, module)); err == nil {
		return true
	}
	return runModprobe(module) == nil
}

// checkNetfilterModules loads the modules Cilium's iptables rules need. A new
// node that lacks one is refused. A node that was brought up before ran
// without it until now, and refusing that node would stop its pods, so it gets
// a warning.
//
// A host without a module tree for its kernel can load nothing, whatever its
// kernel can do, so nothing is concluded there. A container that acts as a
// node is such a host.
func checkNetfilterModules(existing bool) error {
	var missing []string
	for _, m := range ciliumRuleModules {
		if !moduleAvailable(m) {
			missing = append(missing, m)
		}
	}
	if !slices.ContainsFunc(iptablesBackendModules, moduleAvailable) {
		missing = append(missing, iptablesBackendModules[0])
	}
	if len(missing) == 0 {
		return nil
	}
	if _, err := os.Stat(kernelModuleTree()); err != nil {
		return nil
	}
	problem := fmt.Sprintf("the kernel cannot load %s, which Cilium's iptables rules need: without its rules Cilium takes "+
		"this node's own traffic for traffic from outside the cluster, and a network policy that admits the node drops the kubelet's probes",
		strings.Join(missing, ", "))
	fix := fmt.Sprintf("install the modules for the running kernel (on Rocky Linux and RHEL 10: dnf install kernel-modules-extra-%s)", kernelRelease())
	if existing {
		fmt.Printf("  WARN: %s; %s: Cilium installs its rules once the kernel can load them, without a restart\n", problem, fix)
		return nil
	}
	return fmt.Errorf("%s; %s, then run stratum up again", problem, fix)
}
