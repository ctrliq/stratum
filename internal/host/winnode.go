package host

import (
	"errors"
	"fmt"
	"strings"
)

// minWindowsBuild is the first build a Windows node is supported on: Windows
// Server 2025.
const minWindowsBuild = 26100

// checkWindowsVersion refuses a Windows release older than minWindowsBuild.
func checkWindowsVersion(major, minor, build uint32) error {
	if major > 10 || (major == 10 && build >= minWindowsBuild) {
		return nil
	}
	return fmt.Errorf("this host runs Windows %d.%d build %d, and a Stratum node needs build %d (Windows Server 2025) or later",
		major, minor, build, minWindowsBuild)
}

// containersFeatureArgs is the PowerShell command line that prints the
// install state of the Containers feature.
var containersFeatureArgs = []string{"-NoProfile", "-NonInteractive", "-Command", "$ProgressPreference = 'SilentlyContinue'; (Get-WindowsFeature -Name Containers).InstallState"}

const installContainersFeature = "install it with `Install-WindowsFeature -Name Containers` in an elevated PowerShell, then reboot"

// checkContainersFeature reads what containersFeatureArgs printed, with the
// error running it returned, and refuses a host where the feature is not
// installed and active. A state it cannot read is refused too: without the
// feature containerd starts and no pod ever does.
func checkContainersFeature(out string, runErr error) error {
	state := strings.TrimSpace(out)
	switch {
	case runErr != nil:
		return fmt.Errorf("cannot tell whether the Windows Containers feature is installed: Get-WindowsFeature: %w: %s; if it is not, %s",
			runErr, state, installContainersFeature)
	case state == "Installed":
		return nil
	case state == "InstallPending":
		return errors.New("the Windows Containers feature is installed but not active until this host reboots; reboot it and run this again")
	case state == "Available" || state == "Removed" || state == "UninstallPending":
		return fmt.Errorf("the Windows Containers feature is not installed (%s); %s", state, installContainersFeature)
	}
	return fmt.Errorf("cannot tell whether the Windows Containers feature is installed: Get-WindowsFeature printed %q; if it is not, %s",
		state, installContainersFeature)
}

// firewallRule is one inbound allow rule in Windows Firewall.
type firewallRule struct {
	Name, Protocol, Ports string
}

// FirewallRulePrefix opens the name of every Windows Firewall rule Stratum
// adds, so they can be found again and removed.
const FirewallRulePrefix = "stratum-"

// windowsFirewallRules are the inbound ports a Windows worker opens: the
// kubelet's API, which the control plane dials for logs and exec, and the
// NodePort range.
func windowsFirewallRules() []firewallRule {
	return []firewallRule{
		{FirewallRulePrefix + "kubelet", "TCP", "10250"},
		{FirewallRulePrefix + "nodeports-tcp", "TCP", "30000-32767"},
		{FirewallRulePrefix + "nodeports-udp", "UDP", "30000-32767"},
	}
}

// addArgs and deleteArgs are the netsh command lines that add the rule and
// remove every rule of its name.
func (r firewallRule) addArgs() []string {
	return []string{"advfirewall", "firewall", "add", "rule", "name=" + r.Name, "dir=in", "action=allow",
		"protocol=" + r.Protocol, "localport=" + r.Ports}
}

func (r firewallRule) deleteArgs() []string {
	return []string{"advfirewall", "firewall", "delete", "rule", "name=" + r.Name}
}

// ServiceName is the Windows service that starts the node after a reboot.
const ServiceName = "stratum"

const (
	serviceDisplayName = "Stratum Kubernetes Engine node agent"
	serviceDescription = "Runs containerd and the kubelet for this Stratum node."
)

// serviceCommandLine checks argv, the command line the service runs, and
// returns it as the Service Control Manager stores it. argv[0] must be an
// absolute path: the service starts with no working directory or PATH of the
// caller's.
func serviceCommandLine(argv []string) (string, error) {
	if len(argv) < 2 {
		return "", fmt.Errorf("the %s service needs a command to run, got %q", ServiceName, argv)
	}
	if !isWindowsAbs(argv[0]) {
		return "", fmt.Errorf("the %s service needs the absolute path of the binary, got %q", ServiceName, argv[0])
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		if strings.ContainsRune(a, 0) {
			return "", fmt.Errorf("the %s service's argument %d holds a NUL byte", ServiceName, i)
		}
		parts[i] = escapeWindowsArg(a)
	}
	return strings.Join(parts, " "), nil
}

// isWindowsAbs reports whether p is a drive-letter or UNC absolute path,
// whatever the operating system this runs on.
func isWindowsAbs(p string) bool {
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		c := p[0] | 0x20
		return c >= 'a' && c <= 'z'
	}
	return len(p) > 2 && strings.HasPrefix(p, `\\`)
}

// escapeWindowsArg quotes one argument as CommandLineToArgvW reads it back:
// in quotes when it is empty or holds a space or tab, with a backslash before
// each quote and the backslashes in front of a quote doubled. It is
// syscall.EscapeArg, which only a Windows build has, so the Service Control
// Manager's copy of a command line can be compared with it on any host.
func escapeWindowsArg(s string) string {
	if s == "" {
		return `""`
	}
	quote := strings.ContainsAny(s, " \t")
	if !quote && !strings.ContainsAny(s, `"\`) {
		return s
	}
	var b strings.Builder
	if quote {
		b.WriteByte('"')
	}
	slashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteByte(s[i])
	}
	if quote {
		b.WriteString(strings.Repeat(`\`, slashes))
		b.WriteByte('"')
	}
	return b.String()
}

// The access lists of a Windows node's directories, as SDDL. Both replace
// whatever the directory inherited: under C:\ProgramData that lets any user
// create files. A public directory is one any user may read, as a 0755 one is
// on Linux; a private one holds keys, credentials or the control socket.
const (
	publicDirSDDL  = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"
	privateDirSDDL = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
)

// daclCurrent reports whether have, the SDDL of a directory's access list,
// is protected from inheritance and holds exactly the entries of want.
func daclCurrent(have, want string) bool {
	haveFlags, haveEntries, ok := splitDACL(have)
	_, wantEntries, wantOK := splitDACL(want)
	return ok && wantOK && strings.Contains(haveFlags, "P") && haveEntries == wantEntries
}

// splitDACL splits the access list of an SDDL string into its flags and its
// entries.
func splitDACL(sddl string) (flags, entries string, ok bool) {
	_, dacl, found := strings.Cut(sddl, "D:")
	if !found {
		return "", "", false
	}
	flags, entries, found = strings.Cut(dacl, "(")
	if !found {
		return "", "", false
	}
	if i := strings.Index(entries, "S:"); i >= 0 {
		entries = entries[:i]
	}
	return flags, "(" + entries, true
}

// underDir reports whether path is inside dir, comparing as Windows does,
// without regard to case.
func underDir(path, dir string) bool {
	path, dir = strings.ToLower(windowsClean(path)), strings.ToLower(windowsClean(dir))
	return strings.HasPrefix(path, dir+`\`)
}

// windowsClean removes . and .. elements and repeated separators from a
// Windows path, on any host.
func windowsClean(p string) string {
	var out []string
	for _, e := range strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' }) {
		switch e {
		case ".":
		case "..":
			if len(out) > 1 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, e)
		}
	}
	return strings.Join(out, `\`)
}
