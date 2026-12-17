package ha

import (
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/version"
)

// peerDialWait bounds how long a join waits for another member to connect to
// its etcd peer port. Members dial a new member within a second of applying
// its add and retry until they connect. A var so a test need not wait.
var peerDialWait = 30 * time.Second

// firewalldRunning words the advice awaitPeerDial gives; a var so a test
// can answer it without the host's firewall-cmd.
var firewalldRunning = host.FirewalldRunning

// awaitPeerDial listens on this node's etcd peer address until a connection
// arrives or peerDialWait ends. Every member dials a member as soon as it
// applies the member's add, so no connection means the members cannot reach
// this node's peer port: its etcd would start as a learner that never catches
// up, and no other control plane could join while it waits. The listener is
// closed before etcd starts on the port.
func awaitPeerDial(peerURL string) error {
	h, port, err := peerHostPort(peerURL)
	if err != nil {
		return fmt.Errorf("read this node's etcd peer URL %s: %w", peerURL, err)
	}
	addr, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(h, port))
	if err != nil {
		return fmt.Errorf("resolve this node's etcd peer URL %s: %w", peerURL, err)
	}
	ln, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on this node's etcd peer URL %s: %w; etcd needs that port, so stop whatever holds it", peerURL, err)
	}
	defer ln.Close()
	if err := ln.SetDeadline(time.Now().Add(peerDialWait)); err != nil {
		return fmt.Errorf("wait for the other control planes on %s: %w", peerURL, err)
	}
	conn, err := ln.Accept()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("no other control plane connected to this node's etcd peer URL %s within %v, "+
			"so this node's etcd could never catch up: %s", peerURL, peerDialWait, PeerPortAdvice(firewalldRunning()))
	}
	if err != nil {
		return fmt.Errorf("wait for the other control planes on %s: %w", peerURL, err)
	}
	conn.Close()
	return nil
}

// PeerPortAdvice says how to let the other control planes reach this node's
// etcd peer port, the usual reason a joined member stays a learner.
func PeerPortAdvice(firewalldRunning bool) string {
	firewall := "this node's firewall"
	if firewalldRunning {
		firewall += " (firewalld is running here)"
	}
	return fmt.Sprintf("open %d-%d/tcp to the other control planes in %s and in any network firewall between them; "+
		"\"Ports between nodes\" in the Stratum installation docs lists every port a node needs",
		version.EtcdClientPort, version.EtcdPeerPort, firewall)
}
