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

// TestJoinReRunRemovesAnAdoptedMemberNoMemberReaches: a join whose check
// failed but whose member could not be removed tells the operator to re-run.
// The re-run adopts that member, so it must check again rather than start a
// learner the members still cannot reach.
func TestJoinReRunRemovesAnAdoptedMemberNoMemberReaches(t *testing.T) {
	joinFixture(t)
	dir := t.TempDir()
	cause := errors.New("no other control plane connected")
	r1 := &recordedJoin{listMembers: listedMembers(), failPeerDial: cause, quorumHeldErr: errors.New("no quorum")}
	if _, err := prepareControlPlaneJoin(context.Background(), freshJoinOpts(), dir, fakeJoinEffects(r1)); !errors.Is(err, cause) {
		t.Fatalf("first join = %v, want the failed check with the member kept", err)
	}
	r2 := &recordedJoin{listMembers: listedMembers(), failPeerDial: cause}
	_, err := prepareControlPlaneJoin(context.Background(), freshJoinOpts(), dir, fakeJoinEffects(r2))
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "removed again by ID") {
		t.Fatalf("re-run = %v, want the failed check and the adopted member removed again", err)
	}
	if r2.addCalls != 0 {
		t.Errorf("the re-run added a member %d times; it must adopt the recorded one", r2.addCalls)
	}
	if r2.removeByIDCalls != 1 || r2.removeByIDID != intentMemberID {
		t.Errorf("removed by ID %d times (ID %d), want once, ID %d", r2.removeByIDCalls, r2.removeByIDID, intentMemberID)
	}
	if r2.saved != nil || slices.Contains(r2.order, "save state") {
		t.Error("saved node state for an adopted member that was removed again")
	}
	if _, err := os.Stat(joinIntentPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kept the intent journal after removing the member: %v", err)
	}
}

// TestJoinReRunKeepsAMemberItsSavedStateRecords: a join that saved its state
// but stopped before etcd wrote its data resumes from the journal. If the
// members cannot reach it on that re-run, removing the member would leave a
// node.yaml that the next start refuses for lack of a WAL. So the re-run keeps
// the member and the journal, and says to open the ports and re-run.
func TestJoinReRunKeepsAMemberItsSavedStateRecords(t *testing.T) {
	joinFixture(t)
	dir := t.TempDir()
	r1 := &recordedJoin{listMembers: listedMembers()}
	if _, err := prepareControlPlaneJoin(context.Background(), freshJoinOpts(), dir, fakeJoinEffects(r1)); err != nil {
		t.Fatalf("first join = %v, want it to save its state", err)
	}
	// The fake save only records the state: publish it as the real one does.
	if err := saveJoinState(r1.saved); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("no other control plane connected")
	r2 := &recordedJoin{listMembers: listedMembers(), failPeerDial: cause}
	_, err := prepareControlPlaneJoin(context.Background(), freshJoinOpts(), dir, fakeJoinEffects(r2))
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "re-run `stratum up --join`") {
		t.Fatalf("re-run = %v, want the failed check and a re-run once the ports are open", err)
	}
	if r2.removeByIDCalls != 0 || r2.removeCalled {
		t.Errorf("removed the member its saved state records: by ID %d times, by peer URL %v", r2.removeByIDCalls, r2.removeCalled)
	}
	if _, err := os.Stat(joinIntentPath); err != nil {
		t.Errorf("dropped the journal the next re-run resumes from: %v", err)
	}
}
