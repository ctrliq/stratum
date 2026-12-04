package k8sutil

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// The server URL in a refusal never carries the credentials a kubeconfig can
// embed in it.
func TestRedactHostDropsUserInfo(t *testing.T) {
	if got := redactHost("https://admin:s3cret@10.0.0.1:6443"); strings.Contains(got, "s3cret") || got != "https://10.0.0.1:6443" {
		t.Errorf("redactHost = %q", got)
	}
	if got := redactHost("https://10.0.0.1:6443"); got != "https://10.0.0.1:6443" {
		t.Errorf("redactHost changed a plain URL: %q", got)
	}
}

// TestRequireClusterOfNodeRedactsBothHosts: a refusal names the two clusters
// by their hosts, never with the user information either URL carries.
func TestRequireClusterOfNodeRedactsBothHosts(t *testing.T) {
	ns := func(uid string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)}}
	}
	local := fake.NewClientset(ns("uid-prod"))
	twin := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cp1"}}, ns("uid-staging"))
	err := RequireClusterOfNode(context.Background(), "cp1", twin, "the kubeconfig", "https://u:theirs@10.9.9.9:6443",
		local, "https://u:ours@10.0.0.1:6443", "re-point it")
	if err == nil || strings.Contains(err.Error(), "theirs") || strings.Contains(err.Error(), "ours") ||
		!strings.Contains(err.Error(), "https://10.9.9.9:6443") || !strings.Contains(err.Error(), "https://10.0.0.1:6443") {
		t.Fatalf("RequireClusterOfNode = %v, want a refusal naming both hosts without their user information", err)
	}
}
