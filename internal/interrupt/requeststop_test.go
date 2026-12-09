package interrupt

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestRequestStopStopsAsASignalDoes(t *testing.T) {
	t.Cleanup(func() { requested, requestOnce = make(chan struct{}), sync.Once{} })
	ctx, stop := DerivedContext(context.Background())
	defer stop()
	if err := ctx.Err(); err != nil {
		t.Fatalf("stopped before any request: %v", err)
	}
	RequestStop()
	RequestStop()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("RequestStop did not stop the context")
	}
	if !ExpectedStop(ctx, ctx.Err()) {
		t.Fatalf("a requested stop is not the expected stop: cause %v", context.Cause(ctx))
	}
	later, stopLater := DerivedContext(context.Background())
	defer stopLater()
	select {
	case <-later.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a context made after RequestStop is not stopped")
	}
}
