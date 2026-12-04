package nodestate

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var peeredVIP = VIP{Address: "10.0.0.20", Interface: "lo", BGP: true, BGPPeering: BGPPeering{
	LocalASN: 64512, RouterID: "10.0.0.21", HoldTime: 9, KeepaliveTime: 3,
	Peers: []BGPPeer{{Address: "10.0.0.1", ASN: 64500, Port: 1179, Multihop: true}, {Address: "10.1.0.1", ASN: 64501}},
}}

// A peered VIP round-trips through node.yaml; an ARP VIP writes no
// bgpPeering key, so its node.yaml is what an earlier release wrote.
func TestVIPPeeringRoundTrip(t *testing.T) {
	withStateAndLockPaths(t)
	if err := SaveState(&NodeState{Role: "controller", Hostname: "cp1", VIP: peeredVIP}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if !got.VIP.Equal(peeredVIP) {
		t.Errorf("loaded VIP %+v, want %+v", got.VIP, peeredVIP)
	}

	b, err := yaml.Marshal(&NodeState{Role: "controller", VIP: VIP{Address: "10.0.0.20"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "bgpPeering") || strings.Contains(string(b), "bgp:") {
		t.Errorf("an ARP VIP wrote BGP keys:\n%s", b)
	}
}

// A node.yaml this release writes for a BGP VIP still loads in a release
// that predates BGPPeering: bgp stays a bool and the new key is ignored.
// That is what keeps a rollback possible.
func TestVIPPeeringLoadsInAnEarlierRelease(t *testing.T) {
	withStateAndLockPaths(t)
	if err := SaveState(&NodeState{Role: "controller", Hostname: "cp1", VIP: peeredVIP}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(StatePath())
	if err != nil {
		t.Fatal(err)
	}
	var earlier struct {
		VIP struct {
			Address   string `json:"address,omitempty"`
			Interface string `json:"interface,omitempty"`
			BGP       bool   `json:"bgp,omitempty"`
		} `json:"vip"`
	}
	if err := yaml.Unmarshal(b, &earlier); err != nil {
		t.Fatalf("an earlier release cannot read this node.yaml: %v\n%s", err, b)
	}
	if earlier.VIP.Address != "10.0.0.20" || !earlier.VIP.BGP {
		t.Errorf("an earlier release reads VIP %+v, want address 10.0.0.20 with bgp", earlier.VIP)
	}
}

// The state an earlier release wrote for `bgp: true` loads as BGP without
// peering.
func TestVIPLegacyBGPLoads(t *testing.T) {
	withStateAndLockPaths(t)
	if err := os.MkdirAll(strings.TrimSuffix(StatePath(), "/node.yaml"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(), []byte("role: controller\nhostname: cp1\nvip:\n  address: 10.0.0.20\n  bgp: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if !st.VIP.BGP || st.VIP.Peered() || st.VIP.Mode() != VIPModeBGP {
		t.Errorf("legacy VIP = %+v (peered %v, mode %q), want BGP without peering", st.VIP, st.VIP.Peered(), st.VIP.Mode())
	}
}

func TestVIPEqual(t *testing.T) {
	other := peeredVIP
	other.BGPPeering.Peers = append([]BGPPeer(nil), peeredVIP.BGPPeering.Peers...)
	if !peeredVIP.Equal(other) {
		t.Fatal("a copy is not Equal")
	}
	for name, change := range map[string]func(*VIP){
		"address":   func(v *VIP) { v.Address = "10.0.0.99" },
		"interface": func(v *VIP) { v.Interface = "" },
		"bgp":       func(v *VIP) { v.BGP = false },
		"asn":       func(v *VIP) { v.BGPPeering.LocalASN = 1 },
		"router ID": func(v *VIP) { v.BGPPeering.RouterID = "" },
		"source":    func(v *VIP) { v.BGPPeering.SourceAddress = "10.0.0.21" },
		"hold":      func(v *VIP) { v.BGPPeering.HoldTime = 30 },
		"keepalive": func(v *VIP) { v.BGPPeering.KeepaliveTime = 10 },
		"peer":      func(v *VIP) { v.BGPPeering.Peers[1].ASN = 1 },
		"peer gone": func(v *VIP) { v.BGPPeering.Peers = v.BGPPeering.Peers[:1] },
	} {
		v := peeredVIP
		v.BGPPeering.Peers = append([]BGPPeer(nil), peeredVIP.BGPPeering.Peers...)
		change(&v)
		if peeredVIP.Equal(v) {
			t.Errorf("a changed %s is still Equal", name)
		}
	}
}

func TestVIPCheckRouterID(t *testing.T) {
	withID := peeredVIP
	noID := peeredVIP
	noID.BGPPeering.RouterID = ""
	for _, tc := range []struct {
		name    string
		vip     VIP
		nodeIP  string
		wantErr bool
	}{
		{"arp on IPv6", VIP{Address: "fd00::20"}, "fd00::9", false},
		{"legacy bgp on IPv6", VIP{Address: "10.0.0.20", BGP: true}, "fd00::9", false},
		{"peered, IPv4 node, no router ID", noID, "10.0.0.9", false},
		{"peered, IPv6 node, router ID set", withID, "fd00::9", false},
		{"peered, IPv6 node, no router ID", noID, "fd00::9", true},
		{"peered, IPv4-mapped node, no router ID", noID, "::ffff:10.0.0.9", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.vip.CheckRouterID(tc.nodeIP)
			if (err != nil) != tc.wantErr || (err != nil && !strings.Contains(err.Error(), "set spec.vip.bgp.routerID")) {
				t.Errorf("CheckRouterID(%q) = %v, want error %v naming spec.vip.bgp.routerID", tc.nodeIP, err, tc.wantErr)
			}
		})
	}
}

func TestVIPModeAndCheckResolved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vip     VIP
		mode    string
		wantErr string
	}{
		{"no VIP", VIP{}, "", ""},
		{"arp", VIP{Address: "10.0.0.20"}, VIPModeARP, ""},
		{"legacy bgp", VIP{Address: "10.0.0.20", BGP: true}, VIPModeBGP, ""},
		{"peered", peeredVIP, VIPModeBGP, ""},
		{"peered without an address", VIP{BGP: true, BGPPeering: peeredVIP.BGPPeering}, "", "has no address"},
		{"peered IPv6", VIP{Address: "fd00::20", BGP: true, BGPPeering: peeredVIP.BGPPeering}, VIPModeBGP, "IPv4 VIPs only"},
		{"peered IPv4-mapped", VIP{Address: "::ffff:10.0.0.20", BGP: true, BGPPeering: peeredVIP.BGPPeering}, VIPModeBGP, "IPv4 VIPs only"},
		// A joiner's VIP is inherited, so only now can a peer be found to be it.
		{"inherited VIP is a peer", VIP{Address: "10.1.0.1", BGP: true, BGPPeering: peeredVIP.BGPPeering}, VIPModeBGP, "peers[1].address 10.1.0.1 is the VIP itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.vip.Mode(); got != tc.mode {
				t.Errorf("Mode() = %q, want %q", got, tc.mode)
			}
			err := tc.vip.CheckResolved()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("CheckResolved: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("CheckResolved = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
