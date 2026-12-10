package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/version"
)

func reexecTarget(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stratum")
	if err := os.WriteFile(p, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDelayedReExecAcceptsThenStopsAfterTheDelay(t *testing.T) {
	var stopped atomic.Bool
	done := make(chan struct{})
	s := &Supervisor{
		reexecArgv: []string{reexecTarget(t), "up", "--worker"},
		stopAll: func() {
			stopped.Store(true)
			close(done)
		},
	}
	accepted := false
	if err := s.requestReExec(func() { accepted = true }, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !accepted {
		t.Fatal("the request was not acknowledged")
	}
	if stopped.Load() || s.reexecRequested.Load() {
		t.Fatal("the components were stopped before the delay had passed")
	}
	if err := s.requestReExec(func() { t.Error("a second request was acknowledged") }, 0); err == nil {
		t.Error("a second request was taken while the first was on its way")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the components were never stopped")
	}
	if !s.reexecRequested.Load() {
		t.Error("the stop did not mark the re-exec as requested, so Run would not exec")
	}
}

func TestDelayedReExecIsRefusedWithoutATarget(t *testing.T) {
	s := &Supervisor{
		reexecArgv: []string{filepath.Join(t.TempDir(), "missing"), "up"},
		stopAll:    func() { t.Error("the components were stopped for a re-exec that cannot happen") },
	}
	if err := s.requestReExec(func() { t.Error("a request that cannot be carried out was acknowledged") }, time.Millisecond); err == nil {
		t.Fatal("a re-exec with no target to run was accepted")
	}
	if s.reexecPending.Load() {
		t.Error("a refused request left a re-exec pending, so the next would be refused too")
	}
	time.Sleep(20 * time.Millisecond)
}

func TestBuildRequestNamesTheSupervisorsBuild(t *testing.T) {
	saved := version.BuildID
	version.BuildID = "build-under-test"
	t.Cleanup(func() { version.BuildID = saved })
	sock := filepath.Join(shortSockDir(t), "s.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Supervisor{procs: map[string]*state{}}
	stop, err := s.serveControl(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	got, err := Build(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	if got != "build-under-test" {
		t.Errorf("Build = %q, want the build of the supervisor that answered", got)
	}
}
