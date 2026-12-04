package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ctrliq/stratum/internal/version"
)

// callerKubeconfig is the kubeconfig a command that acts as the person who
// runs it goes through, so the API server checks that person against their
// own role, and an audit log names them: --kubeconfig, else $KUBECONFIG, else
// ~/.kube/config, else this control plane's admin.conf. It is "" when
// $KUBECONFIG is set, for the client and `stratum kubectl` to read it
// themselves. super-admin.conf, which RBAC does not check, is used only when
// --kubeconfig names it.
func callerKubeconfig(flag string) string {
	if flag != "" {
		return flag
	}
	if os.Getenv(clientcmd.RecommendedConfigPathEnvVar) != "" {
		return ""
	}
	if _, err := os.Stat(clientcmd.RecommendedHomeFile); !errors.Is(err, fs.ErrNotExist) {
		return clientcmd.RecommendedHomeFile
	}
	return version.AdminConf
}

// callerConfig is the client config of the kubeconfig callerKubeconfig chose.
func callerConfig(kubeconfig string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w; pass --kubeconfig or set KUBECONFIG to a kubeconfig of your own", err)
	}
	return cfg, nil
}

// callerClient is the client on the kubeconfig callerKubeconfig chose, with
// the config it was built from: the one load of that kubeconfig, which names
// the API server address, and which anything else that must act as the same
// person on the same cluster copies rather than loading the file again.
var callerClient = func(kubeconfig string) (kubernetes.Interface, *rest.Config, error) {
	cfg, err := callerConfig(kubeconfig)
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	return cs, cfg, err
}

// callerKubeconfigName is how a message names the kubeconfig callerKubeconfig
// chose.
func callerKubeconfigName(kubeconfig string) string {
	if kubeconfig == "" {
		return "$KUBECONFIG"
	}
	return kubeconfig
}

// callerRefused adds to the API server's refusal the kubeconfig the command
// acted through and how to act with a role that may, as callerRemedy words
// it. Any other error passes through as it came.
func callerRefused(err error, kubeconfig, role string) error {
	if remedy := callerRemedy(err, kubeconfig, role); remedy != "" {
		return fmt.Errorf("%w; %s", err, remedy)
	}
	return err
}

// callerRemedy is what to do about err when it is the API server refusing
// the person who ran the command, and "" for any other error: role names who
// can, and root reaches super-admin.conf only when RBAC itself is broken. A
// credential the API server does not accept, such as an expired certificate,
// is not a matter of role, so it gets its own remedy. It finds the refusal
// through any wrapping that keeps the error's type.
func callerRemedy(err error, kubeconfig, role string) string {
	switch {
	case apierrors.IsUnauthorized(err):
		return fmt.Sprintf("the API server did not accept the credentials in %s: renew an expired "+
			"certificate, or pass --kubeconfig with credentials this cluster accepts", callerKubeconfigName(kubeconfig))
	case apierrors.IsForbidden(err):
		return fmt.Sprintf("it acted through %s: pass --kubeconfig for %s, "+
			"or, if RBAC itself is broken, run it as root on a control plane with --kubeconfig %s",
			callerKubeconfigName(kubeconfig), role, version.SuperAdminConf())
	}
	return ""
}

// callerKubeconfigUsage is the help of the --kubeconfig flag callerKubeconfig
// reads.
var callerKubeconfigUsage = "kubeconfig to act through (default: $KUBECONFIG, else ~/.kube/config, else " + version.AdminConf + ")"
