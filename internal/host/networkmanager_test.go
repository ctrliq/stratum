package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata/networkmanager holds real `NetworkManager --print-config` output from Rocky 9 and 10.
func nmFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "networkmanager", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type nmHost struct {
	state        string
	stateRC      int
	stateErr     string
	cfg          string
	cfgRC        int
	cfgErr       string
	defaultIface string
	defaultErr   error
	block        chan struct{}
	gotDevice    string
}

// newNMHost warns: NetworkManager runs, a connection is active, and the config is Rocky 9 stock.
func newNMHost(t *testing.T) *nmHost {
	t.Helper()
	return &nmHost{state: "100 (connected)", cfg: nmFixture(t, "rocky9-stock.txt"), defaultIface: "eth0"}
}

func (h *nmHost) run(bin string, args ...string) (string, string, int) {
	if h.block != nil {
		<-h.block
	}
	switch cmd := bin + " " + strings.Join(args, " "); {
	case strings.HasPrefix(cmd, "nmcli -g GENERAL.STATE device show "):
		h.gotDevice = args[len(args)-1]
		return h.state, h.stateErr, h.stateRC
	case cmd == "NetworkManager --print-config":
		return h.cfg, h.cfgErr, h.cfgRC
	}
	panic("unexpected command: " + bin + " " + strings.Join(args, " "))
}

func (h *nmHost) line(iface string) string {
	return networkManagerCarrierLine(h.run, func() (string, error) { return h.defaultIface, h.defaultErr }, iface)
}

func nmWarning(iface string) string {
	return "  WARN: NetworkManager: " + iface + " loses its address when its link goes down and comes back while it holds the VIP; give it ignore-carrier (see \"NetworkManager\" in the Stratum installation docs)"
}

func TestNetworkManagerCarrierWarnsWithoutIgnoreCarrier(t *testing.T) {
	h := newNMHost(t)
	if got := h.line("eth1"); got != nmWarning("eth1") {
		t.Fatalf("got %q, want %q", got, nmWarning("eth1"))
	}
	if h.gotDevice != "eth1" {
		t.Fatalf("asked about device %q, want eth1", h.gotDevice)
	}
	h.cfg = nmFixture(t, "rocky9-server.txt")
	if got := h.line("eth1"); got != "" {
		t.Fatalf("with [main] ignore-carrier=*: got %q, want no line", got)
	}
}

func TestNetworkManagerCarrierDefaultRouteInterface(t *testing.T) {
	h := newNMHost(t)
	if got := h.line(""); got != nmWarning("eth0") {
		t.Fatalf("got %q, want %q", got, nmWarning("eth0"))
	}
	if h.gotDevice != "eth0" {
		t.Fatalf("asked about device %q, want the default-route interface eth0", h.gotDevice)
	}
	h.defaultErr = errors.New("no default route")
	want := "  WARN: NetworkManager: did not check the VIP interface: find the default-route interface: no default route"
	if got := h.line(""); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Each case changes one thing on a host that warns, so a check that never warns fails too.
func TestNetworkManagerCarrierSilent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *nmHost)
	}{
		{"nmcli not installed", func(h *nmHost) { h.state, h.stateErr, h.stateRC = "", "exec: not found", exitNotInstalled }},
		{"NetworkManager not running", func(h *nmHost) {
			h.state, h.stateErr, h.stateRC = "", "Error: NetworkManager is not running.", nmcliNotRunning
		}},
		{"interface unmanaged", func(h *nmHost) { h.state = "10 (unmanaged)" }},
		{"interface disconnected", func(h *nmHost) { h.state = "30 (disconnected)" }},
		{"interface configured outside NetworkManager", func(h *nmHost) { h.state = "100 (connected (externally))" }},
		{"ignore-carrier set", func(h *nmHost) { h.cfg = nmFixture(t, "rocky9-server.txt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNMHost(t)
			if got := h.line("eth1"); got != nmWarning("eth1") {
				t.Fatalf("before the change: got %q, want the warning", got)
			}
			tc.setup(h)
			if got := h.line("eth1"); got != "" {
				t.Fatalf("got %q, want no line", got)
			}
		})
	}
}

func TestNetworkManagerCarrierNotChecked(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(h *nmHost)
	}{
		{"nmcli refused", "nmcli device show eth1: Error: Not authorized. (exit 1)", func(h *nmHost) {
			h.state, h.stateErr, h.stateRC = "", "Error: Not authorized.", 1
		}},
		{"NetworkManager binary missing", `NetworkManager --print-config: exec: "NetworkManager": executable file not found in $PATH`, func(h *nmHost) {
			h.cfg, h.cfgErr, h.cfgRC = "", `exec: "NetworkManager": executable file not found in $PATH`, exitNotInstalled
		}},
		{"unknown interface", "nmcli device show eth1: Error: Device 'eth1' not found. (exit 10)", func(h *nmHost) {
			h.state, h.stateErr, h.stateRC = "", "Error: Device 'eth1' not found.", 10
		}},
		{"configuration unreadable", "NetworkManager --print-config failed (exit 1)", func(h *nmHost) { h.cfgRC = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNMHost(t)
			tc.setup(h)
			want := "  WARN: NetworkManager: did not check the VIP interface: " + tc.want
			if got := h.line("eth1"); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestWarnNetworkManagerCarrierPrintsTheLine(t *testing.T) {
	h := newNMHost(t)
	oldRun, oldIface := runNetworkManager, defaultRouteInterface
	runNetworkManager, defaultRouteInterface = h.run, func() (string, error) { return "eth0", nil }
	t.Cleanup(func() { runNetworkManager, defaultRouteInterface = oldRun, oldIface })
	if out := quiet(t, func() { WarnNetworkManagerCarrier("eth1") }); out != nmWarning("eth1")+"\n" {
		t.Fatalf("output %q, want the warning", out)
	}
	h.cfg = nmFixture(t, "rocky9-server.txt")
	if out := quiet(t, func() { WarnNetworkManagerCarrier("eth1") }); out != "" {
		t.Fatalf("output %q, want none", out)
	}
}

func TestWarnNetworkManagerCarrierGivesUpOnAHungNetworkManager(t *testing.T) {
	h := newNMHost(t)
	h.block = make(chan struct{})
	t.Cleanup(func() { close(h.block) })
	oldRun := runNetworkManager
	runNetworkManager = h.run
	t.Cleanup(func() { runNetworkManager = oldRun })
	old := nodePortCheckWait
	nodePortCheckWait = 50 * time.Millisecond
	t.Cleanup(func() { nodePortCheckWait = old })
	start := time.Now()
	out := quiet(t, func() { WarnNetworkManagerCarrier("eth1") })
	if want := "  WARN: NetworkManager: did not check the VIP interface: NetworkManager did not answer within 50ms\n"; out != want {
		t.Fatalf("output %q, want %q", out, want)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("returned after %s", d)
	}
}

func TestRunNetworkManagerSeparatesStderr(t *testing.T) {
	out, stderr, code := runNetworkManager("sh", "-c", "echo running; echo 'Warning: nmcli and NetworkManager versions do not match' >&2; exit 3")
	if out != "running" || stderr != "Warning: nmcli and NetworkManager versions do not match" || code != 3 {
		t.Fatalf("got (%q, %q, %d)", out, stderr, code)
	}
	if _, _, code := runNetworkManager("stratum-no-such-tool"); code != exitNotInstalled {
		t.Fatalf("missing binary: exit %d, want %d", code, exitNotInstalled)
	}
}

func TestDefaultRouteInterface(t *testing.T) {
	const header = "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n"
	for _, tc := range []struct {
		name, table, want string
	}{
		{"Rocky 10 node", nmFixture(t, "rocky10-proc-net-route.txt"), "enp0s4"},
		// A more specific route toward 8.8.8.8 must not stand in for the default route.
		{"specific route through another interface", header +
			"eth1\t00000808\t0101A8C0\t0003\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
			"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n", "eth0"},
		{"lowest metric wins", header +
			"eth1\t00000000\t0101A8C0\t0003\t0\t0\t200\t00000000\t0\t0\t0\n" +
			"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n", "eth0"},
		{"route that is not up", header +
			"eth1\t00000000\t0101A8C0\t0002\t0\t0\t0\t00000000\t0\t0\t0\n" +
			"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n", "eth0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := defaultRouteIn(tc.table); err != nil || got != tc.want {
				t.Fatalf("defaultRouteIn() = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	if _, err := defaultRouteIn(header + "eth0\t0000000A\t00000000\t0001\t0\t0\t0\t000000FF\t0\t0\t0\n"); err == nil {
		t.Fatal("no default route: got no error")
	}
	v6 := nmFixture(t, "rocky10-proc-net-ipv6-route.txt")
	if got, err := defaultRoute6In(v6); err != nil || got != "enp0s4" {
		t.Fatalf("defaultRoute6In(Rocky 10) = %q, %v, want enp0s4", got, err)
	}
	// The kernel's unreachable default on lo is not a route out.
	if got, err := defaultRoute6In(strings.Join(strings.Split(v6, "\n")[5:], "\n")); err == nil {
		t.Fatalf("only the unreachable default: got %q, want an error", got)
	}

	oldV4, oldV6 := procNetRoute, procNetIPv6Route
	t.Cleanup(func() { procNetRoute, procNetIPv6Route = oldV4, oldV6 })
	dir := t.TempDir()
	noV4 := filepath.Join(dir, "route")
	if err := os.WriteFile(noV4, []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	procNetIPv6Route = filepath.Join(dir, "ipv6_route")
	if err := os.WriteFile(procNetIPv6Route, []byte("00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000002 00000064 00000005 00000000 00000003 eth9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ v4, want string }{
		{filepath.Join("testdata", "networkmanager", "rocky10-proc-net-route.txt"), "enp0s4"},
		{noV4, "eth9"},
	} {
		procNetRoute = tc.v4
		if got, err := defaultRouteInterface(); err != nil || got != tc.want {
			t.Fatalf("defaultRouteInterface() with %s = %q, %v, want %q", filepath.Base(tc.v4), got, err, tc.want)
		}
	}
}

func TestIgnoresCarrier(t *testing.T) {
	section := func(name string, lines ...string) string {
		return "[" + name + "]\n" + strings.Join(lines, "\n") + "\n\n"
	}
	for _, tc := range []struct {
		name, cfg, iface string
		want             bool
	}{
		{"Rocky 9 stock", nmFixture(t, "rocky9-stock.txt"), "eth1", false},
		{"Rocky 9 server package", nmFixture(t, "rocky9-server.txt"), "eth1", true},
		// On a Rocky 9 VM, eth0 lost its address on a link bounce with this config.
		{"earlier no beats later yes and [main]", nmFixture(t, "rocky9-server-conflict.txt"), "eth0", false},
		{"Rocky 10 stock", nmFixture(t, "rocky10-stock.txt"), "enp0s5", false},
		{"Rocky 10 with the docs drop-in", nmFixture(t, "rocky10-vip-dropin.txt"), "enp0s5", true},
		{"drop-in names another interface", nmFixture(t, "rocky10-vip-dropin.txt"), "enp0s4", false},
		{"booleans ignore case", section("device-v", "match-device=interface-name:eth1", "ignore-carrier=YES"), "eth1", true},
		{"off", section("device-v", "match-device=interface-name:eth1", "ignore-carrier=Off"), "eth1", false},
		{"1", section("device-v", "match-device=interface-name:eth1", "ignore-carrier=1"), "eth1", true},
		{"no match-device matches every device", section("device-v", "ignore-carrier=true"), "eth1", true},
		{"glob", section("device-v", "match-device=interface-name:eth*", "ignore-carrier=yes"), "eth1", true},
		{"question-mark glob", section("device-v", "match-device=interface-name:~et?1", "ignore-carrier=yes"), "eth1", true},
		{"literal name is not a glob", section("device-v", "match-device=interface-name:=eth*", "ignore-carrier=yes"), "eth1", false},
		{"bare name", section("device-v", "match-device=eth1", "ignore-carrier=yes"), "eth1", true},
		{"list with semicolons", section("device-v", "match-device=interface-name:eth0;interface-name:eth1", "ignore-carrier=yes"), "eth1", true},
		{"excluded", section("device-v", "match-device=*,except:interface-name:eth1", "ignore-carrier=yes"), "eth1", false},
		{"only except matches the rest", section("device-v", "match-device=except:interface-name:eth0", "ignore-carrier=yes"), "eth1", true},
		{"only except excludes it", section("device-v", "match-device=except:interface-name:eth1", "ignore-carrier=yes"), "eth1", false},
		{"MAC match is not read", section("device-v", "match-device=mac:52:54:00:12:34:56", "ignore-carrier=yes"), "eth1", true},
		{"& element is not read", section("device-v", "match-device=&interface-name:eth1", "ignore-carrier=yes"), "eth1", true},
		{"escaped comma is not read", section("device-v", `match-device=interface-name:a\,b`, "ignore-carrier=yes"), "a,b", true},
		{"escaped comma in [main] is not read", section("main", `ignore-carrier=a\,b`), "a,b", true},
		{"escaped comma in an exact name is not read", section("device-v", `match-device=interface-name:=a\,b`, "ignore-carrier=yes"), "a,b", true},
		{"unread match in a section without ignore-carrier",
			section("device-mlx", "match-device=driver:mlx5_core", "managed=0") + nmFixture(t, "rocky9-stock.txt"), "eth1", false},
		{"stop-match ends the search",
			section("device-a", "match-device=interface-name:eth1", "stop-match=yes") + section("device-b", "ignore-carrier=yes"), "eth1", false},
		{"without stop-match the next section decides",
			section("device-a", "match-device=interface-name:eth1") + section("device-b", "ignore-carrier=yes"), "eth1", true},
		{"plain [device] is the lowest priority",
			section("device", "ignore-carrier=yes") + section("device-a", "match-device=interface-name:eth1", "ignore-carrier=no"), "eth1", false},
		{"plain [device] applies when nothing else matches",
			section("device", "ignore-carrier=yes") + section("device-a", "match-device=interface-name:eth0", "ignore-carrier=no"), "eth1", true},
		// Each of the next three was checked with a link bounce on a Rocky 9 VM.
		{"stop-match also blocks [main]",
			section("main", "ignore-carrier=*") + section("device-a", "match-device=interface-name:eth1", "stop-match=yes"), "eth1", false},
		{"[device.name] sections count",
			section("main", "ignore-carrier=*") + section("device.vip", "match-device=interface-name:eth1", "ignore-carrier=no"), "eth1", false},
		{"bare names are literal", section("main", "ignore-carrier=eth*"), "eth1", false},
		{"[device.name] section sets it", section("device.vip", "match-device=interface-name:eth1", "ignore-carrier=yes"), "eth1", true},
		{"[main] list names it", section("main", "ignore-carrier=eth1"), "eth1", true},
		{"[main] list names another", section("main", "ignore-carrier=eth0"), "eth1", false},
		{"empty", "", "eth1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ignoresCarrier(tc.cfg, tc.iface); got != tc.want {
				t.Fatalf("ignoresCarrier(%s) = %v, want %v", tc.iface, got, tc.want)
			}
		})
	}
}
