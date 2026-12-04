package host

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixtures under testdata/firewalld are firewall-cmd output captured on
// Rocky Linux 9 (firewalld 1.3) and Rocky Linux 10 (firewalld 2.4) with
// 10.0.2.15/24 on the node's interface: "default" is the stock
// configuration, "tested" adds the installation docs' tested configuration,
// and "odd" adds, on top of that, rich rules, an ipset, a MAC source, a /32
// source, a zone priority (2.4 only), icmp-blocks and protocols.

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "firewalld", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// portsHost answers the firewall-cmd calls the port check makes from fixed
// output, and stands in for the node's interface.
type portsHost struct {
	t        *testing.T
	state    string
	stateRC  int
	zones    string
	zonesRC  int
	def      string
	policies string
	services map[string]string
	// badService is a service --info-service refuses.
	badService string
	iface      string
	prefix     netip.Prefix
	// others are the addressed interfaces that do not hold the node IP.
	others    []string
	othersErr error
	// addrs are the addresses of an interface in others, 198.51.100.1 unless given.
	addrs map[string][]string
	// extra are further up interfaces, such as lo.
	extra []localInterface
	block chan struct{}
}

func newPortsHost(t *testing.T, zones string) *portsHost {
	t.Helper()
	return &portsHost{
		t: t, state: "running", zones: zones, def: "public",
		policies: fixture(t, "rocky9-policies.txt"),
		services: map[string]string{
			"ssh":                fixture(t, "service-ssh.txt"),
			"cockpit":            fixture(t, "service-cockpit.txt"),
			"dhcpv6-client":      fixture(t, "service-dhcpv6-client.txt"),
			"kube-apiserver":     fixture(t, "service-kube-apiserver.txt"),
			"kube-control-plane": fixture(t, "service-kube-control-plane.txt"),
			"etcd-client":        fixture(t, "service-etcd-client.txt"),
			"etcd-server":        fixture(t, "service-etcd-server.txt"),
		},
		iface: "eth0", prefix: netip.MustParsePrefix("10.0.2.0/24"),
	}
}

func (h *portsHost) run(bin string, args ...string) (string, int) {
	if h.block != nil {
		<-h.block
	}
	if bin != "firewall-cmd" || len(args) != 1 {
		return "unexpected call", 99
	}
	switch a := args[0]; {
	case a == "--state":
		return h.state, h.stateRC
	case a == "--list-all-zones":
		return h.zones, h.zonesRC
	case a == "--get-default-zone":
		return h.def, 0
	case a == "--list-all-policies":
		return h.policies, 0
	case strings.HasPrefix(a, "--info-service="):
		name := strings.TrimPrefix(a, "--info-service=")
		if name == h.badService {
			return "Error: INVALID_SERVICE: " + name, 101
		}
		if s, ok := h.services[name]; ok {
			return s, 0
		}
		// The other stock services (mdns, samba-client, dhcp, dns) open
		// nothing the check looks for.
		return name + "\n  ports: 9/udp\n  protocols: \n  source-ports: \n  modules: \n  destination: \n  includes: \n  helpers: \n", 0
	}
	return "unexpected call", 99
}

func (h *portsHost) where(ip netip.Addr) (string, netip.Prefix, error) {
	if !h.prefix.Contains(ip) {
		return "", netip.Prefix{}, fmt.Errorf("no interface holds %s", ip)
	}
	return h.iface, h.prefix, nil
}

func (h *portsHost) check(role NodePortRole, podCIDR string) string {
	return checkNodePorts(h.run, h.where, "10.0.2.15", podCIDR, role)
}

func (h *portsHost) interfaces() ([]localInterface, error) {
	out := []localInterface{{name: h.iface, addrs: []netip.Addr{netip.MustParseAddr("10.0.2.15")}}}
	for _, name := range h.others {
		l := localInterface{name: name}
		addrs, ok := h.addrs[name]
		if !ok {
			addrs = []string{"198.51.100.1"}
		}
		for _, a := range addrs {
			l.addrs = append(l.addrs, netip.MustParseAddr(a))
		}
		out = append(out, l)
	}
	return append(out, h.extra...), h.othersErr
}

// lines is what a start prints: the closed-ports line, then the API exposure line.
func (h *portsHost) lines(role NodePortRole, podCIDR string) []string {
	return nodePortLines(h.run, h.where, h.interfaces, "10.0.2.15", podCIDR, role)
}

// install makes h the host WarnClosedNodePorts sees.
func (h *portsHost) install() {
	oldRun, oldWhere, oldIfaces := runFirewall, nodeIPInterface, localInterfaces
	runFirewall, nodeIPInterface, localInterfaces = h.run, h.where, h.interfaces
	h.t.Cleanup(func() { runFirewall, nodeIPInterface, localInterfaces = oldRun, oldWhere, oldIfaces })
}

func TestWarnClosedNodePortsStockZoneNamesEveryPort(t *testing.T) {
	for _, tc := range []struct{ fixture, iface string }{
		{"rocky9-zones-default.txt", "eth0"},
		{"rocky10-zones-default.txt", "enp0s4"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			h := newPortsHost(t, fixture(t, tc.fixture))
			h.iface = tc.iface
			h.install()
			out := quiet(t, func() { WarnClosedNodePorts("10.0.2.15", "10.245.0.0/16", ControlPlanePorts) })
			want := `  WARN: firewalld: zone "public" does not admit 6443/tcp, 10250/tcp, 2379-2380/tcp, 9448/tcp, 8472/udp, 4240/tcp; pod range 10.245.0.0/16 from other nodes; ` +
				`other nodes and their pods cannot reach this node on them. Open them as "Ports between nodes" in the Stratum installation docs describes` + "\n"
			if out != want {
				t.Fatalf("output:\n%q\nwant:\n%q", out, want)
			}
		})
	}
}

func TestWarnClosedNodePortsWorkerSet(t *testing.T) {
	h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
	got := h.check(WorkerPorts, "")
	if !strings.Contains(got, "does not admit 10250/tcp, 8472/udp, 4240/tcp from other nodes") {
		t.Fatalf("worker line: %q", got)
	}
	if strings.Contains(got, "6443") || strings.Contains(got, "pod range") {
		t.Fatalf("worker line names a control-plane port or an unknown pod range: %q", got)
	}
}

func TestWarnClosedNodePortsSilent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *portsHost)
	}{
		{"tested config, firewalld 1.3", func(h *portsHost) { h.zones = fixture(t, "rocky9-zones-tested.txt") }},
		{"tested config, firewalld 2.4", func(h *portsHost) {
			h.zones, h.iface = fixture(t, "rocky10-zones-tested.txt"), "enp0s4"
		}},
		{"firewall-cmd missing", func(h *portsHost) {
			h.state, h.stateRC = `exec: "firewall-cmd": executable file not found in $PATH`, exitNotInstalled
		}},
		{"firewalld stopped", func(h *portsHost) { h.state, h.stateRC = "not running", exitNotRunning }},
		{"state unreadable", func(h *portsHost) { h.state, h.stateRC = "Authorization failed.", 1 }},
		{"interface zone accepts everything", func(h *portsHost) {
			h.zones = zoneText("public", "ACCEPT", "eth0", "", "", "", "")
		}},
		{"ports, a range, a service and a protocol", func(h *portsHost) {
			h.zones = zoneText("public", "default", "eth0", "10.245.0.0/16", "kube-apiserver", "10250/tcp 2379/tcp 2380/tcp 9440-9450/tcp 4240/tcp", "udp")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
			tc.setup(h)
			if strings.Contains(tc.name, "service") {
				h.zones += "\n" + zoneText("trusted", "ACCEPT", "", "10.245.0.0/16", "", "", "")
			}
			if got := h.check(ControlPlanePorts, "10.245.0.0/16"); got != "" {
				t.Fatalf("want silence, got %q", got)
			}
		})
	}
}

// zoneText renders one zone block as firewall-cmd 1.3 prints it.
func zoneText(name, target, ifaces, sources, services, ports, protos string) string {
	return fmt.Sprintf(`%s (active)
  target: %s
  icmp-block-inversion: no
  interfaces: %s
  sources: %s
  services: %s
  ports: %s
  protocols: %s
  forward: yes
  masquerade: no
  forward-ports:
  source-ports:
  icmp-blocks:
  rich rules:
`, name, target, ifaces, sources, services, ports, protos)
}

func TestWarnClosedNodePortsNotChecked(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(h *portsHost)
	}{
		{"list-all-zones fails", "firewall-cmd --list-all-zones: Authorization failed. (exit 11)", func(h *portsHost) {
			h.zones, h.zonesRC = "Authorization failed.", 11
		}},
		{"required line missing", `zone "block" has no "ports" line`, func(h *portsHost) {
			h.zones = strings.Replace(h.zones, "  ports: \n", "", 1)
		}},
		{"service unreadable", "firewall-cmd --info-service=cockpit: Error: INVALID_SERVICE: cockpit (exit 101)", func(h *portsHost) {
			h.badService = "cockpit"
		}},
		{"node IP on no interface", "no interface holds 10.0.2.15", func(h *portsHost) {
			h.prefix = netip.MustParsePrefix("192.0.2.0/24")
		}},
		{"no output", "printed no zone", func(h *portsHost) { h.zones = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
			tc.setup(h)
			got := h.check(ControlPlanePorts, "10.245.0.0/16")
			if !strings.HasPrefix(got, "  WARN: firewalld: did not check the ports between nodes: ") || !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want a not-checked line with %q", got, tc.want)
			}
		})
	}
}

func TestWarnClosedNodePortsGivesUpOnAHungFirewalld(t *testing.T) {
	h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
	h.block = make(chan struct{})
	h.install()
	t.Cleanup(func() { close(h.block) })
	old := nodePortCheckWait
	nodePortCheckWait = 50 * time.Millisecond
	t.Cleanup(func() { nodePortCheckWait = old })
	start := time.Now()
	out := quiet(t, func() { WarnClosedNodePorts("10.0.2.15", "", ControlPlanePorts) })
	if want := "  WARN: firewalld: did not check the ports between nodes: firewall-cmd did not answer within 50ms\n"; out != want {
		t.Fatalf("output %q, want %q", out, want)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("returned after %s", d)
	}
}

func TestWarnClosedNodePortsMay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *portsHost)
	}{
		{"rich rule on the interface zone (firewalld 2.4, odd)", func(h *portsHost) {
			// The odd fixture also has the tested zone, so close it again.
			h.zones = strings.Replace(fixture(t, "rocky10-zones-odd.txt"), "  sources: 10.0.2.0/24\n", "  sources: 198.51.100.0/24\n", 1)
			h.iface = "enp0s4"
		}},
		{"ipset source", func(h *portsHost) {
			h.zones += "\n" + zoneText("internal", "default", "", "ipset:peers", "ssh", "", "")
		}},
		{"MAC source", func(h *portsHost) {
			h.zones += "\n" + zoneText("work", "default", "", "52:54:00:00:00:01", "ssh", "", "")
		}},
		{"pod range in a zone that does not accept everything", func(h *portsHost) {
			h.zones += "\n" + zoneText("pods", "default", "", "10.245.0.0/16", "", "", "")
		}},
		{"active policy rejects into the host", func(h *portsHost) {
			h.policies += "\nlockdown (active)\n  priority: -1\n  target: REJECT\n  ingress-zones: public\n  egress-zones: HOST\n  rich rules: \n"
		}},
		{"active policy accepts into the host", func(h *portsHost) {
			h.policies += "\nopen (active)\n  priority: -1\n  target: ACCEPT\n  ingress-zones: public\n  egress-zones: HOST\n  rich rules: \n"
		}},
		{"active policy opens a port into the host", func(h *portsHost) {
			h.policies += "\nopen (active)\n  priority: -1\n  target: CONTINUE\n  ingress-zones: public\n  egress-zones: HOST\n  services: \n  ports: 10250/tcp\n  protocols: \n  rich rules: \n"
		}},
		{"active policy accepts ICMP echo into the host", func(h *portsHost) {
			h.policies += "\nping (active)\n  priority: -1\n  target: CONTINUE\n  ingress-zones: public\n  egress-zones: HOST\n  rich rules: \n\trule family=\"ipv4\" icmp-type name=\"echo-request\" accept\n"
		}},
		{"active policy has an accept rich rule for a port", func(h *portsHost) {
			h.policies += "\nopen (active)\n  priority: -1\n  target: CONTINUE\n  ingress-zones: ANY\n  egress-zones: HOST\n  rich rules: \n\trule family=\"ipv4\" port port=\"10250\" protocol=\"tcp\" accept\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
			tc.setup(h)
			got := h.check(ControlPlanePorts, "10.245.0.0/16")
			if !strings.Contains(got, " may not admit ") || !strings.Contains(got, "are not checked") {
				t.Fatalf("want a may-not-admit line, got %q", got)
			}
		})
	}
}

func TestWarnClosedNodePortsBuiltinPoliciesDoNotMakeItUnsure(t *testing.T) {
	for _, p := range []string{"rocky9-policies.txt", "rocky10-policies.txt"} {
		h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt"))
		h.policies = fixture(t, p)
		if got := h.check(WorkerPorts, ""); !strings.Contains(got, " does not admit ") {
			t.Fatalf("%s: got %q", p, got)
		}
	}
}

func TestWarnClosedNodePortsODDFixtureAdmitsThroughTheTestedZone(t *testing.T) {
	// firewalld 1.3 odd: the tested zone holds every port, so nothing is missing
	// even with ipset, MAC and rich rules around it.
	h := newPortsHost(t, fixture(t, "rocky9-zones-odd.txt"))
	if got := h.check(ControlPlanePorts, "10.245.0.0/16"); got != "" {
		t.Fatalf("want silence, got %q", got)
	}
}

func TestICMPEchoByTarget(t *testing.T) {
	ip := netip.MustParseAddr("10.0.2.15")
	noService := func(string) (*firewalldService, error) { return &firewalldService{}, nil }
	for _, tc := range []struct {
		name string
		z    zoneBlock
		want bool
	}{
		{"default target", zoneBlock{target: "default"}, true},
		{"ACCEPT", zoneBlock{target: "ACCEPT"}, true},
		{"DROP", zoneBlock{target: "DROP"}, false},
		{"REJECT", zoneBlock{target: "%%REJECT%%"}, false},
		{"DROP with icmp protocol", zoneBlock{target: "DROP", protos: []string{"icmp"}}, true},
		{"echo-request blocked", zoneBlock{target: "default", icmpBlocks: []string{"echo-request"}}, false},
		{"inversion without echo-request", zoneBlock{target: "default", icmpInversion: true}, false},
		{"inversion with echo-request", zoneBlock{target: "default", icmpInversion: true, icmpBlocks: []string{"echo-request"}}, true},
		{"IPv6 node, DROP with ipv6-icmp protocol", zoneBlock{target: "DROP", protos: []string{"ipv6-icmp"}}, true},
		{"IPv6 node, DROP with icmp protocol", zoneBlock{target: "DROP", protos: []string{"icmp"}}, false},
	} {
		ip := ip
		if strings.HasPrefix(tc.name, "IPv6") {
			ip = netip.MustParseAddr("fd00::15")
		}
		got, err := zoneAdmits(tc.z, nodePort{proto: "icmp"}, ip, noService)
		if err != nil || got != tc.want {
			t.Errorf("%s: admits = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestWarnClosedNodePortsReadsForwardPorts(t *testing.T) {
	// firewall-cmd prints each forward port on its own tab-indented line.
	zones := fixture(t, "rocky10-zones-default.txt")
	withForward := strings.Replace(zones, "  forward-ports: \n", "  forward-ports: \n\tport=8080:proto=tcp:toport=80:toaddr=\n", 1)
	if withForward == zones {
		t.Fatal("fixture has no forward-ports line")
	}
	h := newPortsHost(t, withForward)
	h.iface = "enp0s4"
	want := `  WARN: firewalld: zone "public" does not admit 10250/tcp, 8472/udp, 4240/tcp from other nodes; ` +
		`other nodes and their pods cannot reach this node on them. Open them as "Ports between nodes" in the Stratum installation docs describes`
	if got := h.check(WorkerPorts, ""); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestWarnClosedNodePortsFollowsServiceIncludes(t *testing.T) {
	// kube-control-plane opens nothing itself; its includes open 6443, 2379 and 2380.
	h := newPortsHost(t, zoneText("public", "default", "eth0", "", "kube-control-plane", "10250/tcp 9448/tcp 4240/tcp", "udp"))
	want := `  WARN: firewalld: zone "public" does not admit pod range 10.245.0.0/16 from other nodes; ` +
		`other nodes and their pods cannot reach this node on them. Open them as "Ports between nodes" in the Stratum installation docs describes`
	if got := h.check(ControlPlanePorts, "10.245.0.0/16"); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

const allNodePortsOpen = "6443/tcp 10250/tcp 2379-2380/tcp 9448/tcp 4240/tcp"

func TestWarnClosedNodePortsWildcardInterfaceBinding(t *testing.T) {
	h := newPortsHost(t, zoneText("public", "default", "", "", "ssh", "", "")+"\n"+
		zoneText("lan", "default", "eth+", "", "", allNodePortsOpen, "udp"))
	if got := h.check(ControlPlanePorts, ""); got != "" {
		t.Fatalf("want silence, got %q", got)
	}
}

func TestCandidateZonesExactAndWildcardBindingIsUnsure(t *testing.T) {
	zones := []zoneBlock{
		{name: "public", target: "default", interfaces: []string{"eth0"}},
		{name: "lan", target: "default", interfaces: []string{"eth+"}},
	}
	cands, unsure := candidateZones(zones, "eth0", "public", netip.MustParsePrefix("10.0.2.0/24"))
	if len(cands) != 2 || !unsure {
		t.Fatalf("candidates %v, unsure %v", cands, unsure)
	}
}

func TestCandidateZonesTwoBindingsOnFirewalld2UsesTheZoneFirewalldApplies(t *testing.T) {
	zones := []zoneBlock{
		{name: "public", target: "default", priority: "0", interfaces: []string{"eth0"}},
		{name: "lan", target: "default", priority: "0", interfaces: []string{"eth+"}},
	}
	cands, unsure := candidateZones(zones, "eth0", "public", netip.MustParsePrefix("10.0.2.0/24"))
	if len(cands) != 1 || cands[0].name != "lan" || unsure {
		t.Fatalf("candidates %v, unsure %v", cands, unsure)
	}
}

// The orders below are the ones firewalld 2.3.0 and 2.4.3 gave their nftables dispatch rules, and
// firewalld 1.3.4 gave a different one for each order the two bindings were added in.
func TestZonesOfInterface(t *testing.T) {
	z := func(name, priority string, bindings ...string) zoneBlock {
		return zoneBlock{name: name, priority: priority, interfaces: bindings}
	}
	for _, tc := range []struct {
		name  string
		zones []zoneBlock
		iface string
		want  string
	}{
		{"no binding", []zoneBlock{z("public", "0", "eth0")}, "eth1", ""},
		{"one binding", []zoneBlock{z("public", "0", "eth0"), z("lan", "0", "eth1")}, "eth1", "lan"},
		{"the name that sorts first, not the longer prefix", []zoneBlock{z("trusted", "0", "lxc+"), z("work", "0", "lxcbr+")}, "lxcbr0", "trusted"},
		{"the name that sorts first, which has the longer prefix", []zoneBlock{z("trusted", "0", "lxc+"), z("public", "0", "lxcbr+")}, "lxcbr0", "public"},
		{"the name that sorts first, not the exact name", []zoneBlock{z("work", "0", "eth1"), z("lan", "0", "eth+")}, "eth1", "lan"},
		{"a lower ingress priority before the name", []zoneBlock{z("trusted", "0", "lxc+"), z("work", "-1", "lxcbr+")}, "lxcbr0", "work"},
		{"a higher ingress priority after the name", []zoneBlock{z("public", "10", "lxcbr+"), z("trusted", "0", "lxc+")}, "lxcbr0", "trusted"},
		{"before firewalld 2.0 the order is not known", []zoneBlock{z("trusted", "", "lxc+"), z("public", "", "lxcbr+")}, "lxcbr0", "trusted public"},
		{"a priority that is no number", []zoneBlock{z("trusted", "0", "lxc+"), z("public", "low", "lxcbr+")}, "lxcbr0", "trusted public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, zone := range zonesOfInterface(tc.zones, tc.iface) {
				got = append(got, zone.name)
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("zones %q, want %q", got, tc.want)
			}
		})
	}
}

func TestICMPEchoFromAServiceProtocol(t *testing.T) {
	lookup := func(string) (*firewalldService, error) { return &firewalldService{protos: []string{"icmp"}}, nil }
	z := zoneBlock{target: "DROP", services: []string{"ping"}}
	if ok, err := zoneAdmits(z, nodePort{proto: "icmp"}, netip.MustParseAddr("10.0.2.15"), lookup); !ok || err != nil {
		t.Fatalf("admits = %v, %v", ok, err)
	}
}

func TestWarnClosedNodePortsPodRangeInANonAcceptZone(t *testing.T) {
	h := newPortsHost(t, zoneText("public", "default", "eth0", "", "", allNodePortsOpen, "udp")+"\n"+
		zoneText("pods", "DROP", "", "10.245.0.0/16", "", "", ""))
	want := `  WARN: firewalld: zone "public" may not admit pod range 10.245.0.0/16 from other nodes; ` +
		`other nodes and their pods cannot reach this node on them. Rich rules, ipset or MAC sources, zone priorities or policies may change this, and are not checked. ` +
		`Open them as "Ports between nodes" in the Stratum installation docs describes`
	if got := h.check(ControlPlanePorts, "10.245.0.0/16"); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestWarnClosedNodePortsPolicyOnTheDefaultZoneCountsForThePodRange(t *testing.T) {
	h := newPortsHost(t, zoneText("public", "default", "", "", "ssh", "", "")+"\n"+
		zoneText("internal", "default", "eth0", "", "", allNodePortsOpen, "udp"))
	h.policies += "\nopen (active)\n  priority: -1\n  target: ACCEPT\n  ingress-zones: public\n  egress-zones: HOST\n  rich rules: \n"
	got := h.check(ControlPlanePorts, "10.245.0.0/16")
	if !strings.Contains(got, `zone "internal" may not admit pod range 10.245.0.0/16 from other nodes`) {
		t.Fatalf("got %q", got)
	}
}

func TestServiceIncludesStopOnACycle(t *testing.T) {
	svc := map[string]*firewalldService{
		"a": {includes: []string{"b"}},
		"b": {includes: []string{"a"}},
	}
	lookup := func(n string) (*firewalldService, error) { return svc[n], nil }
	var ports, protos []string
	if err := serviceOpens("a", netip.MustParseAddr("10.0.2.15"), lookup, map[string]bool{}, &ports, &protos); err != nil || len(ports)+len(protos) > 0 {
		t.Fatalf("ports %v, protos %v, err %v", ports, protos, err)
	}
}

func TestWarnClosedNodePortsNamesEveryZoneAndEachPodRange(t *testing.T) {
	h := newPortsHost(t, zoneText("public", "default", "eth0", "", "ssh", "", "")+"\n"+
		zoneText("peers", "default", "", "10.0.2.20/32", "", "10250/tcp", "")+"\n"+
		zoneText("trusted", "ACCEPT", "", "10.245.0.0/16", "", "", ""))
	want := `  WARN: firewalld: zone "public", "peers" do not admit 8472/udp, 4240/tcp; pod range fd00:10:245::/56 from other nodes; ` +
		`other nodes and their pods cannot reach this node on them. Open them as "Ports between nodes" in the Stratum installation docs describes`
	if got := h.check(WorkerPorts, "10.245.0.0/16,fd00:10:245::/56"); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestServiceDestinationLimitsAdmission(t *testing.T) {
	s, err := parseFirewalldService(fixture(t, "service-dhcpv6-client.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if s.reaches(netip.MustParseAddr("10.0.2.15")) {
		t.Fatal("an IPv6-only destination reached an IPv4 node IP")
	}
	s, err = parseFirewalldService(fixture(t, "service-kube-apiserver.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.reaches(netip.MustParseAddr("10.0.2.15")) || !portsCover(s.ports, s.protos, nodePort{"tcp", 6443, 6443}) {
		t.Fatalf("kube-apiserver service: %+v", s)
	}
}

func TestPortsCoverRangesAcrossEntries(t *testing.T) {
	p := nodePort{"tcp", 2379, 2380}
	for _, tc := range []struct {
		ports []string
		want  bool
	}{
		{[]string{"2379-2380/tcp"}, true},
		{[]string{"2379/tcp", "2380/tcp"}, true},
		{[]string{"2379/tcp"}, false},
		{[]string{"2379-2380/udp"}, false},
		{[]string{"2000-3000/tcp"}, true},
	} {
		if got := portsCover(tc.ports, nil, p); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.ports, got, tc.want)
		}
	}
}

func TestCandidateZonesNarrowSourceStillCounts(t *testing.T) {
	// A source narrower than the interface's network, here one peer, still
	// takes that peer's traffic: its zone is a candidate.
	zones := []zoneBlock{
		{name: "public", target: "default", interfaces: []string{"eth0"}},
		{name: "peers", target: "default", sources: []string{"10.0.2.20/32"}, ports: []string{"10250/tcp", "8472/udp", "4240/tcp"}},
	}
	cands, unsure := candidateZones(zones, "eth0", "public", netip.MustParsePrefix("10.0.2.0/24"))
	if len(cands) != 2 || unsure {
		t.Fatalf("candidates %v, unsure %v", cands, unsure)
	}
}

func TestCandidateZonesUnboundInterfaceUsesDefaultZone(t *testing.T) {
	zones := []zoneBlock{{name: "public", target: "default"}, {name: "home", target: "default"}}
	cands, _ := candidateZones(zones, "eth0", "home", netip.MustParsePrefix("10.0.2.0/24"))
	if len(cands) != 1 || cands[0].name != "home" {
		t.Fatalf("candidates %v", cands)
	}
}

// exposureHost is the tested configuration, which admits 6443 only from the
// node subnet, plus the given zones and a second interface, eth1.
func exposureHost(t *testing.T, extra ...string) *portsHost {
	t.Helper()
	h := newPortsHost(t, fixture(t, "rocky9-zones-tested.txt")+"\n"+strings.Join(extra, "\n"))
	h.others = []string{"eth1"}
	fakeSysClassNet(t)
	return h
}

// fakeSysClassNet stands in for /sys/class/net, with each name a bridge or
// physical NIC ("bridge" or "device") or, with no marker, a veth.
func fakeSysClassNet(t *testing.T, entries ...string) {
	t.Helper()
	old := sysClassNet
	sysClassNet = t.TempDir()
	t.Cleanup(func() { sysClassNet = old })
	for _, e := range entries {
		if err := os.MkdirAll(filepath.Join(sysClassNet, e), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

const exposureTail = ` If the cluster is not managed from there, close the port as "Limit who can reach the API server" in the Stratum installation docs describes`

func TestAPIExposureNamesAnInterfaceWithoutTheNodeIP(t *testing.T) {
	for _, tc := range []struct {
		name, zone string
		where      string
	}{
		{"a port", zoneText("dmz2", "default", "eth1", "", "", "6443/tcp", ""), `eth1 (zone "dmz2")`},
		{"a service", zoneText("dmz2", "default", "eth1", "", "kube-apiserver", "", ""), `eth1 (zone "dmz2")`},
		{"an included service", zoneText("dmz2", "default", "eth1", "", "kube-control-plane", "", ""), `eth1 (zone "dmz2")`},
		{"a zone that accepts everything", zoneText("open", "ACCEPT", "eth1", "", "", "", ""), `eth1 (zone "open")`},
		{"a wildcard binding", zoneText("dmz2", "default", "eth+", "", "", "6443/tcp", ""), `eth1 (zone "dmz2")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := exposureHost(t, tc.zone)
			if tc.name == "a wildcard binding" {
				// eth0 keeps its own zone, so only eth1 matches the wildcard alone.
				h.iface, h.others = "ens3", []string{"eth1"}
				h.zones = strings.Replace(h.zones, "  interfaces: eth0\n", "  interfaces: ens3\n", 1)
			}
			want := []string{`  WARN: firewalld: the API server port 6443/tcp is admitted from any address on ` + tc.where +
				`, which does not hold the node IP.` + exposureTail}
			if got := h.lines(ControlPlanePorts, "10.245.0.0/16"); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("lines:\n%q\nwant:\n%q", got, want)
			}
		})
	}
}

func TestAPIExposureUnboundInterfaceUsesTheDefaultZone(t *testing.T) {
	h := exposureHost(t)
	h.others = []string{"eth2", "eth1"}
	h.zones = strings.Replace(h.zones, "  services: cockpit dhcpv6-client ssh\n  ports: \n", "  services: cockpit dhcpv6-client ssh\n  ports: 6443/tcp\n", 1)
	got := h.lines(ControlPlanePorts, "10.245.0.0/16")
	want := `  WARN: firewalld: the API server port 6443/tcp is admitted from any address on eth1 (zone "public"), eth2 (zone "public"), none of which holds the node IP.` + exposureTail
	if len(got) != 1 || got[0] != want {
		t.Fatalf("lines:\n%q\nwant:\n%q", got, want)
	}
}

func TestAPIExposureSilent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *portsHost)
	}{
		{"second interface in a zone without the port", func(h *portsHost) {}},
		{"management network admitted by its source", func(h *portsHost) {
			h.zones += "\n" + zoneText("stratum-mgmt", "default", "", "192.0.2.0/24", "ssh", "6443/tcp", "")
		}},
		{"only the node IP's interface admits the port", func(h *portsHost) {
			h.zones = strings.Replace(h.zones, "  services: cockpit dhcpv6-client ssh\n  ports: \n", "  services: cockpit dhcpv6-client ssh\n  ports: 6443/tcp\n", 1)
			h.others = nil
		}},
		{"Cilium's own interfaces", func(h *portsHost) {
			h.zones = strings.Replace(h.zones, "  interfaces: \n  sources: 10.245.0.0/16\n", "  interfaces: lxc+ cilium_host\n  sources: 10.245.0.0/16\n", 1)
			h.others = []string{"cilium_host", "cilium_net", "lxc_health", "lxc1a2b3c"}
		}},
		{"firewalld stopped", func(h *portsHost) {
			h.zones += "\n" + zoneText("open", "ACCEPT", "eth1", "", "", "", "")
			h.state, h.stateRC = "not running", exitNotRunning
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := exposureHost(t)
			tc.setup(h)
			if got := h.lines(ControlPlanePorts, "10.245.0.0/16"); len(got) != 0 {
				t.Fatalf("want silence, got %q", got)
			}
		})
	}
}

func TestAPIExposureNotOnAWorker(t *testing.T) {
	h := exposureHost(t, zoneText("open", "ACCEPT", "eth1", "", "", "", ""))
	if got := h.lines(WorkerPorts, ""); len(got) != 0 {
		t.Fatalf("a worker has no API server; got %q", got)
	}
}

func TestAPIExposureMay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *portsHost)
	}{
		{"rich rule on the zone", func(h *portsHost) {
			h.zones = strings.TrimSuffix(h.zones, "\n") + "\n\trule family=\"ipv4\" source address=\"198.51.100.0/24\" reject\n"
		}},
		{"active policy rejects into the host", func(h *portsHost) {
			h.policies += "\nlockdown (active)\n  priority: -1\n  target: REJECT\n  ingress-zones: dmz2\n  egress-zones: HOST\n  rich rules: \n"
		}},
		{"an exact and a wildcard binding", func(h *portsHost) {
			h.zones += "\n" + zoneText("other", "default", "eth1+", "", "", "", "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := exposureHost(t, zoneText("dmz2", "default", "eth1", "", "", "6443/tcp", ""))
			tc.setup(h)
			got := h.lines(ControlPlanePorts, "10.245.0.0/16")
			if len(got) != 1 || !strings.Contains(got[0], `6443/tcp may be admitted from any address on eth1 (zone "dmz2")`) ||
				!strings.Contains(got[0], "Rich rules, zone priorities or policies may change this, and are not checked.") {
				t.Fatalf("want a may-be-admitted line, got %q", got)
			}
		})
	}
}

func TestAPIExposureNotChecked(t *testing.T) {
	h := exposureHost(t)
	h.othersErr = fmt.Errorf("netlink: permission denied")
	got := h.lines(ControlPlanePorts, "10.245.0.0/16")
	want := "  WARN: firewalld: did not check which interfaces admit the API server port: cannot list interfaces: netlink: permission denied"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("lines:\n%q\nwant:\n%q", got, want)
	}
}

func TestWarnClosedNodePortsPrintsBothLines(t *testing.T) {
	h := newPortsHost(t, fixture(t, "rocky9-zones-default.txt")+"\n"+zoneText("open", "ACCEPT", "eth1", "", "", "", ""))
	h.others = []string{"eth1"}
	h.install()
	out := quiet(t, func() { WarnClosedNodePorts("10.0.2.15", "10.245.0.0/16", ControlPlanePorts) })
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `zone "public" does not admit 6443/tcp`) ||
		!strings.Contains(lines[1], `6443/tcp is admitted from any address on eth1 (zone "open")`) {
		t.Fatalf("output:\n%s", out)
	}
}

func TestAPIExposureCountsIPv4LinkLocalButNotIPv6LinkLocalAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		addrs []string
		warn  bool
	}{
		{"IPv4 link-local only", []string{"169.254.10.1"}, true},
		{"IPv4 link-local beside IPv6 link-local", []string{"fe80::1", "169.254.10.1"}, true},
		{"global IPv6", []string{"fe80::1", "2001:db8::1"}, true},
		{"IPv6 link-local only", []string{"fe80::1"}, false},
		{"no address", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := exposureHost(t, zoneText("dmz2", "default", "eth1", "", "", "6443/tcp", ""))
			h.addrs = map[string][]string{"eth1": tc.addrs}
			got := h.lines(ControlPlanePorts, "10.245.0.0/16")
			if warned := len(got) == 1 && strings.Contains(got[0], `on eth1 (zone "dmz2")`); warned != tc.warn {
				t.Fatalf("warned=%v, want %v: %q", warned, tc.warn, got)
			}
		})
	}
}

func TestAPIExposureKeepsLXCNamedInterfacesThatAreNotCiliums(t *testing.T) {
	zones := []string{zoneText("open", "ACCEPT", "lxcnic0 lxcbr0 lxc1a2b3c", "", "", "", "")}
	others := []string{"lxc1a2b3c", "lxcbr0", "lxcnic0"}
	t.Run("a physical NIC and a bridge are reported, a veth is not", func(t *testing.T) {
		h := exposureHost(t, zones...)
		h.others = others
		fakeSysClassNet(t, "lxcnic0/device", "lxcbr0/bridge", "lxc1a2b3c")
		got := h.lines(ControlPlanePorts, "10.245.0.0/16")
		if len(got) != 1 || !strings.Contains(got[0], `on lxcbr0 (zone "open"), lxcnic0 (zone "open"), none of which`) {
			t.Fatalf("lines: %q", got)
		}
	})
	t.Run("nothing is excused when the interfaces cannot be classified", func(t *testing.T) {
		h := exposureHost(t, zones...)
		h.others = others
		old := sysClassNet
		sysClassNet = filepath.Join(t.TempDir(), "missing")
		t.Cleanup(func() { sysClassNet = old })
		got := h.lines(ControlPlanePorts, "10.245.0.0/16")
		if len(got) != 1 || !strings.Contains(got[0], `on lxc1a2b3c (zone "open"), lxcbr0 (zone "open"), lxcnic0 (zone "open"), none of which`) {
			t.Fatalf("lines: %q", got)
		}
	})
}

// lxcbr0 matches both bindings `stratum up` adds: lxc+ in trusted and lxcbr+ in the default zone.
func TestAPIExposureLXCBridgeUnderBothBindings(t *testing.T) {
	const pods, bridge = "  interfaces: \n  sources: 10.245.0.0/16\n", "  interfaces: lxc+\n  sources: 10.245.0.0/16\n"
	// firewalld2 is the tested configuration as firewalld 2.4 lists it, with lxcbr+ in zone.
	firewalld2 := func(t *testing.T, zone, priority string) *portsHost {
		h := newPortsHost(t, strings.Replace(fixture(t, "rocky10-zones-tested.txt"), pods, bridge, 1))
		h.iface, h.policies = "enp0s4", fixture(t, "rocky10-policies.txt")
		if zone == "public" {
			h.zones = strings.Replace(h.zones, "  interfaces: enp0s4\n", "  interfaces: enp0s4 lxcbr+\n", 1)
		} else {
			h.zones += "\n" + strings.Replace(zoneText(zone, "default", "lxcbr+", "", "ssh", "", ""),
				"  icmp-block-inversion", "  ingress-priority: "+priority+"\n  egress-priority: 0\n  icmp-block-inversion", 1)
			h.def = zone
		}
		return h
	}
	for _, tc := range []struct {
		name string
		host func(t *testing.T) *portsHost
		want string
	}{
		{"firewalld 2 applies the default zone, whose name sorts first", func(t *testing.T) *portsHost {
			return firewalld2(t, "public", "0")
		}, ""},
		{"firewalld 2 applies the default zone, which still opens the port", func(t *testing.T) *portsHost {
			h := firewalld2(t, "public", "0")
			h.zones = strings.Replace(h.zones, "  services: cockpit dhcpv6-client ssh\n  ports: \n", "  services: cockpit dhcpv6-client ssh\n  ports: 6443/tcp\n", 1)
			return h
		}, `6443/tcp is admitted from any address on lxcbr0 (zone "public"), which`},
		{"firewalld 2 applies trusted when the default zone's name sorts after it", func(t *testing.T) *portsHost {
			return firewalld2(t, "work", "0")
		}, `6443/tcp is admitted from any address on lxcbr0 (zone "trusted"), which`},
		{"firewalld 2 applies a zone of lower ingress priority whatever its name", func(t *testing.T) *portsHost {
			return firewalld2(t, "work", "-1")
		}, ""},
		{"before firewalld 2.0 either zone may apply", func(t *testing.T) *portsHost {
			h := exposureHost(t)
			h.zones = strings.Replace(h.zones, pods, bridge, 1)
			h.zones = strings.Replace(h.zones, "  interfaces: eth0\n", "  interfaces: eth0 lxcbr+\n", 1)
			return h
		}, `6443/tcp may be admitted from any address on lxcbr0 (zone "trusted"), which`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.host(t)
			h.others = []string{"lxcbr0", "lxc1a2b3c"}
			fakeSysClassNet(t, "lxcbr0/bridge", "lxc1a2b3c")
			got := h.lines(ControlPlanePorts, "10.245.0.0/16")
			switch {
			case tc.want == "" && len(got) != 0:
				t.Fatalf("want silence, got %q", got)
			case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)):
				t.Fatalf("lines %q, want one with %q", got, tc.want)
			}
		})
	}
}

func TestAPIExposureServiceDestinationOnAnyLocalAddress(t *testing.T) {
	service := func(dest string) string {
		return "api-on-one\n  ports: 6443/tcp\n  protocols: \n  source-ports: \n  modules: \n  destination: " + dest + "\n  includes: \n  helpers: \n"
	}
	for _, tc := range []struct {
		name, dest string
		setup      func(h *portsHost)
		warn       bool
	}{
		{"the interface's own address", "ipv4:198.51.100.1", func(h *portsHost) {}, true},
		{"a secondary address", "ipv4:198.51.100.7", func(h *portsHost) {
			h.addrs = map[string][]string{"eth1": {"198.51.100.1", "198.51.100.7"}}
		}, true},
		{"a VIP held on lo", "ipv4:192.0.2.10", func(h *portsHost) {
			h.extra = []localInterface{{name: "lo", loopback: true, addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("192.0.2.10")}}}
		}, true},
		{"a network holding the node IP", "ipv4:10.0.2.0/24", func(h *portsHost) {}, true},
		{"an address this host does not hold", "ipv4:192.0.2.99", func(h *portsHost) {}, false},
		{"the loopback network, which no other host can send to", "ipv4:127.0.0.0/8", func(h *portsHost) {
			h.extra = []localInterface{{name: "lo", loopback: true, addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := exposureHost(t, zoneText("dmz2", "default", "eth1", "", "api-on-one", "", ""))
			h.services["api-on-one"] = service(tc.dest)
			tc.setup(h)
			got := h.lines(ControlPlanePorts, "10.245.0.0/16")
			if warned := len(got) == 1 && strings.Contains(got[0], `on eth1 (zone "dmz2")`); warned != tc.warn {
				t.Fatalf("warned=%v, want %v: %q", warned, tc.warn, got)
			}
			if strings.Contains(strings.Join(got, ""), "on lo ") {
				t.Fatalf("loopback was reported: %q", got)
			}
		})
	}
}
