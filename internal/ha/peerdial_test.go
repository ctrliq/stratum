package ha

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// freePeerURL is a peer URL on 127.0.0.1 at a port nothing listens on.
func freePeerURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "https://" + addr
}

// shortPeerDialWait also answers the firewalld check, so no test runs the
// host's firewall-cmd.
func shortPeerDialWait(t *testing.T, d time.Duration) {
	t.Helper()
	oldWait, oldFirewalld := peerDialWait, firewalldRunning
	peerDialWait, firewalldRunning = d, func() bool { return true }
	t.Cleanup(func() { peerDialWait, firewalldRunning = oldWait, oldFirewalld })
}

func TestAwaitPeerDialReturnsOnceAMemberConnects(t *testing.T) {
	shortPeerDialWait(t, 10*time.Second)
	peer := freePeerURL(t)
	addr := strings.TrimPrefix(peer, "https://")
	go func() {
		for {
			c, err := net.Dial("tcp", addr)
			if err == nil {
				c.Close()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := awaitPeerDial(peer); err != nil {
		t.Fatalf("awaitPeerDial = %v after a member connected", err)
	}
}

// TestAwaitPeerDialFailsWhenNoMemberConnects: a peer port nothing reaches is
// a member that would stay a learner, so the error names the URL and how to
// open the port.
func TestAwaitPeerDialFailsWhenNoMemberConnects(t *testing.T) {
	shortPeerDialWait(t, 50*time.Millisecond)
	peer := freePeerURL(t)
	err := awaitPeerDial(peer)
	if err == nil {
		t.Fatal("awaitPeerDial = nil although no member connected")
	}
	for _, want := range []string{peer, "2379-2380/tcp", "firewalld is running", "Ports between nodes"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
}

// TestAwaitPeerDialFailsWhenThePortIsTaken: etcd cannot start on a port
// something else holds, so that fails the check too.
func TestAwaitPeerDialFailsWhenThePortIsTaken(t *testing.T) {
	shortPeerDialWait(t, 50*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	peer := "https://" + ln.Addr().String()
	if err := awaitPeerDial(peer); err == nil || !strings.Contains(err.Error(), peer) ||
		!strings.Contains(err.Error(), "stop whatever holds it") {
		t.Fatalf("awaitPeerDial = %v on a taken port, want an error naming %s and what to do", err, peer)
	}
}

func TestPeerPortAdviceSaysWhenFirewalldRuns(t *testing.T) {
	for _, running := range []bool{true, false} {
		got := PeerPortAdvice(running)
		if strings.Contains(got, "firewalld is running") != running {
			t.Errorf("firewalld running=%v, advice %q", running, got)
		}
	}
}

// TestJoinRemovesItsMemberWhenNoMemberReachesIt: a member the other members
// cannot reach stays a learner and blocks every later control-plane join, so
// the join removes it again and saves no state.
func TestJoinRemovesItsMemberWhenNoMemberReachesIt(t *testing.T) {
	joinFixture(t)
	cause := errors.New("no other control plane connected")
	r := &recordedJoin{listMembers: listedMembers(), failPeerDial: cause}
	_, err := prepareControlPlaneJoin(context.Background(), freshJoinOpts(), t.TempDir(), fakeJoinEffects(r))
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "removed again by ID") {
		t.Fatalf("join = %v, want the failed check and the member removed again", err)
	}
	if r.peerDialURL != "https://192.0.2.9:2380" {
		t.Errorf("waited on %q, want this node's peer URL https://192.0.2.9:2380", r.peerDialURL)
	}
	if r.removeByIDCalls != 1 || r.removeByIDID != intentMemberID {
		t.Errorf("removed by ID %d times (ID %d), want once, ID %d", r.removeByIDCalls, r.removeByIDID, intentMemberID)
	}
	if r.saved != nil || slices.Contains(r.order, "save state") {
		t.Error("saved node state for a member that was removed again")
	}
	if _, err := os.Stat(joinIntentPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kept the intent journal after removing the member: %v", err)
	}
}
