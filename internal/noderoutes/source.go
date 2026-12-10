package noderoutes

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ctrliq/stratum/internal/addons"
)

// ErrNoCredential is what a Source returns while the node has no credential
// to read the cluster with: a worker's kubelet has not bootstrapped yet.
var ErrNoCredential = errors.New("this node has no kubelet credential yet")

// requestTimeout bounds each read of the cluster.
const requestTimeout = 15 * time.Second

// kubeconfigSource reads the cluster with the credential in a kubeconfig
// file: the kubelet's, which every node has and which may list Nodes.
type kubeconfigSource struct {
	path string
	cs   kubernetes.Interface
}

// KubeconfigSource is a Source that reads the cluster with the kubeconfig at
// path. The file need not exist yet: a worker's appears when its kubelet has
// bootstrapped.
func KubeconfigSource(path string) Source { return &kubeconfigSource{path: path} }

// client builds the clientset once it can, and keeps it. A failed read drops
// it, so a kubeconfig that was rewritten is read again.
func (s *kubeconfigSource) client() (kubernetes.Interface, error) {
	if s.cs != nil {
		return s.cs, nil
	}
	if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoCredential
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", s.path)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = requestTimeout
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	s.cs = cs
	return cs, nil
}

func (s *kubeconfigSource) Nodes(ctx context.Context, selector string) ([]Node, error) {
	cs, err := s.client()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// Resource version 0 is answered from the apiserver's cache: the routes
	// tolerate a list a moment old, and the read costs etcd nothing.
	list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: selector, ResourceVersion: "0"})
	if err != nil {
		s.cs = nil
		return nil, err
	}
	nodes := make([]Node, 0, len(list.Items))
	for _, n := range list.Items {
		nodes = append(nodes, FromNode(&n))
	}
	return nodes, nil
}

// Enabled reads the setting from its ConfigMap. A cluster without the
// ConfigMap has never set it, and the routes are on.
func (s *kubeconfigSource) Enabled(ctx context.Context) (bool, error) {
	cs, err := s.client()
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	cm, err := cs.CoreV1().ConfigMaps(addons.NodeRoutesNamespace).Get(ctx, addons.NodeRoutesName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		s.cs = nil
		return false, err
	}
	return addons.ParseNodeRoutes(cm.Data)
}

// FromNode is the part of n a route is derived from.
func FromNode(n *corev1.Node) Node {
	out := Node{Name: n.Name, Created: n.CreationTimestamp.Time, PodCIDRs: n.Spec.PodCIDRs}
	if len(out.PodCIDRs) == 0 && n.Spec.PodCIDR != "" {
		out.PodCIDRs = []string{n.Spec.PodCIDR}
	}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			out.InternalIPs = append(out.InternalIPs, a.Address)
		}
	}
	return out
}
