package ha

import (
	"context"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/nodestate"
)

var joinerPeering = nodestate.BGPPeering{LocalASN: 64512, Peers: []nodestate.BGPPeer{{Address: "10.0.1.1", ASN: 64500}}}

func TestCheckJoinVIPMode(t *testing.T) {
	arp := nodestate.VIP{Address: "10.0.0.10"}
	bgp := nodestate.VIP{Address: "10.0.0.10", BGP: true, BGPPeering: joinerPeering}
	for _, tc := range []struct {
		name      string
		grantMode string
		joiner    nodestate.VIP
		wantErr   string
	}{
		{"bgp cluster, bgp joiner", nodestate.VIPModeBGP, bgp, ""},
		{"arp cluster, arp joiner", nodestate.VIPModeARP, arp, ""},
		{"bgp cluster, arp joiner", nodestate.VIPModeBGP, arp, "give it spec.vip.bgp"},
		{"arp cluster, bgp joiner", nodestate.VIPModeARP, bgp, "remove spec.vip.bgp"},
		{"publisher predates the mode", "", arp, ""},
		{"publisher predates the mode, bgp joiner", "", bgp, ""},
		{"no VIP", nodestate.VIPModeBGP, nodestate.VIP{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkJoinVIPMode(tc.grantMode, tc.joiner)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("checkJoinVIPMode: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("checkJoinVIPMode = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// vipModeGrant is vipGrant with the VIP mode the metadata records.
func vipModeGrant(vip, mode string) func(string, string, func(bundleProfile) error) (bundleGrant, error) {
	return func(string, string, func(bundleProfile) error) (bundleGrant, error) {
		return bundleGrant{Published: []string{"10.0.0.11"}, VIP: vip, VIPMode: mode, Generation: 7}, nil
	}
}

// A joiner configured for ARP on a cluster that announces its VIP over BGP is
// refused before any certificate is issued or etcd is touched; one with its
// own peering joins and keeps that peering in its node state.
func TestControlPlaneJoinChecksTheVIPMode(t *testing.T) {
	t.Run("an ARP joiner on a BGP cluster is refused", func(t *testing.T) {
		joinFixture(t)
		r := &recordedJoin{listMembers: listedMembers()}
		fx := fakeJoinEffects(r)
		fx.downloadGrant = vipModeGrant("10.0.0.10", nodestate.VIPModeBGP)
		opts := freshJoinOpts()
		opts.VIP = nodestate.VIP{}
		_, err := prepareControlPlaneJoin(context.Background(), opts, t.TempDir(), fx)
		if err == nil || !strings.Contains(err.Error(), "announces its VIP 10.0.0.10 over BGP") {
			t.Fatalf("join err = %v, want the BGP mode refusal", err)
		}
		if r.certCalled || r.kcCalled || r.addCalled || r.saved != nil {
			t.Errorf("the refused join issued certs (%v) or kubeconfigs (%v), added a member (%v) or saved state (%+v)",
				r.certCalled, r.kcCalled, r.addCalled, r.saved)
		}
	})

	t.Run("a BGP joiner keeps its own peering", func(t *testing.T) {
		joinFixture(t)
		r := &recordedJoin{listMembers: listedMembers()}
		fx := fakeJoinEffects(r)
		fx.downloadGrant = vipModeGrant("10.0.0.10", nodestate.VIPModeBGP)
		opts := freshJoinOpts()
		opts.VIP = nodestate.VIP{BGP: true, BGPPeering: joinerPeering}
		if _, err := prepareControlPlaneJoin(context.Background(), opts, t.TempDir(), fx); err != nil {
			t.Fatalf("join: %v", err)
		}
		want := nodestate.VIP{Address: "10.0.0.10", BGP: true, BGPPeering: joinerPeering}
		if r.saved == nil || !r.saved.VIP.Equal(want) {
			t.Errorf("the joined node state records VIP %+v, want the inherited address with this node's peering %+v", r.saved, want)
		}
	})

	t.Run("a BGP joiner inheriting an IPv6 VIP is refused", func(t *testing.T) {
		joinFixture(t)
		r := &recordedJoin{listMembers: listedMembers()}
		fx := fakeJoinEffects(r)
		fx.downloadGrant = vipModeGrant("fd00::10", nodestate.VIPModeBGP)
		opts := freshJoinOpts()
		opts.VIP = nodestate.VIP{BGP: true, BGPPeering: joinerPeering}
		_, err := prepareControlPlaneJoin(context.Background(), opts, t.TempDir(), fx)
		if err == nil || !strings.Contains(err.Error(), "IPv4 VIPs only") {
			t.Fatalf("join err = %v, want the IPv4-only refusal", err)
		}
		if r.certCalled || r.addCalled {
			t.Errorf("the refused join issued certs (%v) or added a member (%v)", r.certCalled, r.addCalled)
		}
	})

	// kube-vip takes its router ID from the node IP when none is set. On an
	// IPv6 node that is refused once the IP is known, before this member is
	// added to etcd: refused at render, it would be a member that never starts.
	t.Run("a BGP joiner on an IPv6 node without a router ID is refused before the member-add", func(t *testing.T) {
		joinFixture(t)
		r := &recordedJoin{listMembers: listedMembers(), detectIP: "fd00::9"}
		fx := fakeJoinEffects(r)
		fx.downloadGrant = vipModeGrant("10.0.0.10", nodestate.VIPModeBGP)
		opts := freshJoinOpts()
		opts.VIP = nodestate.VIP{BGP: true, BGPPeering: joinerPeering}
		_, err := prepareControlPlaneJoin(context.Background(), opts, t.TempDir(), fx)
		if err == nil || !strings.Contains(err.Error(), "set spec.vip.bgp.routerID") {
			t.Fatalf("join err = %v, want the router ID refusal", err)
		}
		if r.certCalled || r.addCalled || r.saved != nil {
			t.Errorf("the refused join issued certs (%v), added a member (%v) or saved state (%+v)", r.certCalled, r.addCalled, r.saved)
		}

		joinFixture(t)
		r = &recordedJoin{listMembers: listedMembers(), detectIP: "fd00::9"}
		fx = fakeJoinEffects(r)
		fx.downloadGrant = vipModeGrant("10.0.0.10", nodestate.VIPModeBGP)
		withID := joinerPeering
		withID.RouterID = "10.0.0.21"
		opts.VIP = nodestate.VIP{BGP: true, BGPPeering: withID}
		if _, err := prepareControlPlaneJoin(context.Background(), opts, t.TempDir(), fx); err != nil {
			t.Fatalf("with spec.vip.bgp.routerID set the join goes ahead: %v", err)
		}
	})
}
