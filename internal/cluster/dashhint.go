package cluster

import (
	"net"
	"strconv"

	"github.com/ctrliq/stratum/internal/version"
)

// dashboardHint is what a controller prints, once its node has registered,
// about reaching the in-cluster dashboard: its address and how to sign in.
// It names this node's own address rather than the VIP, since every node
// answers the NodePort. Nothing is printed while the dashboard is off.
func dashboardHint(cfg *ClusterConfig, nodeIP string) []string {
	if !cfg.DashboardEnabled() {
		return nil
	}
	s := cfg.DashboardSettings()
	if s.NodePort == 0 && s.PublicURL == "" {
		return append([]string{
			"dashboard: ClusterIP only; forward it to your machine with " +
				"`sudo " + version.StratumInstallPath + " kubectl -n stratum-dashboard port-forward svc/stratum-dashboard 8443:443` " +
				"and open https://localhost:8443",
		}, signInHint(s.TokenSecrets)...)
	}
	addr := s.PublicURL
	if addr == "" {
		host := nodeIP
		if host == "" {
			host = "<node address>"
		}
		addr = "https://" + net.JoinHostPort(host, strconv.Itoa(s.NodePort)) + " (any node's address works)"
	}
	return append([]string{"dashboard: " + addr}, signInHint(s.TokenSecrets)...)
}

// signInHint says where a sign-in token comes from. Without the stored tokens
// the cluster has no account to sign in with, so it also says how to make one.
func signInHint(tokenSecrets bool) []string {
	kubectl := "sudo " + version.StratumInstallPath + " kubectl "
	if tokenSecrets {
		return []string{"dashboard sign-in token: " + kubectl + "-n stratum-dashboard get secret " +
			"stratum-dashboard-admin-token -o jsonpath='{.data.token}' | base64 -d; echo"}
	}
	return []string{
		"dashboard admin account, once per cluster: " + kubectl + "-n kube-system create serviceaccount dashboard-admin && " +
			kubectl + "create clusterrolebinding dashboard-admin --clusterrole=cluster-admin --serviceaccount=kube-system:dashboard-admin",
		"dashboard sign-in token, valid for 8 hours: " + kubectl + "-n kube-system create token dashboard-admin --duration=8h",
	}
}
