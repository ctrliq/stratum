//go:build !windows

package host

// Preflight checks, before a start changes anything, that this host can run
// a node at all. A Linux host's checks run in Prereqs.
func Preflight() error { return nil }

// Dirs creates the node's on-disk layout.
func Dirs() error { return linuxDirs() }

// Prereqs prepares the host's kernel, firewall and security modules for a
// node.
func Prereqs(o PrereqOptions) error { return linuxPrereqs(o) }

// InstallUnit installs what starts argv again after a reboot or a crash: the
// systemd unit.
func InstallUnit(argv []string) error { return installSystemdUnit(argv) }

// TrustPodCIDRs lets pod traffic through the host's firewalld.
func TrustPodCIDRs(podCIDR string) { trustPodCIDRsInFirewalld(podCIDR) }

// WarnClosedNodePorts prints a WARN line when firewalld may block the ports
// between nodes.
func WarnClosedNodePorts(nodeIP, podCIDR string, role NodePortRole) {
	warnClosedFirewalldPorts(nodeIP, podCIDR, role)
}

// RunUnderServiceManager runs run. systemd starts a node as an ordinary
// process and stops it with a signal, so there is nothing to attach to.
func RunUnderServiceManager(run func() error) error { return run() }
