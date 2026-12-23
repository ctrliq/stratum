package mcp

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A restore waiting for its locks has to hear both a client that cancels its
// call and a server told to stop. The SDK does not pass the second on to a
// running handler by itself.
func TestSnapshotRestoreContextEnds(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		for _, stopServer := range []bool{false, true} {
			name := transport + "/client cancels"
			if stopServer {
				name = transport + "/server stops"
			}
			t.Run(name, func(t *testing.T) { testRestoreContextEnds(t, transport, stopServer) })
		}
	}
}

func testRestoreContextEnds(t *testing.T, transport string, stopServer bool) {
	fakeStratumHost(t)
	started, ended := make(chan struct{}), make(chan error, 1)
	withDestructiveDeps(t, func(deps *destructiveDeps) {
		deps.restoreLocalSeed = func(ctx context.Context, _ io.Writer, _ string) error {
			close(started)
			select {
			case <-ctx.Done():
				ended <- ctx.Err()
			case <-time.After(5 * time.Second):
				ended <- nil
			}
			return ctx.Err()
		}
	})

	serverCtx, stop := context.WithCancel(context.Background())
	defer stop()
	opts := Options{Transport: transport, Logger: discardLogger()}
	var clientTransport sdk.Transport
	if transport == "stdio" {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		swapStdio(t, inR, outW)
		clientTransport = &sdk.IOTransport{Reader: outR, Writer: inW}
	} else {
		opts.TokenFile, opts.Addr = tokenFile(t, testToken, 0o600), freePort(t)
		clientTransport = &sdk.StreamableClientTransport{Endpoint: "http://" + opts.Addr, HTTPClient: &http.Client{Transport: bearer{testToken}}}
	}

	srv := NewServer(opts)
	sdk.AddTool(srv, &sdk.Tool{Name: "snapshot_restore"}, SnapshotRestoreHandler())
	served := make(chan error, 1)
	go func() { served <- Serve(serverCtx, srv, opts) }()
	if transport == "http" {
		waitForListener(t, opts.Addr, served)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "0"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		_ = cs.Close()
		stop()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return")
		}
	}()

	callCtx, cancelCall := context.WithCancel(t.Context())
	defer cancelCall()
	go func() {
		_, _ = cs.CallTool(callCtx, &sdk.CallToolParams{Name: "snapshot_restore", Arguments: map[string]any{"snapshot": "/x.db"}})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the restore never started")
	}
	if stopServer {
		stop()
	} else {
		cancelCall()
	}
	if err := <-ended; err == nil {
		t.Error("the restore's context was not cancelled")
	}
}

func swapStdio(t *testing.T, in, out *os.File) {
	t.Helper()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, out
	t.Cleanup(func() { os.Stdin, os.Stdout = oldIn, oldOut })
}
