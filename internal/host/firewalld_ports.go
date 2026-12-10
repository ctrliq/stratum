package host

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PortsBetweenNodesDocs names the docs section that lists the ports between nodes.
const PortsBetweenNodesDocs = `"Ports between nodes" in the Stratum installation docs`

// APIExposureDocs names the docs section that limits the API server port to chosen networks.
const APIExposureDocs = `"Limit who can reach the API server" in the Stratum installation docs`

var apiServerPort = nodePort{"tcp", 6443, 6443}

// NodePortRole selects the ports a node must admit from the other nodes.
type NodePortRole int

const (
	// ControlPlanePorts are the ports a control plane must admit.
	ControlPlanePorts NodePortRole = iota
	// WorkerPorts are the ports a worker must admit.
	WorkerPorts
)

// nodePort is a port range, or ICMP echo when proto is "icmp".
type nodePort struct {
	proto  string
	lo, hi int
}

func (p nodePort) String() string {
	switch {
	case p.proto == "icmp":
		return "ICMP echo"
	case p.lo == p.hi:
		return fmt.Sprintf("%d/%s", p.lo, p.proto)
	default:
		return fmt.Sprintf("%d-%d/%s", p.lo, p.hi, p.proto)
	}
}

// The ports between nodes table of the installation docs, per receiving node.
var (
	controlPlaneNodePorts = []nodePort{
		{"tcp", 6443, 6443}, {"tcp", 10250, 10250}, {"tcp", 2379, 2380}, {"tcp", 9448, 9448},
		{"udp", 8472, 8472}, {"tcp", 4240, 4240}, {"icmp", 0, 0},
	}
	workerNodePorts = []nodePort{
		{"tcp", 10250, 10250}, {"udp", 8472, 8472}, {"tcp", 4240, 4240}, {"icmp", 0, 0},
	}
)

// A firewalld that stops answering must not hold up the node's start.
var nodePortCheckWait = 10 * time.Second

// nodeIPInterface returns the interface and network that hold ip.
var nodeIPInterface = func(ip netip.Addr) (string, netip.Prefix, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return "", netip.Prefix{}, err
	}
	for _, i := range ifs {
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipn.IP)
			if !ok || addr.Unmap() != ip {
				continue
			}
			ones, _ := ipn.Mask.Size()
			return i.Name, netip.PrefixFrom(ip, ones).Masked(), nil
		}
	}
	return "", netip.Prefix{}, fmt.Errorf("no interface holds %s", ip)
}

// localInterface is one interface that is up, with its unicast addresses.
type localInterface struct {
	name     string
	loopback bool
	addrs    []netip.Addr
}

// localInterfaces returns every interface that is up, loopback included: an address there, such
// as a VIP announced over BGP, is still one the API server answers on.
var localInterfaces = func() ([]localInterface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []localInterface
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		l := localInterface{name: i.Name, loopback: i.Flags&net.FlagLoopback != 0}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if addr, ok := netip.AddrFromSlice(ipn.IP); ok {
				l.addrs = append(l.addrs, addr.Unmap())
			}
		}
		out = append(out, l)
	}
	return out, nil
}

// reachable reports whether another host can send to a: a global address, or an IPv4 link-local
// one, which an interface holds only when it was configured or negotiated on that link. An IPv6
// link-local address does not count. The kernel gives one to every interface that is up, so it
// says nothing about the interface, and counting it would name every container veth and bridge
// port whenever the default zone admits the port.
func reachable(a netip.Addr) bool {
	return a.IsGlobalUnicast() || (a.Is4() && a.IsLinkLocalUnicast())
}

// warnClosedFirewalldPorts prints a WARN line when firewalld may block the ports between nodes, and on
// a control plane another when it admits the API server port on an interface without the node IP.
func warnClosedFirewalldPorts(nodeIP, podCIDR string, role NodePortRole) {
	run, where, ifaces := runFirewall, nodeIPInterface, localInterfaces
	done := make(chan []string, 1)
	go func() { done <- nodePortLines(run, where, ifaces, nodeIP, podCIDR, role) }()
	select {
	case lines := <-done:
		for _, line := range lines {
			fmt.Println(line)
		}
	case <-time.After(nodePortCheckWait):
		fmt.Println(notChecked(fmt.Sprintf("firewall-cmd did not answer within %s", nodePortCheckWait)))
	}
}

func notChecked(why string) string {
	return "  WARN: firewalld: did not check the ports between nodes: " + why
}

type firewallRunner func(bin string, args ...string) (string, int)

// firewalldView is the running firewalld configuration, read once for both checks.
type firewalldView struct {
	cmd      func(args ...string) (string, int)
	ip       netip.Addr
	iface    string
	zones    []zoneBlock
	def      string
	cands    []zoneBlock
	unsure   bool
	services map[string]*firewalldService
	policies []firewalldPolicy
	polRead  bool
}

// readFirewalld returns a nil view and no line when firewalld is not running, and a nil view and
// a not-checked line when its configuration cannot be read.
func readFirewalld(run firewallRunner, where func(netip.Addr) (string, netip.Prefix, error), nodeIP string) (*firewalldView, string) {
	v := &firewalldView{services: map[string]*firewalldService{}}
	v.cmd = func(args ...string) (string, int) { return run("firewall-cmd", args...) }
	if out, code := v.cmd("--state"); code != 0 || out != "running" {
		return nil, ""
	}
	ip, err := netip.ParseAddr(Primary(nodeIP))
	if err != nil {
		return nil, notChecked(fmt.Sprintf("node IP %q: %v", nodeIP, err))
	}
	v.ip = ip.Unmap()
	iface, prefix, err := where(v.ip)
	if err != nil {
		return nil, notChecked(err.Error())
	}
	v.iface = iface
	out, code := v.cmd("--list-all-zones")
	if code != 0 {
		return nil, notChecked(fmt.Sprintf("firewall-cmd --list-all-zones: %s (exit %d)", out, code))
	}
	if v.zones, err = parseFirewalldZones(out); err != nil {
		return nil, notChecked(err.Error())
	}
	def, code := v.cmd("--get-default-zone")
	if code != 0 {
		return nil, notChecked(fmt.Sprintf("firewall-cmd --get-default-zone: %s (exit %d)", def, code))
	}
	v.def = def
	v.cands, v.unsure = candidateZones(v.zones, iface, def, prefix)
	if len(v.cands) == 0 {
		return nil, notChecked(fmt.Sprintf("no zone %q found for interface %s", def, iface))
	}
	return v, ""
}

func (v *firewalldView) service(name string) (*firewalldService, error) {
	if s, ok := v.services[name]; ok {
		return s, nil
	}
	out, code := v.cmd("--info-service=" + name)
	if code != 0 {
		return nil, fmt.Errorf("firewall-cmd --info-service=%s: %s (exit %d)", name, out, code)
	}
	s, err := parseFirewalldService(out)
	if err != nil {
		return nil, err
	}
	v.services[name] = s
	return s, nil
}

func (v *firewalldView) policiesMayChange(zones []zoneBlock) (bool, error) {
	if !v.polRead {
		out, code := v.cmd("--list-all-policies")
		if code != 0 {
			return false, fmt.Errorf("firewall-cmd --list-all-policies: %s (exit %d)", out, code)
		}
		v.policies, v.polRead = parseFirewalldPolicies(out), true
	}
	return policiesMayChange(v.policies, zones), nil
}

func nodePortLines(run firewallRunner, where func(netip.Addr) (string, netip.Prefix, error), ifaces func() ([]localInterface, error), nodeIP, podCIDR string, role NodePortRole) []string {
	v, line := readFirewalld(run, where, nodeIP)
	if v == nil {
		if line == "" {
			return nil
		}
		return []string{line}
	}
	var lines []string
	if line := v.closedPorts(podCIDR, role); line != "" {
		lines = append(lines, line)
	}
	if role == ControlPlanePorts {
		if line := v.apiExposure(ifaces); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func checkNodePorts(run firewallRunner, where func(netip.Addr) (string, netip.Prefix, error), nodeIP, podCIDR string, role NodePortRole) string {
	v, line := readFirewalld(run, where, nodeIP)
	if v == nil {
		return line
	}
	return v.closedPorts(podCIDR, role)
}

func (v *firewalldView) closedPorts(podCIDR string, role NodePortRole) string {
	cands, unsure := v.cands, v.unsure
	needed := controlPlaneNodePorts
	if role == WorkerPorts {
		needed = workerNodePorts
	}
	var missing []string
	for _, p := range needed {
		admitted := false
		for _, z := range cands {
			ok, err := zoneAdmits(z, p, v.ip, v.service)
			if err != nil {
				return notChecked(err.Error())
			}
			if ok {
				admitted = true
				break
			}
		}
		if !admitted {
			missing = append(missing, p.String())
		}
	}

	podMissing, podUnsure := podRangeTrusted(v.zones, v.def, podCIDR)
	unsure = unsure || podUnsure
	if len(missing) == 0 && len(podMissing) == 0 {
		return ""
	}

	if !unsure {
		polZones := cands
		if len(podMissing) > 0 && !slices.ContainsFunc(cands, func(z zoneBlock) bool { return z.name == v.def }) {
			// Pod traffic with no source binding lands in the default zone.
			polZones = append(slices.Clone(cands), zoneBlock{name: v.def})
		}
		var err error
		if unsure, err = v.policiesMayChange(polZones); err != nil {
			return notChecked(err.Error())
		}
	}

	names := make([]string, 0, len(cands))
	for _, z := range cands {
		names = append(names, strconv.Quote(z.name))
	}
	verb := "does not admit"
	if len(cands) > 1 {
		verb = "do not admit"
	}
	if unsure {
		verb = "may not admit"
	}
	var what []string
	if len(missing) > 0 {
		what = append(what, strings.Join(missing, ", "))
	}
	for _, c := range podMissing {
		what = append(what, "pod range "+c)
	}
	line := fmt.Sprintf("  WARN: firewalld: zone %s %s %s from other nodes; other nodes and their pods cannot reach this node on them.",
		strings.Join(names, ", "), verb, strings.Join(what, "; "))
	if unsure {
		line += " Rich rules, ipset or MAC sources, zone priorities or policies may change this, and are not checked."
	}
	return line + " Open them as " + PortsBetweenNodesDocs + " describes"
}

// ciliumInterface reports whether Cilium made the interface; only this node's pods send on those.
// A name that starts with lxc is Cilium's only when it is a veth: lookalikes are the bridges and
// physical NICs with such a name, and when they could not be told apart no lxc name is excused.
func ciliumInterface(name string, lookalikes []string, lookErr error) bool {
	if strings.HasPrefix(name, "cilium_") {
		return true
	}
	return strings.HasPrefix(name, "lxc") && lookErr == nil && !slices.Contains(lookalikes, name)
}

// apiExposure names each interface without the node IP whose zone admits the API server port.
// Which network an operator manages the cluster from is not something a host can tell, so the
// line reports the interfaces and leaves the judgement to the reader. An interface's zone admits
// a packet from any address no source zone claims, which is what makes it worth reporting; a
// zone bound to a source admits only that source and is never reported.
func (v *firewalldView) apiExposure(ifaces func() ([]localInterface, error)) string {
	locals, err := ifaces()
	if err != nil {
		return apiNotChecked(fmt.Sprintf("cannot list interfaces: %v", err))
	}
	slices.SortFunc(locals, func(a, b localInterface) int { return strings.Compare(a.name, b.name) })
	// The API server listens on every address, and a packet for any of them is accepted on any
	// interface, so a service limited to a destination opens the port when it names any of them.
	// A loopback address is left out: the kernel drops a packet for one that arrives from a link.
	dests := []netip.Addr{v.ip}
	for _, l := range locals {
		for _, a := range l.addrs {
			if !a.IsLoopback() && !slices.Contains(dests, a) {
				dests = append(dests, a)
			}
		}
	}
	lookalikes, lookErr := lxcLookalikes()
	var open []string
	var openZones []zoneBlock
	unsure := false
	for _, l := range locals {
		name := l.name
		if l.loopback || name == v.iface || !slices.ContainsFunc(l.addrs, reachable) || ciliumInterface(name, lookalikes, lookErr) {
			continue
		}
		bound := zonesOfInterface(v.zones, name)
		if len(bound) == 0 {
			i := slices.IndexFunc(v.zones, func(z zoneBlock) bool { return z.name == v.def })
			if i < 0 {
				return apiNotChecked(fmt.Sprintf("no zone %q found for interface %s", v.def, name))
			}
			bound = []zoneBlock{v.zones[i]}
		}
		for _, z := range bound {
			ok := false
			for _, d := range dests {
				if ok, err = zoneAdmits(z, apiServerPort, d, v.service); err != nil {
					return apiNotChecked(err.Error())
				}
				if ok {
					break
				}
			}
			if !ok {
				continue
			}
			open = append(open, fmt.Sprintf("%s (zone %q)", name, z.name))
			openZones = append(openZones, z)
			// Several zones here means firewalld's choice between them could not be told.
			unsure = unsure || len(bound) > 1 || (z.priority != "" && z.priority != "0") || len(z.richRules) > 0
		}
	}
	if len(open) == 0 {
		return ""
	}
	if !unsure {
		if unsure, err = v.policiesMayChange(openZones); err != nil {
			return apiNotChecked(err.Error())
		}
	}
	verb, holds := "is admitted", "which does not hold"
	if unsure {
		verb = "may be admitted"
	}
	if len(open) > 1 {
		holds = "none of which holds"
	}
	line := fmt.Sprintf("  WARN: firewalld: the API server port %s %s from any address on %s, %s the node IP.",
		apiServerPort, verb, strings.Join(open, ", "), holds)
	if unsure {
		line += " Rich rules, zone priorities or policies may change this, and are not checked."
	}
	return line + " If the cluster is not managed from there, close the port as " + APIExposureDocs + " describes"
}

func apiNotChecked(why string) string {
	return "  WARN: firewalld: did not check which interfaces admit the API server port: " + why
}

// zoneBlock is one zone block of firewall-cmd --list-all-zones.
type zoneBlock struct {
	name                    string
	target                  string
	priority                string
	icmpInversion           bool
	interfaces, sources     []string
	services, ports, protos []string
	icmpBlocks, richRules   []string
}

// firewalld 1.x and 2.x print all of these; a block without one cannot be judged.
var zoneRequired = []string{"target", "icmp-block-inversion", "interfaces", "sources", "services", "ports", "protocols", "icmp-blocks", "rich rules"}

func parseFirewalldZones(out string) ([]zoneBlock, error) {
	var zones []zoneBlock
	var seen map[string]bool
	var last string
	finish := func() error {
		if len(zones) == 0 {
			return nil
		}
		for _, k := range zoneRequired {
			if !seen[k] {
				return fmt.Errorf("firewall-cmd --list-all-zones: zone %q has no %q line", zones[len(zones)-1].name, k)
			}
		}
		return nil
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
			continue
		case strings.HasPrefix(line, "\t"):
			switch {
			case len(zones) == 0:
				return nil, fmt.Errorf("firewall-cmd --list-all-zones: unexpected line %q", line)
			case last == "rich rules":
				z := &zones[len(zones)-1]
				z.richRules = append(z.richRules, strings.TrimSpace(line))
			case last == "forward-ports":
				// A forward port rewrites the destination; it opens no port on this host.
			default:
				return nil, fmt.Errorf("firewall-cmd --list-all-zones: unexpected line %q", line)
			}
		case !strings.HasPrefix(line, " "):
			if err := finish(); err != nil {
				return nil, err
			}
			name, _, _ := strings.Cut(line, " ")
			zones = append(zones, zoneBlock{name: name})
			seen, last = map[string]bool{}, ""
		default:
			if len(zones) == 0 {
				return nil, fmt.Errorf("firewall-cmd --list-all-zones: line %q before any zone", line)
			}
			key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok {
				return nil, fmt.Errorf("firewall-cmd --list-all-zones: unexpected line %q", line)
			}
			z := &zones[len(zones)-1]
			val = strings.TrimSpace(val)
			seen[key], last = true, key
			switch key {
			case "target":
				z.target = val
			case "ingress-priority":
				z.priority = val
			case "icmp-block-inversion":
				z.icmpInversion = val == "yes"
			case "interfaces":
				z.interfaces = strings.Fields(val)
			case "sources":
				z.sources = strings.Fields(val)
			case "services":
				z.services = strings.Fields(val)
			case "ports":
				z.ports = strings.Fields(val)
			case "protocols":
				z.protos = strings.Fields(val)
			case "icmp-blocks":
				z.icmpBlocks = strings.Fields(val)
			}
		}
	}
	if err := finish(); err != nil {
		return nil, err
	}
	if len(zones) == 0 {
		return nil, fmt.Errorf("firewall-cmd --list-all-zones printed no zone")
	}
	return zones, nil
}

// candidateZones returns the interface's zone and every zone with a source on prefix.
// A port is reported only when every candidate refuses it, so their order does not matter.
func candidateZones(zones []zoneBlock, iface, def string, prefix netip.Prefix) (cands []zoneBlock, unsure bool) {
	ifZones := map[string]bool{}
	for _, z := range zonesOfInterface(zones, iface) {
		ifZones[z.name] = true
	}
	switch len(ifZones) {
	case 0:
		ifZones[def] = true
	case 1:
	default:
		// firewalld's choice between the zones could not be told.
		unsure = true
	}
	for _, z := range zones {
		include := ifZones[z.name]
		for _, s := range z.sources {
			if p, err := netip.ParsePrefix(s); err == nil {
				include = include || p.Overlaps(prefix)
				continue
			}
			if a, err := netip.ParseAddr(s); err == nil {
				include = include || prefix.Contains(a)
				continue
			}
			// ipset:<name> or a MAC address: it may hold the other nodes.
			include, unsure = true, true
		}
		if !include {
			continue
		}
		if (z.priority != "" && z.priority != "0") || len(z.richRules) > 0 {
			unsure = true
		}
		cands = append(cands, z)
	}
	return cands, unsure
}

// zonesOfInterface returns the one zone firewalld applies to iface, no zone when no binding
// covers it, and several when which of them applies cannot be told. firewalld prefers neither an exact name to a wildcard nor a longer prefix to a
// shorter one. Since 2.0 it tries the bindings in the order of their zones' ingress priority,
// lowest first, then of the zones' names, and the first one that matches takes the packet.
// Before 2.0 it tries the binding added last first, which the listing does not show, so every
// zone with a matching binding is returned. Only 2.0 and later print ingress-priority.
func zonesOfInterface(zones []zoneBlock, iface string) []zoneBlock {
	var bound []zoneBlock
	for _, z := range zones {
		if slices.ContainsFunc(z.interfaces, func(b string) bool { return bindsInterface(b, iface) }) {
			bound = append(bound, z)
		}
	}
	if len(bound) < 2 {
		return bound
	}
	first, firstPriority := bound[0], 0
	for i, z := range bound {
		priority, err := strconv.Atoi(z.priority)
		if err != nil {
			return bound
		}
		if i == 0 || priority < firstPriority || (priority == firstPriority && z.name < first.name) {
			first, firstPriority = z, priority
		}
	}
	return []zoneBlock{first}
}

// bindsInterface reports whether a zone's interface binding covers iface; a trailing + is a prefix.
func bindsInterface(binding, iface string) bool {
	if prefix, ok := strings.CutSuffix(binding, "+"); ok {
		return strings.HasPrefix(iface, prefix)
	}
	return binding == iface
}

func zoneAdmits(z zoneBlock, p nodePort, ip netip.Addr, service func(string) (*firewalldService, error)) (bool, error) {
	if z.target == "ACCEPT" {
		return true, nil
	}
	ports, protos := slices.Clone(z.ports), slices.Clone(z.protos)
	seen := map[string]bool{}
	for _, name := range z.services {
		if err := serviceOpens(name, ip, service, seen, &ports, &protos); err != nil {
			return false, err
		}
	}
	if p.proto == "icmp" {
		proto := "icmp"
		if ip.Is6() {
			proto = "ipv6-icmp"
		}
		if slices.Contains(protos, proto) {
			return true, nil
		}
		// Only the default target accepts ICMP that no icmp-block refuses.
		if z.target != "default" {
			return false, nil
		}
		return slices.Contains(z.icmpBlocks, "echo-request") == z.icmpInversion, nil
	}
	return portsCover(ports, protos, p), nil
}

// serviceOpens follows includes, as firewalld's kube-control-plane and kube-worker are built.
func serviceOpens(name string, ip netip.Addr, service func(string) (*firewalldService, error), seen map[string]bool, ports, protos *[]string) error {
	if seen[name] {
		return nil
	}
	seen[name] = true
	s, err := service(name)
	if err != nil {
		return err
	}
	if s.reaches(ip) {
		*ports = append(*ports, s.ports...)
		*protos = append(*protos, s.protos...)
	}
	for _, inc := range s.includes {
		if err := serviceOpens(inc, ip, service, seen, ports, protos); err != nil {
			return err
		}
	}
	return nil
}

func portsCover(ports, protos []string, p nodePort) bool {
	if slices.Contains(protos, p.proto) {
		return true
	}
	for n := p.lo; n <= p.hi; n++ {
		covered := false
		for _, entry := range ports {
			rng, proto, ok := strings.Cut(entry, "/")
			if !ok || proto != p.proto {
				continue
			}
			loS, hiS, isRange := strings.Cut(rng, "-")
			if !isRange {
				hiS = loS
			}
			lo, err1 := strconv.Atoi(loS)
			hi, err2 := strconv.Atoi(hiS)
			if err1 == nil && err2 == nil && lo <= n && n <= hi {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

type firewalldService struct {
	ports, protos, destinations, includes []string
}

// reaches reports whether a destination, if the service has any, covers ip.
func (s *firewalldService) reaches(ip netip.Addr) bool {
	if len(s.destinations) == 0 {
		return true
	}
	family := "ipv4:"
	if ip.Is6() {
		family = "ipv6:"
	}
	for _, d := range s.destinations {
		rest, ok := strings.CutPrefix(d, family)
		if !ok {
			continue
		}
		if p, err := netip.ParsePrefix(rest); err == nil && p.Contains(ip) {
			return true
		}
		if a, err := netip.ParseAddr(rest); err == nil && a == ip {
			return true
		}
	}
	return false
}

func parseFirewalldService(out string) (*firewalldService, error) {
	s := &firewalldService{}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.HasPrefix(line, " ") {
			continue
		}
		val = strings.TrimSpace(val)
		seen[key] = true
		switch key {
		case "ports":
			s.ports = strings.Fields(val)
		case "protocols":
			s.protos = strings.Fields(val)
		case "destination":
			s.destinations = strings.Fields(val)
		case "includes":
			s.includes = strings.Fields(val)
		}
	}
	for _, k := range []string{"ports", "protocols", "destination"} {
		if !seen[k] {
			return nil, fmt.Errorf("firewall-cmd --info-service: no %q line", k)
		}
	}
	return s, nil
}

// podRangeTrusted returns each pod range no ACCEPT zone admits. Pod traffic arrives on
// Cilium's tunnel interface, which is in no zone, so a source zone or the default zone decides.
func podRangeTrusted(zones []zoneBlock, def, podCIDR string) (missing []string, unsure bool) {
	defAccepts := false
	for _, z := range zones {
		if z.name == def && z.target == "ACCEPT" {
			defAccepts = true
		}
	}
	for _, r := range strings.Split(podCIDR, ",") {
		r = strings.TrimSpace(r)
		pod, err := netip.ParsePrefix(r)
		if err != nil {
			continue
		}
		pod = pod.Masked()
		state := "none"
		for _, z := range zones {
			for _, s := range z.sources {
				p, err := netip.ParsePrefix(s)
				if err != nil || p.Bits() > pod.Bits() || !p.Contains(pod.Addr()) {
					continue
				}
				if z.target == "ACCEPT" {
					state = "accept"
				} else if state == "none" {
					state = "other"
				}
			}
		}
		switch state {
		case "none":
			if !defAccepts {
				missing = append(missing, r)
			}
		case "other":
			missing, unsure = append(missing, r), true
		}
	}
	return missing, unsure
}

// firewalldPolicy is one policy block of firewall-cmd --list-all-policies.
type firewalldPolicy struct {
	name            string
	active          bool
	target          string
	ingress, egress []string
	opens           bool
	richRules       []string
}

func parseFirewalldPolicies(out string) []firewalldPolicy {
	var ps []firewalldPolicy
	var last string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
		case strings.HasPrefix(line, "\t"):
			if last == "rich rules" && len(ps) > 0 {
				ps[len(ps)-1].richRules = append(ps[len(ps)-1].richRules, strings.TrimSpace(line))
			}
		case !strings.HasPrefix(line, " "):
			name, marks, _ := strings.Cut(line, " ")
			ps = append(ps, firewalldPolicy{name: name, active: strings.Contains(marks, "(active")})
			last = ""
		case len(ps) > 0:
			key, val, _ := strings.Cut(strings.TrimSpace(line), ":")
			val = strings.TrimSpace(val)
			p := &ps[len(ps)-1]
			last = key
			switch key {
			case "target":
				p.target = val
			case "ingress-zones":
				p.ingress = strings.Fields(val)
			case "egress-zones":
				p.egress = strings.Fields(val)
			case "services", "ports", "protocols":
				p.opens = p.opens || val != ""
			}
		}
	}
	return ps
}

// policiesMayChange reports whether an active policy into HOST can accept or refuse a port.
// ICMP-type rules other than echo-request, as in firewalld's own allow-host-ipv6, cannot.
func policiesMayChange(ps []firewalldPolicy, cands []zoneBlock) bool {
	for _, p := range ps {
		if !p.active {
			continue
		}
		if !slices.Contains(p.egress, "HOST") && !slices.Contains(p.egress, "ANY") {
			continue
		}
		from := slices.Contains(p.ingress, "ANY")
		for _, z := range cands {
			from = from || slices.Contains(p.ingress, z.name)
		}
		if !from {
			continue
		}
		if p.opens || (p.target != "CONTINUE" && p.target != "") {
			return true
		}
		for _, r := range p.richRules {
			f := strings.Fields(r)
			if slices.Contains(f, "reject") || slices.Contains(f, "drop") || !strings.Contains(r, "icmp-type") || strings.Contains(r, "echo-request") {
				return true
			}
		}
	}
	return false
}
