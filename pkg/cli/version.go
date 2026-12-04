package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/assets"
	"github.com/ctrliq/stratum/internal/comps"
	"github.com/ctrliq/stratum/internal/rtcheck"
	stratumruntime "github.com/ctrliq/stratum/internal/runtime"
	"github.com/ctrliq/stratum/internal/version"
)

func newVersionCommand(cfg rootConfig) *cobra.Command {
	var components, build, engine bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the release version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// The build ID, alone: the cluster upgrade reads it from the
			// staged binary to pin every node to that build.
			if build {
				fmt.Println(version.BuildID)
				return nil
			}
			// The engine release, alone: an upgrade reads it from the stratum
			// it backs up, so a rollback knows which build it restores. Not
			// the top line below, which an importer replaces with its own
			// product version. A build that is not a release's own says so
			// in a form that is not a release version: its stamp is the
			// release it would become, which it may not yet contain.
			if engine {
				if version.ReleaseBuild != "yes" {
					fmt.Println(version.StratumVersion + "+unreleased")
					return nil
				}
				fmt.Println(version.StratumVersion)
				return nil
			}
			fmt.Printf("%s %s/%s\n", cfg.displayVersion, runtime.GOOS, runtime.GOARCH)
			if !components {
				return nil
			}
			for _, c := range componentRows(cfg.components) {
				fmt.Printf("  %-14s %s\n", c[0], c[1])
			}
			fmt.Printf("  %-14s %s\n", "payload", describePayload())
			if w := runtimeMismatch(strings.TrimPrefix(version.ContainerdSock, "unix://"), filepath.Join(version.BinDir, "containerd")); w != "" {
				fmt.Println(w)
			}
			if w := supervisorMismatch(); w != "" {
				fmt.Println(w)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&components, "components", false, "also print the version of every embedded component")
	cmd.Flags().BoolVar(&build, "build", false, "print only this binary's build ID (the source it was built from)")
	_ = cmd.Flags().MarkHidden("build")
	cmd.Flags().BoolVar(&engine, "engine", false, "print only the engine release this binary is built from")
	_ = cmd.Flags().MarkHidden("engine")
	return cmd
}

// componentRows lists the name and version of every component `version
// --components` reports. The five components ComponentVersions names report
// the WithComponentVersions override when one is set (deprecated but still
// honored, field by field), otherwise the stamp internal/version carries. The
// rest have no override. Each reads the value the binary deploys from: the
// stamped image reference, or for Envoy the embedded Cilium manifest. Every
// image in build/images.txt is reported by one of these rows; a test holds the
// list to that. A
// component reads "unknown" only in a build linked without the engine's -X
// list.
func componentRows(override ComponentVersions) [][2]string {
	return [][2]string{
		{"kubernetes", strings.TrimPrefix(version.K8sVersion, "v")},
		{"containerd", cmp.Or(override.Containerd, version.ContainerdVersion, "unknown")},
		{"runc", cmp.Or(override.Runc, version.RuncVersion, "unknown")},
		{"etcd", strings.TrimPrefix(version.EtcdVersion, "v")},
		{"kube-vip", cmp.Or(override.KubeVip, version.KubeVipVersion, "unknown")},
		{"cilium", cmp.Or(override.Cilium, version.CiliumVersion, "unknown")},
		{"envoy", addons.EnvoyVersion()},
		{"coredns", cmp.Or(override.CoreDNS, version.CorednsVersion, "unknown")},
		{"local-path", cmp.Or(addons.LocalPathVersion, "unknown")},
		{"pause", imageTag(stratumruntime.SandboxImage)},
		{"busybox", imageTag(version.NsenterImage)},
		{"dashboard", imageTag(addons.DashImage)},
	}
}

// imageTag returns the tag of an image reference without a leading "v", or
// "unknown" when the reference has none.
func imageTag(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	i := strings.LastIndex(ref, ":")
	if i < 0 || i < strings.LastIndex(ref, "/") {
		return "unknown"
	}
	return cmp.Or(strings.TrimPrefix(ref[i+1:], "v"), "unknown")
}

// runtimeMismatch is the running-vs-disk check: on a node whose CRI
// socket is live, a warning when the runtime serving it is not the containerd
// installed on disk, "" otherwise. Silent when nothing serves the socket or
// either side cannot be read — this is a hint on a version listing, not a probe.
func runtimeMismatch(sock, bin string) string {
	if !sockLive(sock) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	installed, err := rtcheck.Installed(ctx, bin)
	if err != nil {
		return ""
	}
	serving, err := rtcheck.Serving(ctx, sock)
	if err != nil {
		return ""
	}
	return runtimeMismatchWarning(serving, installed, sock)
}

func runtimeMismatchWarning(serving, installed, sock string) string {
	if rtcheck.Same(serving, installed) {
		return ""
	}
	return fmt.Sprintf("WARN: containerd %s is installed but the runtime serving %s reports %s — another containerd, likely an orphan from an earlier run, holds the socket", installed, sock, serving)
}

// supervisorMismatch is the running-vs-installed check for the supervisor: a
// warning when the process serving the control socket does not run the
// installed stratum, "" otherwise. Silent when no supervisor answers or it
// cannot be read (the control socket is root-only), as runtimeMismatch is.
func supervisorMismatch() string {
	cur, err := runningSupervisor()
	if err != nil || !cur.Stale() {
		return ""
	}
	return supervisorMismatchWarning(cur)
}

func supervisorMismatchWarning(cur comps.RunningSupervisor) string {
	return fmt.Sprintf("WARN: the stratum supervisor (pid %d) runs %s, not the installed %s, so the processes it starts "+
		"get the previous build's arguments and paths until it restarts: restart `stratum up` on this node",
		cur.PID, cur.Exe, version.StratumInstallPath)
}

// runningSupervisor is comps.Supervisor, indirected for tests.
var runningSupervisor = comps.Supervisor

// describePayload reports whether this build carries embedded binaries,
// without extracting them — the one thing an operator wants to know before
// running a downloaded artifact.
func describePayload() string {
	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	names, err := assets.Names(exe)
	if errors.Is(err, assets.ErrNoPayload) {
		return "none — this build resolves components from the staging root or PATH"
	}
	if err != nil {
		return "unreadable: " + err.Error()
	}
	var bins, imgs []string
	for _, n := range names {
		if strings.HasPrefix(n, assets.BinDir+"/") {
			bins = append(bins, path.Base(n))
		} else {
			imgs = append(imgs, path.Base(n))
		}
	}
	return fmt.Sprintf("%d binaries + %d image archive(s) — airgap-complete (%s)",
		len(bins), len(imgs), strings.Join(bins, " "))
}
