package cli

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
)

func onWindows(t *testing.T) {
	t.Helper()
	old := hostOS
	hostOS = "windows"
	t.Cleanup(func() { hostOS = old })
}

func visibleCommands(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, c := range NewRootCommand().Commands() {
		if !c.Hidden {
			names = append(names, c.Name())
		}
	}
	slices.Sort(names)
	return names
}

func TestWindowsOffersOnlyTheWorkerCommands(t *testing.T) {
	onWindows(t)
	want := []string{"kubectl", "registry", "rollback", "stage", "up", "upgrade", "version", "which"}
	if got := visibleCommands(t); !slices.Equal(got, want) {
		t.Fatalf("commands on Windows = %v, want %v", got, want)
	}
}

func TestLinuxOffersEveryCommand(t *testing.T) {
	old := hostOS
	hostOS = "linux"
	t.Cleanup(func() { hostOS = old })
	got := visibleCommands(t)
	for _, name := range []string{"token", "certs", "snapshot", "operator", "etcdctl", "mcp", "node", "runtime"} {
		if !slices.Contains(got, name) {
			t.Errorf("command %q is missing on Linux; got %v", name, got)
		}
	}
}

func TestLinuxOnlyCommandsRefuseOnWindows(t *testing.T) {
	onWindows(t)
	for _, args := range [][]string{
		{"token", "create"},
		{"certs", "renew", "--all"},
		{"snapshot", "save"},
		{"operator"},
		{"runtime", "list"},
		{"node", "drain", "n1"},
		{"ha-repoint", "--server", "https://10.0.0.1:6443"},
		{"etcdctl", "member", "list"},
		{"mcp", "--transport", "stdio"},
	} {
		root := NewRootCommand()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		if err := root.Execute(); !errors.Is(err, errLinuxOnly) {
			t.Errorf("stratum %v on Windows = %v, want errLinuxOnly", args, err)
		}
	}
}

func TestUpNeedsWorkerOnWindows(t *testing.T) {
	onWindows(t)
	root := NewRootCommand()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"up"})
	if err := root.Execute(); !errors.Is(err, errLinuxOnly) {
		t.Fatalf("stratum up on Windows = %v, want errLinuxOnly", err)
	}
	if err := requireWorkerOnWindows(true); err != nil {
		t.Fatalf("a worker start on Windows was refused: %v", err)
	}
}

func TestUninstallRefusesOnWindowsAndSaysHowToRemoveTheNode(t *testing.T) {
	onWindows(t)
	root := NewRootCommand()
	root.SetArgs([]string{"uninstall", "--yes"})
	root.SilenceErrors, root.SilenceUsage = true, true
	err := root.Execute()
	if !errors.Is(err, errNoWindowsUninstall) {
		t.Fatalf("uninstall on Windows = %v; want errNoWindowsUninstall", err)
	}
	if !strings.Contains(err.Error(), "sc.exe delete stratum") {
		t.Errorf("the refusal does not say how to remove the service: %v", err)
	}
}
