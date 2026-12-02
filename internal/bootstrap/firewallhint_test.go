package bootstrap

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// dialErr is the error chain an http.Client returns when the dial itself
// fails: *url.Error, then *net.OpError, then *os.SyscallError.
func dialErr(errno syscall.Errno) error {
	return &url.Error{Op: "Get", URL: "https://10.0.2.15:6443/api/v1/namespaces/kube-public/configmaps/cluster-info", Err: &net.OpError{
		Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.0.2.15"), Port: 6443},
		Err: os.NewSyscallError("connect", errno),
	}}
}

func TestFirewallHint(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no route to host names the port", dialErr(syscall.EHOSTUNREACH), "may be blocking 6443/tcp"},
		{"connection refused", dialErr(syscall.ECONNREFUSED), ""},
		{"network unreachable", dialErr(syscall.ENETUNREACH), ""},
		{"client timeout", timeoutErr{}, ""},
		{"not a dial", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.EHOSTUNREACH)}, ""},
		{"no address", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, "may be blocking the API server port"},
		{"plain error", errors.New("boom"), ""},
	} {
		got := FirewallHint(tc.err)
		if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: FirewallHint = %q, want %q", tc.name, got, tc.want)
		}
		if tc.want != "" && !strings.Contains(got, `"Ports between nodes" in the Stratum installation docs`) {
			t.Errorf("%s: hint does not point at the docs: %q", tc.name, got)
		}
	}
}

func TestFirewallHintWholeLine(t *testing.T) {
	want := `; a firewall on the control plane or between the nodes may be blocking 6443/tcp, or the control plane is down: ` +
		`open the ports between nodes on both nodes ("Ports between nodes" in the Stratum installation docs), then run the join again`
	if got := FirewallHint(dialErr(syscall.EHOSTUNREACH)); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// droppedSYN stands in for a network whose firewall drops the SYN: the dial
// starts, as net.Dialer reports it to the request's trace, and never
// completes. startTrace false blocks before any connect starts, as a name
// lookup that never answers would.
func droppedSYN(t *testing.T, startTrace bool) {
	t.Helper()
	old := clusterInfoDial
	clusterInfoDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if tr := httptrace.ContextClientTrace(ctx); startTrace && tr != nil && tr.ConnectStart != nil {
			tr.ConnectStart(network, addr)
		}
		<-ctx.Done()
		return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
	}
	t.Cleanup(func() { clusterInfoDial = old })
}

func TestFirewallHintForADroppedConnect(t *testing.T) {
	droppedSYN(t, true)
	_, err := fetchClusterInfoData("https://10.0.2.15:6443", 100*time.Millisecond)
	if err == nil || !isTimeout(err) {
		t.Fatalf("want a timeout, got %v", err)
	}
	if h := FirewallHint(err); !strings.Contains(h, "may be blocking 6443/tcp") {
		t.Fatalf("a dropped connect got hint %q", h)
	}
	if !transientDialError(err) {
		t.Fatalf("the wrapped timeout is no longer retried: %v", err)
	}
}

func TestFirewallHintNotBeforeAConnectStarts(t *testing.T) {
	droppedSYN(t, false)
	_, err := fetchClusterInfoData("https://10.0.2.15:6443", 100*time.Millisecond)
	if err == nil || !isTimeout(err) {
		t.Fatalf("want a timeout, got %v", err)
	}
	if h := FirewallHint(err); h != "" {
		t.Fatalf("a timeout before any connect got hint %q", h)
	}
}

// A join whose every attempt is dropped ends with the hint.
func TestDiscoverDroppedConnectNamesTheBlockedPort(t *testing.T) {
	_, pin := makeCA(t)
	droppedSYN(t, true)
	oldBudget, oldInterval, oldFetch := reachWaitTimeout, reachWaitInterval, fetchTimeout
	reachWaitTimeout, reachWaitInterval, fetchTimeout = 300*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { reachWaitTimeout, reachWaitInterval, fetchTimeout = oldBudget, oldInterval, oldFetch })

	_, err := DiscoverCA("https://10.0.2.15:6443", testToken, pin)
	if err == nil || !strings.Contains(err.Error(), "still unreachable after") || !strings.Contains(err.Error(), "may be blocking 6443/tcp") {
		t.Fatalf("want the unreachable error with the hint, got %v", err)
	}
}

// A control plane that accepts the connection and never answers times out
// with the same client error as a dropped connect, but the connection came
// up, so it must get no firewall hint.
func TestFirewallHintNotForAServerThatAcceptsAndStalls(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	_, err = fetchClusterInfoData("https://"+ln.Addr().String(), 200*time.Millisecond)
	if err == nil || !isTimeout(err) {
		t.Fatalf("want a timeout from a stalled server, got %v", err)
	}
	if h := FirewallHint(err); h != "" {
		t.Fatalf("a stalled server got the firewall hint: %q", h)
	}
}

// The join's final error carries the hint when the last failure was
// "no route to host".
func TestDiscoverUnreachableNamesTheBlockedPort(t *testing.T) {
	_, pin := makeCA(t)
	oldBudget, oldInterval := reachWaitTimeout, reachWaitInterval
	reachWaitTimeout, reachWaitInterval = 50*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { reachWaitTimeout, reachWaitInterval = oldBudget, oldInterval })
	old := fetchClusterInfo
	fetchClusterInfo = func(string, time.Duration) (map[string]string, error) { return nil, dialErr(syscall.EHOSTUNREACH) }
	t.Cleanup(func() { fetchClusterInfo = old })

	_, err := DiscoverCA("https://10.0.2.15:6443", testToken, pin)
	if err == nil {
		t.Fatal("want an unreachable error")
	}
	for _, want := range []string{"connect: no route to host", "still unreachable after", "may be blocking 6443/tcp", "run the join again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if !errors.Is(err, syscall.EHOSTUNREACH) {
		t.Errorf("the hint broke the error chain: %v", err)
	}
}
