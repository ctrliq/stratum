package winnet

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// nodePodCIDR returns a getter of the named Node's spec.podCIDR, read with
// the credential in the kubeconfig at path: the kubelet's, which may read
// Nodes. The file appears when the kubelet has bootstrapped, so it is read
// at each call.
func nodePodCIDR(kubeconfig, name string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return "", err
		}
		cfg.Timeout = 15 * time.Second
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return "", err
		}
		n, err := cs.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		return n.Spec.PodCIDR, nil
	}
}
