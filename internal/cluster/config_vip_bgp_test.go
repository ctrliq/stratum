package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/nodestate"
)

func loadVIPConfig(t *testing.T, vip string) (*ClusterConfig, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("spec:\n  vip:\n"+vip), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

// spec.vip.bgp is parsed strictly, and every bad value is refused naming the
// field.
func TestLoadConfigValidatesVIPBGP(t *testing.T) {
	const peer = "      peers: [{address: 10.0.0.1, asn: 64500}]\n"
	for _, tc := range []struct {
		name, vip string
		wantErr   string
	}{
		{name: "arp", vip: "    address: 10.0.0.20\n"},
		{name: "bgp false is arp", vip: "    address: 10.0.0.20\n    bgp: false\n"},
		{name: "minimal block", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n" + peer},
		{name: "every field", vip: "    address: 10.0.0.20\n    interface: lo\n    bgp:\n      localASN: 4200000000\n      routerID: 10.0.0.21\n" +
			"      sourceAddress: 10.0.0.21\n      holdTime: 9\n      keepaliveTime: 3\n" +
			"      peers: [{address: 10.0.0.1, asn: 64500, port: 1179, multihop: true}, {address: 10.1.0.1, asn: 64501}]\n"},
		{name: "no address, inherited at join", vip: "    bgp:\n      localASN: 64512\n" + peer},
		{name: "legacy true", vip: "    address: 10.0.0.20\n    bgp: true\n", wantErr: "spec.vip.bgp: true is no longer accepted"},
		{name: "empty block", vip: "    address: 10.0.0.20\n    bgp: {}\n", wantErr: "spec.vip.bgp.localASN is required"},
		{name: "no peers", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n", wantErr: "spec.vip.bgp.peers is required"},
		{name: "unknown key in block", vip: "    address: 10.0.0.20\n    bgp:\n      localAS: 64512\n" + peer, wantErr: "unknown field \"localAS\""},
		{name: "unknown key in peer", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 10.0.0.1, as: 64500}]\n", wantErr: "unknown field \"as\""},
		{name: "ASN too large", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 4294967296\n" + peer, wantErr: "spec.vip"},
		{name: "negative ASN", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: -1\n" + peer, wantErr: "spec.vip"},
		{name: "peer without ASN", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 10.0.0.1}]\n", wantErr: "spec.vip.bgp.peers[0].asn is required"},
		{name: "peer not an IP", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: tor1, asn: 64500}]\n", wantErr: "spec.vip.bgp.peers[0].address \"tor1\" is not an IPv4 address"},
		{name: "IPv6 peer", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: \"fd00::1\", asn: 64500}]\n", wantErr: "is not an IPv4 address"},
		{name: "IPv4-mapped peer", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: \"::ffff:10.0.0.1\", asn: 64500}]\n", wantErr: "spec.vip.bgp.peers[0].address \"::ffff:10.0.0.1\" is not an IPv4 address"},
		{name: "IPv4-mapped router ID", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      routerID: \"::ffff:10.0.0.21\"\n" + peer, wantErr: "spec.vip.bgp.routerID"},
		{name: "IPv4-mapped VIP with bgp", vip: "    address: \"::ffff:10.0.0.20\"\n    bgp:\n      localASN: 64512\n" + peer, wantErr: "announces IPv4 VIPs only"},
		{name: "peer is the VIP", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 10.0.0.20, asn: 64500}]\n", wantErr: "not a router this node can peer with"},
		{name: "loopback peer", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 127.0.0.1, asn: 64500}]\n", wantErr: "not a router this node can peer with"},
		{name: "broadcast peer", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 255.255.255.255, asn: 64500}]\n", wantErr: "not a router this node can peer with"},
		{name: "peer twice", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [{address: 10.0.0.1, asn: 64500}, {address: 10.0.0.1, asn: 64501}]\n", wantErr: "listed twice"},
		{name: "too many peers", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      peers: [" + strings.Repeat("{address: 10.0.0.1, asn: 1},", 8) + "{address: 10.0.0.9, asn: 1}]\n", wantErr: "at most 8"},
		{name: "router ID not IPv4", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      routerID: \"fd00::21\"\n" + peer, wantErr: "spec.vip.bgp.routerID"},
		{name: "router ID unspecified", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      routerID: 0.0.0.0\n" + peer, wantErr: "spec.vip.bgp.routerID"},
		{name: "source address not IPv4", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      sourceAddress: eth0\n" + peer, wantErr: "spec.vip.bgp.sourceAddress"},
		{name: "hold time too short", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      holdTime: 2\n" + peer, wantErr: "spec.vip.bgp.holdTime 2 is out of range"},
		{name: "keepalive not below hold", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      holdTime: 9\n      keepaliveTime: 9\n" + peer, wantErr: "keepaliveTime 9 must be less than holdTime 9"},
		{name: "default keepalive not below a short hold", vip: "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      holdTime: 9\n" + peer, wantErr: "keepaliveTime 10 must be less than holdTime 9"},
		{name: "ARP interface with bgp", vip: "    address: 10.0.0.20\n    interface: eth0\n    bgp:\n      localASN: 64512\n" + peer, wantErr: "spec.vip.interface \"eth0\" applies to ARP mode"},
		{name: "IPv6 VIP with bgp", vip: "    address: \"fd00::20\"\n    bgp:\n      localASN: 64512\n" + peer, wantErr: "announces IPv4 VIPs only"},
		{name: "bad address", vip: "    address: vip.example\n", wantErr: "spec.vip.address \"vip.example\" is not an IP address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadVIPConfig(t, tc.vip)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("LoadConfig: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// The config block becomes this node's state: BGP on, with its peering.
func TestVIPConfigState(t *testing.T) {
	cfg, err := loadVIPConfig(t, "    address: 10.0.0.20\n    bgp:\n      localASN: 64512\n      routerID: 10.0.0.21\n      holdTime: 9\n      keepaliveTime: 3\n"+
		"      peers: [{address: 10.0.0.1, asn: 64500, multihop: true, port: 1179}]\n")
	if err != nil {
		t.Fatal(err)
	}
	want := nodestate.VIP{Address: "10.0.0.20", BGP: true, BGPPeering: nodestate.BGPPeering{
		LocalASN: 64512, RouterID: "10.0.0.21", HoldTime: 9, KeepaliveTime: 3,
		Peers: []nodestate.BGPPeer{{Address: "10.0.0.1", ASN: 64500, Port: 1179, Multihop: true}},
	}}
	if got := cfg.Spec.VIP.State(); !got.Equal(want) {
		t.Errorf("State() = %+v, want %+v", got, want)
	}

	for _, vip := range []string{"    address: 10.0.0.20\n", "    address: 10.0.0.20\n    bgp: false\n", "    address: 10.0.0.20\n    bgp: null\n"} {
		cfg, err := loadVIPConfig(t, vip)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Spec.VIP.State(); !got.Equal(nodestate.VIP{Address: "10.0.0.20"}) || got.Mode() != nodestate.VIPModeARP {
			t.Errorf("%q: State() = %+v (mode %q), want ARP with no peering", vip, got, got.Mode())
		}
	}
}
