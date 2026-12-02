package nodestate

import (
	"fmt"
	"net/netip"
	"slices"
)

// BGPPeering is how this control plane announces the VIP over BGP: its own
// session settings, since control planes in different racks peer with
// different routers.
type BGPPeering struct {
	LocalASN      uint32    `json:"localASN"`
	RouterID      string    `json:"routerID,omitempty"`      // "" = the node's IPv4, resolved when kube-vip is rendered
	SourceAddress string    `json:"sourceAddress,omitempty"` // "" = kube-vip's choice
	HoldTime      uint32    `json:"holdTime,omitempty"`      // seconds; 0 = kube-vip's default (30)
	KeepaliveTime uint32    `json:"keepaliveTime,omitempty"` // seconds; 0 = kube-vip's default (10)
	Peers         []BGPPeer `json:"peers"`
}

// BGPPeer is one router this control plane opens a session to.
type BGPPeer struct {
	Address  string `json:"address"`
	ASN      uint32 `json:"asn"`
	Port     uint16 `json:"port,omitempty"` // 0 = 179
	Multihop bool   `json:"multihop,omitempty"`
}

// VIP modes, as published to joining control planes.
const (
	VIPModeARP = "arp"
	VIPModeBGP = "bgp"
)

// Mode is how the VIP is announced: "" when there is no VIP, else
// VIPModeARP or VIPModeBGP.
func (v VIP) Mode() string {
	switch {
	case v.Address == "":
		return ""
	case v.BGP:
		return VIPModeBGP
	default:
		return VIPModeARP
	}
}

// Peered reports whether the VIP is announced over BGP with peering
// settings. A BGP VIP without them is the state an earlier release wrote
// for `bgp: true`.
func (v VIP) Peered() bool {
	return v.BGP && len(v.BGPPeering.Peers) > 0
}

// Equal reports whether two VIPs carry the same settings. VIP holds a slice,
// so it cannot be compared with ==.
func (v VIP) Equal(o VIP) bool {
	a, b := v.BGPPeering, o.BGPPeering
	return v.Address == o.Address && v.Interface == o.Interface && v.BGP == o.BGP &&
		a.LocalASN == b.LocalASN && a.RouterID == b.RouterID && a.SourceAddress == b.SourceAddress &&
		a.HoldTime == b.HoldTime && a.KeepaliveTime == b.KeepaliveTime && slices.Equal(a.Peers, b.Peers)
}

// CheckResolved checks what can only be checked once the VIP's address is
// known, which on a joining control plane is after it inherits the
// cluster's: a BGP VIP needs an IPv4 address.
func (v VIP) CheckResolved() error {
	if !v.Peered() {
		return nil
	}
	if v.Address == "" {
		return fmt.Errorf("spec.vip.bgp is set but the VIP has no address: set spec.vip.address")
	}
	if !IsIPv4(v.Address) {
		return fmt.Errorf("spec.vip.bgp announces IPv4 VIPs only; the VIP %s is not IPv4", v.Address)
	}
	// Config validation can only compare the peers with an address it was
	// given; a joiner's is inherited from the cluster.
	vip := netip.MustParseAddr(v.Address)
	for i, p := range v.BGPPeering.Peers {
		if a, err := netip.ParseAddr(p.Address); err == nil && a == vip {
			return fmt.Errorf("spec.vip.bgp.peers[%d].address %s is the VIP itself, not a router this node can peer with", i, p.Address)
		}
	}
	return nil
}

// CheckRouterID checks that kube-vip will have an IPv4 BGP router ID on a
// node at nodeIP: an explicit spec.vip.bgp.routerID, or the node's own
// address when that is IPv4. It runs once the node IP is resolved and
// before anything depends on the node coming up, so a joining control plane
// is refused before it is added to etcd rather than when kube-vip renders.
func (v VIP) CheckRouterID(nodeIP string) error {
	if !v.Peered() || v.BGPPeering.RouterID != "" || IsIPv4(nodeIP) {
		return nil
	}
	return fmt.Errorf("spec.vip.bgp needs an IPv4 router ID and the node IP %q is not IPv4: set spec.vip.bgp.routerID", nodeIP)
}

// IsIPv4 reports whether s is an IPv4 address written as one: dotted quad,
// not an IPv4-mapped IPv6 form such as ::ffff:10.0.0.1. kube-vip's
// colon-delimited --bgppeers cannot carry the latter.
func IsIPv4(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Is4()
}
