package nodestate

import (
	"fmt"
	"net"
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
	if ip := net.ParseIP(v.Address); ip == nil || ip.To4() == nil {
		return fmt.Errorf("spec.vip.bgp announces IPv4 VIPs only; the VIP %s is not IPv4", v.Address)
	}
	return nil
}
