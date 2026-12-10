package cli

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
)

// hostOS is runtime.GOOS, a var so a test can run the Windows command set
// on any host.
var hostOS = runtime.GOOS

// errLinuxOnly is what a command returns on a Windows node when it works
// only on a Linux node.
var errLinuxOnly = errors.New("runs on Linux nodes only")

// linuxOnly returns cmd unchanged on a Linux node. On a Windows node, where
// a node is always a worker, it returns a hidden command of the same name
// that refuses with errLinuxOnly whatever its arguments.
func linuxOnly(cmd *cobra.Command) *cobra.Command {
	if hostOS != "windows" {
		return cmd
	}
	name := cmd.Name()
	return &cobra.Command{
		Use:                name,
		Short:              cmd.Short,
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(*cobra.Command, []string) error {
			return fmt.Errorf("stratum %s: %w; a Windows node is a worker", name, errLinuxOnly)
		},
	}
}

// requireWorkerOnWindows refuses a control-plane start on a Windows node.
func requireWorkerOnWindows(worker bool) error {
	if hostOS == "windows" && !worker {
		return fmt.Errorf("stratum up: a control plane %w; a Windows node joins as a worker: pass --worker with --server and --token", errLinuxOnly)
	}
	return nil
}

// errNoWindowsUninstall is what uninstall returns on a Windows node, where it
// cannot remove the service that would start the node again at boot.
var errNoWindowsUninstall = errors.New("stratum uninstall: not available on a Windows node; " +
	"to remove the node, run `sc.exe stop stratum` and `sc.exe delete stratum`, " +
	"delete the stratum-* rules from Windows Firewall, and remove C:\\ProgramData\\stratum")

// noWindowsUninstall returns cmd unchanged on a Linux node and a command
// that refuses with errNoWindowsUninstall on a Windows node.
func noWindowsUninstall(cmd *cobra.Command) *cobra.Command {
	if hostOS != "windows" {
		return cmd
	}
	return &cobra.Command{
		Use:                cmd.Name(),
		Short:              cmd.Short,
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE:               func(*cobra.Command, []string) error { return errNoWindowsUninstall },
	}
}
