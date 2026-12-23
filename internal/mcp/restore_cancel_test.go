package mcp

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ctrliq/stratum/internal/upgrade"
)

// A restore waiting for its locks, its own or the one inside a rollback, has to
// hear both a client that cancels its call and a server told to stop. The SDK
// does not pass the second on to a running handler by itself.
func TestRestoreToolContextEnds(t *testing.T) {
	for _, tool := range []string{"snapshot_restore", "rollback"} {
		for _, transport := range []string{"stdio", "http"} {
			t.Run(tool+"/"+transport+"/client cancels", func(t *testing.T) { testRestoreContextEnds(t, tool, transport, false) })
			t.Run(tool+"/"+transport+"/server stops", func(t *testing.T) { testRestoreContextEnds(t, tool, transport, true) })
		}
	}
}

func testRestoreContextEnds(t *testing.T, tool, transport string, stopServer bool) {
	fakeStratumHost(t)
	started, ended := make(chan struct{}), make(chan error, 1)
	wait := func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			ended <- ctx.Err()
		case <-time.After(5 * time.Second):
			ended <- nil
		}
		return ctx.Err()
	}
	withDestructiveDeps(t, func(deps *destructiveDeps) {
		deps.restoreLocalSeed = func(ctx context.Context, _ io.Writer, _ string) error { return wait(ctx) }
		deps.rollbackNode = func(ctx context.Context, _ io.Writer, _ upgrade.RollbackOptions) error { return wait(ctx) }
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
	sdk.AddTool(srv, &sdk.Tool{Name: "rollback"}, RollbackHandler())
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
		args := map[string]any{"snapshot": "/x.db"}
		if tool == "rollback" {
			args = map[string]any{"etcd_snapshot": "/x.db"}
		}
		_, _ = cs.CallTool(callCtx, &sdk.CallToolParams{Name: tool, Arguments: args})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the tool never started")
	}
	if stopServer {
		stop()
	} else {
		cancelCall()
	}
	if err := <-ended; err == nil {
		t.Error("the operation's context was not cancelled")
	}
}

func swapStdio(t *testing.T, in, out *os.File) {
	t.Helper()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, out
	t.Cleanup(func() { os.Stdin, os.Stdout = oldIn, oldOut })
}
