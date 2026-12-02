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

// Stratum opens no port between nodes: which zone faces the other nodes
// depends on the network. A node whose zone admits none of them still starts,
// and the cluster only fails later, when a worker cannot join or pods on one
// node cannot reach another. WarnClosedNodePorts reads the running firewalld
// configuration and names each port no zone admits, so the operator sees the
// cause on the node's own start.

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

// nodePortCheckWait bounds the whole check. Each firewall-cmd call takes about
// 0.1s; a daemon that stops answering must not hold up the node's start.
var nodePortCheckWait = 10 * time.Second

// nodeIPInterface returns the interface and network that hold ip. A var so a
// test can stand in for the host's interfaces.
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

// WarnClosedNodePorts prints one WARN line when firewalld runs and no zone
// that can apply to traffic from the node's network admits a port the other
// nodes need, or when it cannot tell. It prints nothing when firewalld is not
// installed, not running, or its state cannot be read: TrustPodCIDRs has
// already reported that. It never fails the start.
func WarnClosedNodePorts(nodeIP, podCIDR string, role NodePortRole) {
	run, where := runFirewall, nodeIPInterface
	done := make(chan string, 1)
	go func() { done <- checkNodePorts(run, where, nodeIP, podCIDR, role) }()
	select {
	case line := <-done:
		if line != "" {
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

func checkNodePorts(run firewallRunner, where func(netip.Addr) (string, netip.Prefix, error), nodeIP, podCIDR string, role NodePortRole) string {
	cmd := func(args ...string) (string, int) { return run("firewall-cmd", args...) }
	if out, code := cmd("--state"); code != 0 || out != "running" {
		return ""
	}
	ip, err := netip.ParseAddr(Primary(nodeIP))
	if err != nil {
		return notChecked(fmt.Sprintf("node IP %q: %v", nodeIP, err))
	}
	ip = ip.Unmap()
	iface, prefix, err := where(ip)
	if err != nil {
		return notChecked(err.Error())
	}
	out, code := cmd("--list-all-zones")
	if code != 0 {
		return notChecked(fmt.Sprintf("firewall-cmd --list-all-zones: %s (exit %d)", out, code))
	}
	zones, err := parseFirewalldZones(out)
	if err != nil {
		return notChecked(err.Error())
	}
	def, code := cmd("--get-default-zone")
	if code != 0 {
		return notChecked(fmt.Sprintf("firewall-cmd --get-default-zone: %s (exit %d)", def, code))
	}
	cands, unsure := candidateZones(zones, iface, def, prefix)
	if len(cands) == 0 {
		return notChecked(fmt.Sprintf("no zone %q found for interface %s", def, iface))
	}

	services := map[string]*firewalldService{}
	service := func(name string) (*firewalldService, error) {
		if s, ok := services[name]; ok {
			return s, nil
		}
		out, code := cmd("--info-service=" + name)
		if code != 0 {
			return nil, fmt.Errorf("firewall-cmd --info-service=%s: %s (exit %d)", name, out, code)
		}
		s, err := parseFirewalldService(out)
		if err != nil {
			return nil, err
		}
		services[name] = s
		return s, nil
	}

	needed := controlPlaneNodePorts
	if role == WorkerPorts {
		needed = workerNodePorts
	}
	var missing []string
	for _, p := range needed {
		admitted := false
		for _, z := range cands {
			ok, err := zoneAdmits(z, p, ip, service)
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

	podMissing, podUnsure := podRangeTrusted(zones, def, podCIDR)
	unsure = unsure || podUnsure
	if len(missing) == 0 && len(podMissing) == 0 {
		return ""
	}

	if !unsure {
		out, code := cmd("--list-all-policies")
		if code != 0 {
			return notChecked(fmt.Sprintf("firewall-cmd --list-all-policies: %s (exit %d)", out, code))
		}
		unsure = policiesMayFilter(parseFirewalldPolicies(out), cands)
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
	return line + ` Open them as "Ports between nodes" in the Stratum installation docs describes`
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

// zoneRequired are the lines every zone block must carry for the check to
// judge it. firewalld 1.x and 2.x print all of them; other lines, such as
// 2.x's ingress-priority, are read when present and otherwise ignored.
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
			if last != "rich rules" || len(zones) == 0 {
				return nil, fmt.Errorf("firewall-cmd --list-all-zones: unexpected line %q", line)
			}
			z := &zones[len(zones)-1]
			z.richRules = append(z.richRules, strings.TrimSpace(line))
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

// candidateZones returns every zone that can apply to a packet from another
// node on prefix: the zone of the node's interface (or the default zone when
// the interface is bound to none), and each zone with a source on that
// network. firewalld picks one of them per packet, by source and by zone
// priority; a port is closed for certain only when every candidate refuses it,
// so the order does not matter. unsure is set when a candidate's reach cannot
// be judged from its lists: an ipset or MAC source, a priority, or rich rules.
func candidateZones(zones []zoneBlock, iface, def string, prefix netip.Prefix) (cands []zoneBlock, unsure bool) {
	ifZone := def
	for _, z := range zones {
		if slices.Contains(z.interfaces, iface) {
			ifZone = z.name
		}
	}
	for _, z := range zones {
		include := z.name == ifZone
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

// zoneAdmits reports whether z admits p from another node without a rich
// rule: its target accepts everything, or its protocols, ports or services
// cover p.
func zoneAdmits(z zoneBlock, p nodePort, ip netip.Addr, service func(string) (*firewalldService, error)) (bool, error) {
	if z.target == "ACCEPT" {
		return true, nil
	}
	if p.proto == "icmp" {
		proto := "icmp"
		if ip.Is6() {
			proto = "ipv6-icmp"
		}
		if slices.Contains(z.protos, proto) {
			return true, nil
		}
		// A zone with the default target accepts ICMP that no icmp-block
		// refuses; DROP and %%REJECT%% zones refuse it.
		if z.target != "default" {
			return false, nil
		}
		return slices.Contains(z.icmpBlocks, "echo-request") == z.icmpInversion, nil
	}
	if portsCover(z.ports, z.protos, p) {
		return true, nil
	}
	for _, name := range z.services {
		s, err := service(name)
		if err != nil {
			return false, err
		}
		if !s.reaches(ip) {
			continue
		}
		if portsCover(s.ports, s.protos, p) {
			return true, nil
		}
	}
	return false, nil
}

// portsCover reports whether every port of p is in one of ports
// ("6443/tcp", "2379-2380/tcp"), or its protocol is allowed whole.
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

// firewalldService is the part of firewall-cmd --info-service a zone's
// admission depends on.
type firewalldService struct {
	ports, protos, destinations []string
}

// reaches reports whether the service applies to packets addressed to ip. A
// destination limits a service to one address range per family; a service
// with none for ip's family does not apply to it.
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
		}
	}
	for _, k := range []string{"ports", "protocols", "destination"} {
		if !seen[k] {
			return nil, fmt.Errorf("firewall-cmd --info-service: no %q line", k)
		}
	}
	return s, nil
}

// podRangeTrusted returns each range of podCIDR (comma-joined, as the node
// state records it) that no ACCEPT zone admits. Pods on other nodes reach
// this node from their own addresses, through Cilium's tunnel interface,
// which belongs to no zone, so a zone with the pod range as a source decides,
// and without one the default zone does. unsure is set when a range is a
// source of a zone that does not accept everything: that zone's ports decide.
// An empty podCIDR, as on a worker joined without --pod-cidr, is not checked.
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
			unsure = true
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
			}
		}
	}
	return ps
}

// policiesMayFilter reports whether an active policy can refuse traffic from
// a candidate zone to this host: its target refuses, or a rich rule does.
// firewalld's own allow-host-ipv6 policy only accepts, so it does not count.
func policiesMayFilter(ps []firewalldPolicy, cands []zoneBlock) bool {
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
		if p.target == "REJECT" || p.target == "DROP" || p.target == "%%REJECT%%" {
			return true
		}
		for _, r := range p.richRules {
			f := strings.Fields(r)
			if slices.Contains(f, "reject") || slices.Contains(f, "drop") {
				return true
			}
		}
	}
	return false
}
