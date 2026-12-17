package k8sutil

import (
	"context"
	"fmt"
	"net/url"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// RequireClusterOfNode refuses the cluster cs addresses, at host, unless it is
// the one local addresses at localHost: the same kube-system namespace, by
// UID, and a Node registered as node. A Node name alone is not proof, since
// hostnames repeat across clusters. A refusal calls the cluster the one
// credential addresses, names both hosts without any user information they
// carry, and ends with remediation, how to re-point that credential.
func RequireClusterOfNode(ctx context.Context, node string, cs kubernetes.Interface, credential, host string, local kubernetes.Interface, localHost, remediation string) error {
	host, localHost = redactHost(host), redactHost(localHost)
	if _, err := cs.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("this node, %s, is not in the cluster %s addresses (%s); this "+
				"node's cluster is at %s. A cluster-wide operation runs only on this node's own cluster: "+
				"%s", node, credential, host, localHost, remediation)
		}
		return fmt.Errorf("find this node, %s, in the cluster %s addresses (%s): %w", node, credential, host, err)
	}
	theirs, err := cs.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read kube-system in the cluster %s addresses (%s), to check it is "+
			"this node's cluster: %w", credential, host, err)
	}
	ours, err := local.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read kube-system in this node's own cluster (%s): %w", localHost, err)
	}
	if theirs.UID != ours.UID {
		return fmt.Errorf("the cluster %s addresses (%s) is not this node's cluster (%s), "+
			"though both have a node named %s: a cluster-wide operation runs only on this node's own "+
			"cluster; %s", credential, host, localHost, node, remediation)
	}
	return nil
}

// AdminCluster is this node's own cluster, through its internal admin
// kubeconfig, with the address it serves on: the reference
// RequireClusterOfNode checks another credential against.
func AdminCluster() (kubernetes.Interface, string, error) {
	cfg, err := AdminRESTConfig()
	if err != nil {
		return nil, "", err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	return cs, cfg.Host, nil
}

// redactHost is a server URL without any user information it carries.
func redactHost(host string) string {
	u, err := url.Parse(host)
	if err != nil || u.User == nil {
		return host
	}
	u.User = nil
	return u.String()
}
