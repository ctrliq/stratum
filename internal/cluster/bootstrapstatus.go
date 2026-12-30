package cluster

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

// The grace is two operator passes, so a request about to be answered or collected is not reported.
var (
	bootstrapStatusInterval            = 15 * time.Second
	bootstrapStatusGrace               = time.Minute
	bootstrapClient                    = k8sutil.BootstrapClient
	kubeletClientCertMissing           = k8sutil.KubeletClientCertMissing
	bootstrapStatusOut       io.Writer = os.Stderr
)

const (
	maxStatusTextLen = 512
	// A request's creator picks the reason code, so no advice to delete or approve comes without this.
	checkRequestFirst = " Before you delete or approve anything, check on a control plane that the request comes from this machine."
	statusDocsHint    = `See "If a worker's certificate request stays pending" in the installation guide.`
	// The operator can approve the last request left by itself, so with several none is deleted or approved.
	severalRequestsHint = ` Do not approve or delete any request for this node name yet: "Check a request before you approve it" in the installation guide has the safe order.`
)

func addBootstrapStatus(tasks *runGroup, node string) {
	if !kubeletClientCertMissing() {
		return
	}
	tasks.add("TLS bootstrap status", func(ctx context.Context) {
		reportBootstrapCSR(ctx, node)
		// The run group restarts a task that returns early; this one is done.
		<-ctx.Done()
	})
}

func reportBootstrapCSR(ctx context.Context, node string) {
	cs, tokenID, err := bootstrapClient()
	if err != nil {
		fmt.Fprintf(bootstrapStatusOut, "stratum: cannot check this node's certificate request: %s\n", cleanStatusText(err.Error()))
		return
	}
	firstSeen := map[string]time.Time{}
	var last string
	for kubeletClientCertMissing() {
		csrs, cutOff, err := k8sutil.OwnBootstrapCSRs(ctx, cs, tokenID, node)
		// The kubelet can install its certificate while the list is in flight.
		if ctx.Err() != nil || !kubeletClientCertMissing() {
			return
		}
		now := time.Now()
		aged := func(key string) bool {
			if _, ok := firstSeen[key]; !ok {
				firstSeen[key] = now
			}
			return now.Sub(firstSeen[key]) >= bootstrapStatusGrace
		}
		msg := bootstrapStatus(node, csrs, cutOff, err, aged)
		if msg != "" && msg != last {
			fmt.Fprintln(bootstrapStatusOut, msg)
		}
		last = msg
		select {
		case <-ctx.Done():
			return
		case <-time.After(bootstrapStatusInterval):
		}
	}
}

func bootstrapStatus(node string, csrs []k8sutil.BootstrapCSR, cutOff bool, err error, aged func(string) bool) string {
	switch {
	case apierrors.IsUnauthorized(err):
		return "stratum: this host's join token is no longer valid (it expired after its TTL or was deleted); join again with a new token."
	case err != nil:
		return "stratum: cannot list certificate signing requests to see why TLS bootstrap waits: " + cleanStatusText(err.Error()) + "; still checking"
	}
	var parts, unanswered, unaged []string
	var waiting []k8sutil.BootstrapCSR
	for _, c := range csrs {
		switch {
		case c.Decision == k8sutil.BootstrapCSRDenied:
			parts = append(parts, fmt.Sprintf("stratum: certificate request %s for node %s was denied: %s. Join again with a new token.",
				c.Name, node, cleanStatusText(c.Reason)))
		case c.Decision == k8sutil.BootstrapCSRFailed:
			parts = append(parts, fmt.Sprintf("stratum: certificate request %s for node %s was approved but the signer could not issue it: %s; "+
				"check kube-controller-manager and the cluster signing CA on the control planes.", c.Name, node, cleanStatusText(c.Reason)))
		case c.Decision == k8sutil.BootstrapCSRApproved:
			if aged(c.Name + "/approved") {
				parts = append(parts, fmt.Sprintf("stratum: certificate request %s for node %s from this join token was approved, "+
					"but this host has no certificate: another host may hold the name %s. If so, give this host a unique hostname "+
					"(hostnamectl set-hostname <new-name>), run stratum uninstall --yes, and join again with a new token. Before that, delete the old token: "+
					"see \"If the wrong request was approved\" in the installation guide."+uninstallNodeWarning(node), c.Name, node, node))
			}
		case c.Reason != "":
			waiting = append(waiting, c)
		case aged(c.Name + "/pending"):
			unanswered = append(unanswered, c.Name)
		default:
			unaged = append(unaged, c.Name)
		}
	}
	// This host's own request may be the one with no reason, so it is listed at once beside one that has.
	if len(waiting) > 0 {
		unanswered = append(unanswered, unaged...)
	}
	pending := len(waiting) + len(unanswered)
	several := pending > 0 && (cutOff || pending > 1 || slices.ContainsFunc(waiting, func(c k8sutil.BootstrapCSR) bool {
		return c.Code == k8sutil.NodeClientPendingClaimedByRequest
	}))
	// advice is what follows a pending request that is the only one for the name.
	advice := func(s string) string {
		if several {
			return ""
		}
		return s + " " + statusDocsHint
	}
	switch {
	case len(waiting) == 1:
		parts = append(parts, fmt.Sprintf("stratum: certificate request %s for node %s is waiting: %s.",
			waiting[0].Name, node, pendingReason(waiting[0].Code, node))+advice(pendingFix(waiting[0].Code, node, waiting[0].Name)))
	case len(waiting) > 1:
		var each []string
		for _, c := range waiting {
			each = append(each, fmt.Sprintf("%s (%s)", c.Name, pendingReason(c.Code, node)))
		}
		parts = append(parts, fmt.Sprintf("stratum: %d requests for node %s from this join token are waiting: %s.",
			len(waiting), node, strings.Join(each, "; ")))
	}
	if len(unanswered) > 0 {
		parts = append(parts, fmt.Sprintf("stratum: certificate request %s for node %s is waiting and the operator has not acted on it: "+
			"no control plane may be running the operator.", strings.Join(unanswered, ", "), node)+advice(""))
	}
	if several {
		parts[len(parts)-1] += severalRequestsHint
	}
	if cutOff {
		parts = append(parts, fmt.Sprintf("stratum: the certificate signing request list was cut off; cannot tell whether every request for node %s was seen.", node))
	} else if len(csrs) == 0 && aged("none") {
		parts = append(parts, fmt.Sprintf("stratum: no certificate request for node %s from this join token was found yet; still checking.", node))
	}
	return strings.Join(parts, "\n")
}

// Uninstall takes the Node name from saved state: on a duplicate host, the other host's Node.
func uninstallNodeWarning(node string) string {
	return fmt.Sprintf(" Stratum uninstall then prints kubectl delete node %s: do not run it, that Node belongs to the other host.", node)
}

// A request's creator can set its annotations, so a pending request prints only the sentences here and in pendingFix.
func pendingReason(code, node string) string {
	switch code {
	case k8sutil.NodeClientPendingRegistered:
		return fmt.Sprintf("node %s is already registered, and a join token cannot take over its identity", node)
	case k8sutil.NodeClientPendingClaimedByRequest:
		return "another certificate request claims node " + node
	case k8sutil.NodeClientPendingHeldByClaim:
		return fmt.Sprintf("node name %s is held by an earlier certificate", node)
	case k8sutil.NodeClientPendingTokenLookup:
		return "the operator could not look up the join token"
	}
	return "it has not been approved"
}

func pendingFix(code, node, csrs string) string {
	switch code {
	case k8sutil.NodeClientPendingRegistered:
		return fmt.Sprintf(checkRequestFirst+" If another host already uses the name %[1]s, give this host a unique hostname (hostnamectl set-hostname <new-name>), "+
			"run stratum uninstall --yes, join again, and delete %[2]s on a control plane (stratum kubectl delete csr %[2]s)."+uninstallNodeWarning(node)+
			" Approve it by hand only if it comes from this machine being re-provisioned, never to let a different host take the name %[1]s.", node, csrs)
	case k8sutil.NodeClientPendingHeldByClaim:
		return fmt.Sprintf(checkRequestFirst+" Only if this is the same machine re-provisioned and its old credential is unusable, delete ConfigMap "+
			"kube-system/%[2]s on a control plane and approve the request by hand; "+
			"if another host holds the name %[1]s, give this host a unique hostname (hostnamectl set-hostname <new-name>), "+
			"run stratum uninstall --yes, and join again.", node, k8sutil.NodeClientClaimName(node)) + uninstallNodeWarning(node)
	case k8sutil.NodeClientPendingTokenLookup:
		return " This is usually temporary; stratum keeps waiting."
	}
	// An unknown or missing code, as from an older operator.
	return fmt.Sprintf(" To see why, read it on a control plane (stratum kubectl describe csr %s); that text may not come from the operator.", csrs)
}

// Whoever can update a CSR writes this text, so it is printed as bounded, one-line data.
func cleanStatusText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxStatusTextLen {
		s = string(r[:maxStatusTextLen]) + "..."
	}
	return s
}
