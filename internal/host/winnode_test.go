package host

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCheckWindowsVersion(t *testing.T) {
	for _, tt := range []struct {
		major, minor, build uint32
		ok                  bool
	}{
		{10, 0, 26100, true},
		{10, 0, 26200, true},
		{11, 0, 1, true},
		{10, 0, 26099, false},
		{10, 0, 20348, false},
		{6, 3, 9600, false},
	} {
		err := checkWindowsVersion(tt.major, tt.minor, tt.build)
		if (err == nil) != tt.ok {
			t.Errorf("checkWindowsVersion(%d, %d, %d) = %v, want ok=%t", tt.major, tt.minor, tt.build, err, tt.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "26100") {
			t.Errorf("the refusal does not name the build it needs: %v", err)
		}
	}
}

func TestCheckContainersFeature(t *testing.T) {
	if err := checkContainersFeature("Installed\r\n", nil); err != nil {
		t.Errorf("an installed feature is refused: %v", err)
	}
	for _, state := range []string{"Available", "Removed", "UninstallPending"} {
		err := checkContainersFeature(state+"\r\n", nil)
		if err == nil || !strings.Contains(err.Error(), "Install-WindowsFeature -Name Containers") || !strings.Contains(err.Error(), "reboot") {
			t.Errorf("state %s: the refusal does not say how to install the feature: %v", state, err)
		}
	}
	if err := checkContainersFeature("InstallPending\r\n", nil); err == nil || !strings.Contains(err.Error(), "reboot") ||
		strings.Contains(err.Error(), "Install-WindowsFeature") {
		t.Errorf("a pending install must ask only for a reboot: %v", err)
	}
	for _, out := range []string{"", "something else"} {
		if err := checkContainersFeature(out, nil); err == nil {
			t.Errorf("an unreadable state %q is accepted", out)
		}
	}
	failed := errors.New("exit status 1")
	if err := checkContainersFeature("Installed", failed); !errors.Is(err, failed) {
		t.Errorf("a failed query is accepted or loses its error: %v", err)
	}
}

func TestWindowsFirewallRules(t *testing.T) {
	rules := windowsFirewallRules()
	var got [][]string
	for _, r := range rules {
		if !strings.HasPrefix(r.Name, FirewallRulePrefix) {
			t.Errorf("rule %q does not carry the %q prefix uninstall finds it by", r.Name, FirewallRulePrefix)
		}
		for _, a := range append(r.addArgs(), r.deleteArgs()...) {
			if strings.ContainsAny(a, " \t\"") {
				t.Errorf("rule %s: netsh argument %q needs quoting, which netsh reads differently from other programs", r.Name, a)
			}
		}
		if want := []string{"advfirewall", "firewall", "delete", "rule", "name=" + r.Name}; !slices.Equal(r.deleteArgs(), want) {
			t.Errorf("rule %s: delete args = %v, want %v", r.Name, r.deleteArgs(), want)
		}
		got = append(got, r.addArgs())
	}
	want := [][]string{
		{"advfirewall", "firewall", "add", "rule", "name=stratum-kubelet", "dir=in", "action=allow", "protocol=TCP", "localport=10250"},
		{"advfirewall", "firewall", "add", "rule", "name=stratum-nodeports-tcp", "dir=in", "action=allow", "protocol=TCP", "localport=30000-32767"},
		{"advfirewall", "firewall", "add", "rule", "name=stratum-nodeports-udp", "dir=in", "action=allow", "protocol=UDP", "localport=30000-32767"},
	}
	if len(got) != len(want) {
		t.Fatalf("%d rules, want %d", len(got), len(want))
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("rule %d: add args = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestServiceCommandLine(t *testing.T) {
	for _, tt := range []struct {
		argv []string
		want string
	}{
		{[]string{`C:\stratum\stratum.exe`, "up", "--worker"}, `C:\stratum\stratum.exe up --worker`},
		{[]string{`C:\Program Files\stratum\stratum.exe`, "up", "--worker"}, `"C:\Program Files\stratum\stratum.exe" up --worker`},
		{[]string{`\\server\share\stratum.exe`, "up", "--worker"}, `\\server\share\stratum.exe up --worker`},
	} {
		got, err := serviceCommandLine(tt.argv)
		if err != nil || got != tt.want {
			t.Errorf("serviceCommandLine(%q) = %q, %v; want %q", tt.argv, got, err, tt.want)
		}
	}
	for _, argv := range [][]string{
		nil,
		{`C:\stratum\stratum.exe`},
		{"stratum.exe", "up", "--worker"},
		{`.\stratum.exe`, "up", "--worker"},
		{"/usr/local/bin/stratum", "up", "--worker"},
		{`C:\stratum\stratum.exe`, "up", "a\x00b"},
	} {
		if got, err := serviceCommandLine(argv); err == nil {
			t.Errorf("serviceCommandLine(%q) = %q, want a refusal", argv, got)
		}
	}
}

func TestEscapeWindowsArg(t *testing.T) {
	for in, want := range map[string]string{
		"":               `""`,
		"up":             "up",
		`C:\a\b.exe`:     `C:\a\b.exe`,
		`C:\a b\c.exe`:   `"C:\a b\c.exe"`,
		`C:\a b\`:        `"C:\a b\\"`,
		`say "hi"`:       `"say \"hi\""`,
		`a\"b`:           `a\\\"b`,
		"tab\tseparated": "\"tab\tseparated\"",
	} {
		if got := escapeWindowsArg(in); got != want {
			t.Errorf("escapeWindowsArg(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestDACLCurrent(t *testing.T) {
	want := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	for have, current := range map[string]bool{
		"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)":                         true,
		"D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)":                       true,
		"O:BAG:SYD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)":               true,
		"D:AI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)":                        false,
		"D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)": false,
		"D:PAI(A;OICI;FA;;;SY)":                                       false,
		"D:P":                                                         false,
		"":                                                            false,
	} {
		if got := daclCurrent(have, want); got != current {
			t.Errorf("daclCurrent(%q) = %t, want %t", have, got, current)
		}
	}
	if daclCurrent(publicDirSDDL, privateDirSDDL) || !daclCurrent(publicDirSDDL, publicDirSDDL) {
		t.Error("the public and private access lists do not tell themselves apart")
	}
}

func TestUnderDirComparesAsWindowsDoes(t *testing.T) {
	const pf = `C:\Program Files`
	for path, want := range map[string]bool{
		`C:\Program Files\stratum\stratum.exe`:         true,
		`c:\program files\stratum\stratum.exe`:         true,
		`C:/Program Files/stratum/stratum.exe`:         true,
		`C:\Program Files\..\wintests\stratum.exe`:     false,
		`C:\Program Files (x86)\stratum\stratum.exe`:   false,
		`C:\wintests\stratum.exe`:                      false,
		`C:\Program Files`:                             false,
		`C:\Program Files\stratum\..\..\x\stratum.exe`: false,
	} {
		if got := underDir(path, pf); got != want {
			t.Errorf("underDir(%q) = %t; want %t", path, got, want)
		}
	}
}
