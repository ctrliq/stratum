package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/version"
)

// stubTokenCaller points the token commands at fakes, on control plane cp1:
// caller is the cluster the caller's kubeconfig addresses, holding cp1 and a
// kube-system namespace of callerUID, and this node's own cluster has
// kube-system uid-prod. $KUBECONFIG and ~/.kube/config are absent. It reports
// the kubeconfig the command acted through.
func stubTokenCaller(t *testing.T, callerUID string) (caller *fake.Clientset, kubeconfig *string) {
	t.Helper()
	ns := func(uid string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)}}
	}
	caller = fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cp1"}}, ns(callerUID))
	local := fake.NewClientset(ns("uid-prod"))
	kubeconfig = new(string)

	oldConf, oldNet, oldPKI, oldHome := version.K8sConfDir, version.NetConfigPath, version.PKIDir, clientcmd.RecommendedHomeFile
	oldClient, oldLocal, oldName := callerClient, thisNodesCluster, tokenNodeName
	t.Cleanup(func() {
		version.K8sConfDir, version.NetConfigPath, version.PKIDir, clientcmd.RecommendedHomeFile = oldConf, oldNet, oldPKI, oldHome
		callerClient, thisNodesCluster, tokenNodeName = oldClient, oldLocal, oldName
	})
	version.K8sConfDir, version.PKIDir = t.TempDir(), t.TempDir()
	version.NetConfigPath = filepath.Join(t.TempDir(), "netconfig")
	clientcmd.RecommendedHomeFile = filepath.Join(t.TempDir(), ".kube", "config")
	t.Setenv(clientcmd.RecommendedConfigPathEnvVar, "")
	if err := nodestate.SaveState(&nodestate.NodeState{Role: "controller", NodeIP: "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	callerClient = func(path string) (kubernetes.Interface, *rest.Config, error) {
		*kubeconfig = path
		return caller, &rest.Config{Host: "https://10.9.9.9:6443"}, nil
	}
	thisNodesCluster = func() (kubernetes.Interface, string, error) { return local, "https://10.0.0.1:6443", nil }
	tokenNodeName = func() (string, error) { return "cp1", nil }
	return caller, kubeconfig
}

func runToken(args ...string) error {
	cmd := newTokenCommand(rootConfig{})
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.ExecuteContext(context.Background())
}

// writes lists the requests that changed the fake cluster.
func writes(cs *fake.Clientset) []string {
	var out []string
	for _, a := range cs.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			out = append(out, v+" "+a.GetResource().Resource)
		}
	}
	return out
}

// TestTokenCreateRefusesAKubeconfigForAnotherCluster: token create publishes
// this node's CA and certificates into the cluster the kubeconfig addresses,
// so a kubeconfig for another cluster, even one with a node of this node's
// name, is refused before the command writes anything there.
func TestTokenCreateRefusesAKubeconfigForAnotherCluster(t *testing.T) {
	caller, _ := stubTokenCaller(t, "uid-staging")
	err := runToken("create", "--server", "https://cp:6443", "--kubeconfig", "/root/staging.conf")
	if err == nil || !strings.Contains(err.Error(), "is not this node's cluster") || !strings.Contains(err.Error(), "/root/staging.conf") {
		t.Fatalf("token create = %v, want a refusal naming the kubeconfig", err)
	}
	if w := writes(caller); len(w) != 0 {
		t.Errorf("token create wrote %v into another cluster", w)
	}
}

// TestTokenCreateMintsAsTheCaller: token create takes the maintenance fence
// and mints through the caller's kubeconfig, admin.conf when the caller has
// none, and a refusal names that kubeconfig and the role that may mint.
func TestTokenCreateMintsAsTheCaller(t *testing.T) {
	for name, c := range map[string]struct{ flag, want string }{
		"--kubeconfig":    {flag: "/home/alice/l2.conf", want: "/home/alice/l2.conf"},
		"none of its own": {want: version.AdminConf},
	} {
		t.Run(name, func(t *testing.T) {
			caller, kubeconfig := stubTokenCaller(t, "uid-prod")
			caller.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New(`User "l2-alice" cannot create resource "secrets"`))
			})
			args := []string{"create", "--server", "https://cp:6443"}
			if c.flag != "" {
				args = append(args, "--kubeconfig", c.flag)
			}
			err := runToken(args...)
			if *kubeconfig != c.want {
				t.Errorf("token create acted through %q, want %q", *kubeconfig, c.want)
			}
			if !apierrors.IsForbidden(err) {
				t.Fatalf("token create = %v, want the API server's Forbidden", err)
			}
			for _, want := range []string{c.want, "cluster-admin", "--kubeconfig " + version.SuperAdminConf()} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("token create refused with %q, want it to name %s", err, want)
				}
			}
			w := strings.Join(writes(caller), ", ")
			if !strings.Contains(w, "create leases") || !strings.Contains(w, "create secrets") {
				t.Errorf("the caller's cluster saw %q, want the fence's leases and the token's Secret", w)
			}
		})
	}
}

// TestTokenListReadsAsTheCaller: token list reads the bootstrap tokens through
// the caller's kubeconfig, and a refusal names it and the role that may read.
func TestTokenListReadsAsTheCaller(t *testing.T) {
	caller, kubeconfig := stubTokenCaller(t, "uid-prod")
	if _, err := caller.CoreV1().Secrets("kube-system").Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-abcdef", Namespace: "kube-system"},
		Type:       corev1.SecretTypeBootstrapToken,
		Data:       map[string][]byte{"token-id": []byte("abcdef")},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = runToken("list", "--kubeconfig", "/home/carol/admin.conf") })
	if err != nil || !strings.Contains(out, "abcdef") {
		t.Fatalf("token list = %v, printed %q; want the token abcdef", err, out)
	}
	if *kubeconfig != "/home/carol/admin.conf" {
		t.Errorf("token list acted through %q, want /home/carol/admin.conf", *kubeconfig)
	}

	caller.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New(`User "bob" cannot list resource "secrets"`))
	})
	err = runToken("list", "--kubeconfig", "/home/bob/viewer.conf")
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "/home/bob/viewer.conf") || !strings.Contains(err.Error(), "cluster-admin") {
		t.Errorf("token list = %v, want the Forbidden naming the kubeconfig and cluster-admin", err)
	}
}
