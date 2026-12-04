package cli

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// nodeUpdaterRole is who a refused hold or release names as able to act.
const nodeUpdaterRole = "a user whose role updates Nodes, such as stratum:operator-l2"

// nodeGateNow is the time a release or hold is recorded at.
var nodeGateNow = time.Now

func newNodeCommand(cfg rootConfig) *cobra.Command {
	return newGroupCommand("node", "Hold a node behind the startup taint, or release it",
		newNodeReleaseCommand(cfg.nodeReleaseGuards), newNodeHoldCommand())
}

// oneNodeName takes exactly one node name and refuses an empty one, as an
// unset shell variable gives, before the command connects.
func oneNodeName(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return err
	}
	if strings.TrimSpace(args[0]) == "" {
		return errors.New("the node name is empty")
	}
	return nil
}

// kubectlHint is the `stratum kubectl` command for a follow-up step, on the
// kubeconfig the node command acted through, quoted for a shell. It names
// that kubeconfig, since stratum kubectl itself prefers this control plane's
// admin.conf to ~/.kube/config; "" leaves $KUBECONFIG to choose, as it did
// for the node command.
func kubectlHint(kubeconfig, args string) string {
	if kubeconfig == "" {
		return "stratum kubectl " + args
	}
	return "stratum kubectl --kubeconfig " + shellQuote(kubeconfig) + " " + args
}

// defaultActor is who a release or hold is recorded as without --by: the
// user who ran sudo, else the current user.
func defaultActor() string {
	if u := os.Getenv("SUDO_USER"); u != "" {
		return u
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

func newNodeReleaseCommand(guards []NodeReleaseGuard) *cobra.Command {
	var by, kubeconfig string
	var force bool
	cmd := &cobra.Command{
		Use:   "release <node>",
		Short: "Remove the " + k8sutil.UnverifiedTaint + " taint and record who verified the node",
		Long: "Removes the " + k8sutil.UnverifiedTaint + " taint from a node and records who released it, and when, in the\n" +
			k8sutil.VerifiedAnnotation + " annotation, and removes the " + k8sutil.HeldAnnotation + " and " + k8sutil.HeldReasonAnnotation + "\n" +
			"annotations, in one update. It refuses a node without the taint unless --force.\n" +
			"It acts through --kubeconfig, else $KUBECONFIG, else ~/.kube/config, else this control plane's\n" +
			"admin.conf, so the API server checks the person who runs it against their own role.\n" +
			"\n" +
			"A build may add a release guard, a check the node must pass first. release refuses a node the\n" +
			"guard refuses, and a node the guard could not check, without changing it. --force releases the\n" +
			"node anyway and records who overrode the guard, and when, in the " + k8sutil.ReleaseForcedAnnotation + "\n" +
			"annotation and what the guard said in the " + k8sutil.ReleaseForcedReasonAnnotation + " annotation;\n" +
			"a hold or a later release removes both. The guard reads through the same kubeconfig.",
		Args: oneNodeName,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := k8sutil.ValidateNodeGateActor(by); err != nil {
				return fmt.Errorf("--by: %w", err)
			}
			kubeconfig = callerKubeconfig(kubeconfig)
			cs, cfg, err := callerClient(kubeconfig)
			if err != nil {
				return err
			}
			base, overridden, err := guardNodeRelease(cmd.Context(), cs, cfg, guards, kubeconfig, args[0], force)
			if err != nil {
				return callerRefused(err, kubeconfig, nodeUpdaterRole)
			}
			var res k8sutil.ReleaseResult
			switch {
			case overridden != "":
				res, err = k8sutil.ForceReleaseNode(cmd.Context(), cs, args[0], *base, by, overridden, nodeGateNow())
			case base != nil:
				res, err = k8sutil.ReleaseNodeSince(cmd.Context(), cs, args[0], *base, by, force, nodeGateNow())
			default:
				res, err = k8sutil.ReleaseNode(cmd.Context(), cs, args[0], by, force, nodeGateNow())
			}
			if err != nil {
				if errors.Is(err, k8sutil.ErrNotHeld) {
					return fmt.Errorf("%w; pass --force to record it as verified anyway", err)
				}
				return callerRefused(err, kubeconfig, nodeUpdaterRole)
			}
			out := cmd.OutOrStdout()
			if res.Removed {
				fmt.Fprintf(out, "released %s: removed the %s taint (verified by %s)\n", args[0], k8sutil.UnverifiedTaint, by)
			} else {
				fmt.Fprintf(out, "recorded %s as verified by %s; it did not carry the %s taint\n", args[0], by, k8sutil.UnverifiedTaint)
			}
			if overridden != "" {
				fmt.Fprintf(out, "forced %s past the release guard, recorded in the %s annotation as overridden by %s: %s\n", args[0], k8sutil.ReleaseForcedAnnotation, by, overridden)
			}
			if res.Cordoned {
				fmt.Fprintf(out, "%s is still cordoned, as a drain leaves it: run `%s` once it is ready for workloads\n", args[0], kubectlHint(kubeconfig, "uncordon "+args[0]))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&by, "by", defaultActor(), "who verified the node, recorded in the "+k8sutil.VerifiedAnnotation+" annotation")
	cmd.Flags().BoolVar(&force, "force", false, "record the node as verified even when it does not carry the taint, and release it even when a release guard refuses it or cannot check it, which is recorded in the "+k8sutil.ReleaseForcedAnnotation+" annotation")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", callerKubeconfigUsage)
	return cmd
}

func newNodeHoldCommand() *cobra.Command {
	var by, reason, kubeconfig string
	cmd := &cobra.Command{
		Use:   "hold <node>",
		Short: "Add the " + k8sutil.UnverifiedTaint + " taint so new pods that do not tolerate it stay off the node",
		Long: "Adds the " + k8sutil.UnverifiedTaint + "=true:NoSchedule taint to a node, removes its " + k8sutil.VerifiedAnnotation + " annotation,\n" +
			"and records who held it and when in the " + k8sutil.HeldAnnotation + " annotation and why in the\n" +
			k8sutil.HeldReasonAnnotation + " annotation, in one update. Pods already running stay; drain the node to move\n" +
			"the evictable ones (DaemonSet and static pods stay). A drain also cordons it, which keeps a\n" +
			"burn-in job off too: after the maintenance, uncordon it while it is still held, run the burn-in,\n" +
			"then release it. It acts through --kubeconfig, else $KUBECONFIG, else ~/.kube/config, else this\n" +
			"control plane's admin.conf, so the API server checks the person who runs it against their own role.",
		Args: oneNodeName,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := k8sutil.ValidateNodeGateActor(by); err != nil {
				return fmt.Errorf("--by: %w", err)
			}
			if err := k8sutil.ValidateHoldReason(reason); err != nil {
				return fmt.Errorf("--reason: %w", err)
			}
			kubeconfig = callerKubeconfig(kubeconfig)
			cs, _, err := callerClient(kubeconfig)
			if err != nil {
				return err
			}
			if err := k8sutil.HoldNode(cmd.Context(), cs, args[0], by, reason, nodeGateNow()); err != nil {
				return callerRefused(err, kubeconfig, nodeUpdaterRole)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "held %s: new pods without a toleration for %s no longer schedule onto it, until `stratum node release %s`\n", args[0], k8sutil.UnverifiedTaint, args[0])
			fmt.Fprintf(out, "pods already running stay; run `%s` to move the evictable ones (DaemonSet and static pods stay), which also cordons it and keeps a burn-in job off: "+
				"after the maintenance, run `%s` while it is still held, run the burn-in, then release it\n",
				kubectlHint(kubeconfig, "drain "+args[0]+" --ignore-daemonsets"), kubectlHint(kubeconfig, "uncordon "+args[0]))
			fmt.Fprintln(out, "a drain refuses pods with emptyDir volumes, CoreDNS among them, and their data is lost when they move: "+
				"check it, and add --delete-emptydir-data only if losing it is acceptable")
			fmt.Fprintf(out, "CoreDNS has no PodDisruptionBudget: before the drain, check with `%s` that another replica, not Terminating, "+
				"is Running and Ready on another Ready node; on a single-node cluster, cluster DNS is down until you uncordon and release it, "+
				"since CoreDNS does not tolerate the hold\n",
				kubectlHint(kubeconfig, "-n kube-system get pods -l k8s-app=kube-dns -o wide"))
			return nil
		},
	}
	cmd.Flags().StringVar(&by, "by", defaultActor(), "who held the node, recorded in the "+k8sutil.HeldAnnotation+" annotation")
	cmd.Flags().StringVar(&reason, "reason", "", "why the node is held (required)")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", callerKubeconfigUsage)
	return cmd
}
