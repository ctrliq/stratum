package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A host that cannot run a node is refused before the payload is staged: on
// Windows the check is also what takes the node's directories from whoever
// could have made them first, so nothing may be written ahead of it.
func TestRunUpRefusesAHostItsPreflightRefusesBeforeItStages(t *testing.T) {
	old := hostPreflight
	t.Cleanup(func() { hostPreflight = old })
	refusal := errors.New("the Windows Containers feature is not installed")
	hostPreflight = func() error { return refusal }

	stages, err := runUpWorkerJoinReal(t, runUpOptions{
		server: "https://10.80.0.2:6443", token: "abcdef.0123456789abcdef", caHash: "sha256:" + strings.Repeat("0", 64),
		nodeIP: "10.80.0.4",
	})
	if !errors.Is(err, refusal) {
		t.Fatalf("runUp = %v, want the host preflight's refusal", err)
	}
	if n := stages(); n != 0 {
		t.Errorf("the payload was staged %d times before the host was checked", n)
	}
}

func TestRunUpStagesOnAHostItsPreflightAccepts(t *testing.T) {
	old := hostPreflight
	t.Cleanup(func() { hostPreflight = old })
	checked := 0
	hostPreflight = func() error { checked++; return nil }

	stages, err := runUpWorkerJoinReal(t, runUpOptions{
		server: "https://10.80.0.2:6443", token: "abcdef.0123456789abcdef", caHash: "sha256:" + strings.Repeat("0", 64),
		nodeIP: "10.80.0.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked != 1 || stages() != 1 {
		t.Errorf("host preflight ran %d times and the payload staged %d times, want once each", checked, stages())
	}
}

// The up command runs under the host's service manager, which is what lets
// the Windows Service Control Manager start it and stop it.
func TestUpRunsUnderTheServiceManager(t *testing.T) {
	old := runUnderServiceManager
	t.Cleanup(func() { runUnderServiceManager = old })
	var order []string
	runUnderServiceManager = func(run func() error) error {
		order = append(order, "manager")
		return run()
	}
	want := errors.New("ran")
	run := underServiceManager(func(*cobra.Command, []string) error {
		order = append(order, "command")
		return want
	})
	if err := run(&cobra.Command{}, nil); !errors.Is(err, want) {
		t.Fatalf("the wrapped command returned %v, want its own error", err)
	}
	if strings.Join(order, ",") != "manager,command" {
		t.Errorf("order = %v, want the service manager around the command", order)
	}
}
