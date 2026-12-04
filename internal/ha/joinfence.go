package ha

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/k8sutil"
)

// joinFencePolicy is the k8sutil.JoinFencePolicy admission policy and its
// binding as addons.RenderJoinFencePolicy ships them.
func joinFencePolicy() (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	return k8sutil.DecodeValidatingAdmissionPolicy(k8sutil.JoinFencePolicy, addons.RenderJoinFencePolicy())
}

// ensureJoinFencePolicy creates the join fence admission policy and its
// binding, or rewrites existing ones whose spec is not exactly the shipped
// one: an edited policy, or a binding that only warns or audits, would leave
// the lease rules of the stratum:certs-reader Role unconstrained.
func ensureJoinFencePolicy(ctx context.Context, cs kubernetes.Interface) error {
	want, wantBinding, err := joinFencePolicy()
	if err != nil {
		return err
	}
	return k8sutil.EnsureValidatingAdmissionPolicy(ctx, cs, want, wantBinding)
}

// awaitJoinFenceEnforcement is indirected for fake-client upload tests, which
// cannot model independent apiserver admission caches. The real admission
// boundary is also exercised with envtest.
var awaitJoinFenceEnforcement = waitJoinFenceEnforcement

// waitJoinFenceEnforcement probes each apiserver directly, without a VIP or
// service load balancer. RBAC and admission have separate informer caches:
// persisting a policy and binding does not make the new lease rights safe.
func waitJoinFenceEnforcement(ctx context.Context, cs kubernetes.Interface) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	transport, ok := cs.CoreV1().RESTClient().(*rest.RESTClient)
	if !ok || transport == nil {
		return fmt.Errorf("cannot verify join fence admission without an API transport")
	}
	want, _, err := joinFencePolicy()
	if err != nil {
		return err
	}
	// This validation was added with the metadata protections. Its exact
	// message proves that the current policy, not the older policy that only
	// checked holder/name/duration, is enforcing the binding's Deny action.
	message := want.Spec.Validations[1].Message
	probe := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "stratum-join-fence-probe-", Namespace: "kube-system", Finalizers: []string{"stratum.ciq.com/admission-probe"}},
	}
	var last error
	for {
		targets, err := joinFenceAPIServers(ctx, cs)
		if err != nil {
			last = err
		} else {
			last = nil
			for _, target := range targets {
				peer, err := kubernetes.NewForConfigAndClient(&rest.Config{Host: target}, transport.Client)
				if err != nil {
					return err
				}
				// Probe each group separately: a combined identity would match the
				// control-plane selector even while workers remain unprotected
				// through a legacy RoleBinding or a stale RBAC cache.
				for _, group := range []string{k8sutil.ControlPlaneBootstrapGroup, k8sutil.BootstrapGroup} {
					attempt, stop := context.WithTimeout(ctx, 5*time.Second)
					err = peer.CoordinationV1().RESTClient().Post().Namespace("kube-system").Resource("leases").
						Param("dryRun", metav1.DryRunAll).
						SetHeader("Impersonate-User", "system:bootstrap:stratum-fence-probe").
						SetHeader("Impersonate-Group", "system:masters", group).
						Body(probe).Do(attempt).Error()
					stop()
					// The masters group authorizes the probe before the token Role exists;
					// admission still matches the bootstrap group. A plain RBAC denial,
					// compile failure, or denial by another policy is not enforcement proof.
					if !k8sutil.JoinFenceDenied(err) || !strings.Contains(err.Error(), message) {
						last = fmt.Errorf("apiserver %s has not enforced the join fence metadata policy for %s (probe result: %v)", target, group, err)
						break
					}
				}
				if last != nil {
					break
				}
			}
			if last == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for join fence admission: %v: %w", last, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// joinFenceAPIServers lists, as URLs, every apiserver the kubernetes Service
// publishes. It keeps the ones that are not ready too, so the grant waits for
// every one of them to enforce the policy.
func joinFenceAPIServers(ctx context.Context, cs kubernetes.Interface) ([]string, error) {
	slice, err := cs.DiscoveryV1().EndpointSlices(metav1.NamespaceDefault).Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, port := range slice.Ports {
		if ptr.Deref(port.Name, "") != "https" || ptr.Deref(port.Protocol, "") != corev1.ProtocolTCP {
			continue
		}
		number := ptr.Deref(port.Port, 0)
		for _, endpoint := range slice.Endpoints {
			for _, address := range endpoint.Addresses {
				if net.ParseIP(address) == nil || number <= 0 || number > 65535 {
					return nil, fmt.Errorf("invalid apiserver endpoint %q:%d", address, number)
				}
				targets = append(targets, "https://"+net.JoinHostPort(address, strconv.Itoa(int(number))))
			}
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("the kubernetes Service publishes no API servers; cannot verify join fence admission")
	}
	return targets, nil
}
