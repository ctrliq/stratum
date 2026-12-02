package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"github.com/ctrliq/stratum/internal/nodestate"
)

// VIPConfig is spec.vip: the control-plane VIP and how it is announced.
type VIPConfig struct {
	Address   string  `json:"address,omitempty"`
	Interface string  `json:"interface,omitempty"`
	BGP       *VIPBGP `json:"bgp,omitempty"`
}

// VIPBGP is spec.vip.bgp: this control plane's BGP sessions for announcing
// the VIP. A cluster's control planes may each peer with a different router.
type VIPBGP struct {
	LocalASN      uint32       `json:"localASN"`
	RouterID      string       `json:"routerID,omitempty"`
	SourceAddress string       `json:"sourceAddress,omitempty"`
	HoldTime      uint32       `json:"holdTime,omitempty"`
	KeepaliveTime uint32       `json:"keepaliveTime,omitempty"`
	Peers         []VIPBGPPeer `json:"peers"`

	legacyTrue bool // `bgp: true`, which earlier releases accepted
	off        bool // `bgp: false`
}

// VIPBGPPeer is one router a control plane opens a BGP session to.
type VIPBGPPeer struct {
	Address  string `json:"address"`
	ASN      uint32 `json:"asn"`
	Port     uint16 `json:"port,omitempty"`
	Multihop bool   `json:"multihop,omitempty"`
}

// kube-vip's defaults when holdTime or keepaliveTime is unset.
const (
	defaultBGPHoldTime      = 30
	defaultBGPKeepaliveTime = 10
	maxBGPPeers             = 8
)

// UnmarshalJSON takes the block, and the bool earlier releases accepted:
// false means ARP, true is kept so validate can refuse it with a hint.
// sigs.k8s.io/yaml's strictness does not reach a custom unmarshaler, so the
// block is decoded with unknown fields refused here.
func (b *VIPBGP) UnmarshalJSON(raw []byte) error {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		*b = VIPBGP{legacyTrue: true}
		return nil
	case "false", "null":
		*b = VIPBGP{off: true}
		return nil
	}
	type plain VIPBGP
	var p plain
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("spec.vip.bgp: %w", err)
	}
	*b = VIPBGP(p)
	return nil
}

// HasBGPBlock reports whether spec.vip.bgp is a peering block, which a
// release before this one refuses at load.
func (v VIPConfig) HasBGPBlock() bool {
	return v.BGP.enabled() && !v.BGP.legacyTrue
}

// enabled reports whether spec.vip.bgp asks for BGP: any block (an empty
// one is then refused by validate) or `bgp: true`, but not `bgp: false`.
func (b *VIPBGP) enabled() bool {
	return b != nil && !b.off
}

// State is the node-state form of spec.vip.
func (v VIPConfig) State() nodestate.VIP {
	st := nodestate.VIP{Address: v.Address, Interface: v.Interface}
	if !v.BGP.enabled() {
		return st
	}
	st.BGP = true
	b := v.BGP
	st.BGPPeering = nodestate.BGPPeering{
		LocalASN: b.LocalASN, RouterID: b.RouterID, SourceAddress: b.SourceAddress,
		HoldTime: b.HoldTime, KeepaliveTime: b.KeepaliveTime,
	}
	for _, p := range b.Peers {
		st.BGPPeering.Peers = append(st.BGPPeering.Peers, nodestate.BGPPeer(p))
	}
	return st
}

// validate checks spec.vip. Errors name the field below spec.vip.
func (v VIPConfig) validate() error {
	if v.Address != "" && net.ParseIP(v.Address) == nil {
		return fmt.Errorf("address %q is not an IP address", v.Address)
	}
	if !v.BGP.enabled() {
		return nil
	}
	b := v.BGP
	if b.legacyTrue {
		return errors.New("bgp: true is no longer accepted: it never announced the VIP, because kube-vip had no peers. " +
			"Remove it (every release loads the config without it), and once this release is installed add this control plane's " +
			"peering, e.g. bgp: {localASN: 64512, peers: [{address: 10.0.0.1, asn: 64500}]}")
	}
	if v.Address != "" {
		if !nodestate.IsIPv4(v.Address) {
			return fmt.Errorf("bgp announces IPv4 VIPs only; address %s is not IPv4", v.Address)
		}
	}
	if v.Interface != "" && v.Interface != "lo" {
		return fmt.Errorf("interface %q applies to ARP mode; with bgp the VIP is bound to lo", v.Interface)
	}
	if b.LocalASN == 0 {
		return errors.New("bgp.localASN is required (1-4294967295)")
	}
	if b.RouterID != "" {
		if err := checkIPv4("bgp.routerID", b.RouterID); err != nil {
			return err
		}
	}
	if b.SourceAddress != "" {
		if err := checkIPv4("bgp.sourceAddress", b.SourceAddress); err != nil {
			return err
		}
	}
	if b.HoldTime != 0 && (b.HoldTime < 3 || b.HoldTime > 65535) {
		return fmt.Errorf("bgp.holdTime %d is out of range: 0 (kube-vip's default, %d) or 3-65535 seconds", b.HoldTime, defaultBGPHoldTime)
	}
	hold, keepalive := b.HoldTime, b.KeepaliveTime
	if hold == 0 {
		hold = defaultBGPHoldTime
	}
	if keepalive == 0 {
		keepalive = defaultBGPKeepaliveTime
	}
	if keepalive >= hold {
		return fmt.Errorf("bgp.keepaliveTime %d must be less than holdTime %d (unset values default to keepalive %d, hold %d)",
			keepalive, hold, defaultBGPKeepaliveTime, defaultBGPHoldTime)
	}
	if len(b.Peers) == 0 {
		return errors.New("bgp.peers is required: at least one router to announce the VIP to")
	}
	if len(b.Peers) > maxBGPPeers {
		return fmt.Errorf("bgp.peers has %d entries; at most %d", len(b.Peers), maxBGPPeers)
	}
	seen := map[string]bool{}
	for i, p := range b.Peers {
		field := fmt.Sprintf("bgp.peers[%d]", i)
		if err := checkIPv4(field+".address", p.Address); err != nil {
			return err
		}
		ip := net.ParseIP(p.Address)
		if ip.IsLoopback() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) || ip.Equal(net.ParseIP(v.Address)) {
			return fmt.Errorf("%s.address %s is not a router this node can peer with", field, p.Address)
		}
		if seen[ip.String()] {
			return fmt.Errorf("%s.address %s is listed twice", field, p.Address)
		}
		seen[ip.String()] = true
		if p.ASN == 0 {
			return fmt.Errorf("%s.asn is required (1-4294967295)", field)
		}
	}
	return nil
}

func checkIPv4(field, s string) error {
	// Dotted IPv4 only: an IPv4-mapped spelling such as ::ffff:10.0.0.1 would
	// break kube-vip's colon-delimited --bgppeers.
	if !nodestate.IsIPv4(s) || net.ParseIP(s).IsUnspecified() {
		return fmt.Errorf("%s %q is not an IPv4 address", field, s)
	}
	return nil
}
