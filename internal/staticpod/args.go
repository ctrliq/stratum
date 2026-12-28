package staticpod

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ctrliq/stratum/internal/enginesettings"
	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/nodestate"
	stratumpki "github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/profile"
	"github.com/ctrliq/stratum/internal/version"
)

// The component argvs — flag for flag, CIS block included. Rendered from
// the persisted node state on every write, which preserves the supervisor's
// ArgsFn semantics: external surgery (`stratum snapshot rejoin/restore`)
// patches the state and the next Start/WriteAll renders the patched
// membership.

func etcdArgs(st *nodestate.NodeState) []string {
	pki := func(f string) string { return filepath.Join(version.PKIDir, f) }
	clientURL := nodestate.EtcdClientURL(st.NodeIP)
	peerURL := nodestate.EtcdPeerURL(st.NodeIP)
	return []string{
		"--name", st.EtcdName,
		"--data-dir", version.EtcdDataDir,
		"--listen-client-urls", fmt.Sprintf("https://127.0.0.1:%d,%s", version.EtcdClientPort, clientURL),
		"--advertise-client-urls", clientURL,
		"--listen-peer-urls", peerURL,
		"--initial-advertise-peer-urls", peerURL,
		"--initial-cluster", st.EtcdInitialCluster,
		"--initial-cluster-state", st.EtcdState,
		"--initial-cluster-token", version.EtcdClusterToken,
		// Plain-HTTP health endpoint on localhost for the liveness probe
		// (the client port requires a client cert).
		"--listen-metrics-urls", fmt.Sprintf("http://127.0.0.1:%d", version.EtcdMetricsPort),
		"--cert-file", pki("etcd.crt"), "--key-file", pki("etcd.key"),
		"--trusted-ca-file", pki("etcd-ca-bundle.crt"), "--client-cert-auth",
		"--peer-cert-file", pki("etcd.crt"), "--peer-key-file", pki("etcd.key"),
		"--peer-trusted-ca-file", pki("etcd-ca-bundle.crt"), "--peer-client-cert-auth",
		"--peer-cert-allowed-cn", stratumpki.EtcdCN,
	}
}

func apiserverArgs(st *nodestate.NodeState, p profile.Profile, pki func(string) string) []string {
	args := []string{
		"--advertise-address=" + st.NodeIP,
		fmt.Sprintf("--secure-port=%d", version.APIServerPort),
		fmt.Sprintf("--etcd-servers=https://127.0.0.1:%d", version.EtcdClientPort),
		"--etcd-cafile=" + pki("etcd-ca-bundle.crt"),
		"--etcd-certfile=" + pki("apiserver-etcd-client.crt"),
		"--etcd-keyfile=" + pki("apiserver-etcd-client.key"),
		"--client-ca-file=" + pki("ca-bundle.crt"),
		"--enable-bootstrap-token-auth=true",
		"--tls-cert-file=" + pki("apiserver.crt"), "--tls-private-key-file=" + pki("apiserver.key"),
		"--kubelet-client-certificate=" + pki("apiserver-kubelet-client.crt"),
		"--kubelet-client-key=" + pki("apiserver-kubelet-client.key"),
		"--kubelet-preferred-address-types=InternalIP,Hostname",
		"--service-account-key-file=" + pki("sa-bundle.pub"),
		"--service-account-signing-key-file=" + pki(signer("sa")+".key"),
		"--service-account-issuer=https://kubernetes.default.svc." + st.Domain(),
		"--api-audiences=https://kubernetes.default.svc." + st.Domain(),
		"--admission-control-config-file=" + version.AdmissionWebhookConfig(),
		"--authorization-mode=Node,RBAC", "--enable-admission-plugins=NodeRestriction",
		"--service-cluster-ip-range=" + st.ServiceCIDR,
		"--allow-privileged=true",
		"--profiling=false", "--request-timeout=300s", "--service-account-lookup=true",
		"--tls-cipher-suites=" + version.TLSCipherSuites,
		"--requestheader-client-ca-file=" + pki("front-proxy-ca-bundle.crt"),
		"--requestheader-allowed-names=front-proxy-client",
		"--requestheader-extra-headers-prefix=X-Remote-Extra-",
		"--requestheader-group-headers=X-Remote-Group",
		"--requestheader-username-headers=X-Remote-User",
		"--proxy-client-cert-file=" + pki("front-proxy-client.crt"),
		"--proxy-client-key-file=" + pki("front-proxy-client.key"),
	}
	// The node's profile contributes its flags here, in its order; then the
	// table's flags every render carries.
	args = append(args, p.APIServerArgs(version.ProfileLocations(pki))...)
	args = append(args, enginesettings.APIServerFlags(pki)...)
	return append(args, enginesettings.ArgvAnchor)
}

func cmArgs(st *nodestate.NodeState, pki, kc func(string) string) []string {
	args := []string{
		"--kubeconfig=" + kc("controller-manager.kubeconfig"),
		"--authentication-kubeconfig=" + kc("controller-manager.kubeconfig"),
		"--authorization-kubeconfig=" + kc("controller-manager.kubeconfig"),
		"--client-ca-file=" + pki("ca-bundle.crt"),
		"--cluster-signing-cert-file=" + pki(signer("ca")+".crt"), "--cluster-signing-key-file=" + pki(signer("ca")+".key"),
		fmt.Sprintf("--cluster-signing-duration=%dh", int(stratumpki.LeafValidity.Hours())),
		"--root-ca-file=" + pki("ca-bundle.crt"),
		"--service-account-private-key-file=" + pki(signer("sa")+".key"),
		"--use-service-account-credentials=true",
		// bootstrapsigner signs cluster-info so a joining node can authenticate it
		// before trusting the CA it carries. Off by default.
		version.ControllerManagerControllersFlag,
		"--profiling=false", "--bind-address=127.0.0.1",
		"--allocate-node-cidrs=true", "--cluster-cidr=" + st.PodCIDR,
	}
	if st.DualStack {
		args = append(args,
			fmt.Sprintf("--node-cidr-mask-size-ipv4=%d", netcfg.NodeCIDRMask),
			fmt.Sprintf("--node-cidr-mask-size-ipv6=%d", netcfg.NodeCIDRMaskV6))
	} else {
		args = append(args, fmt.Sprintf("--node-cidr-mask-size=%d", netcfg.NodeCIDRMask))
	}
	return args
}

func schedulerArgs() []string {
	kc := version.SchedulerKubeconfig()
	return []string{
		"--kubeconfig=" + kc,
		"--authentication-kubeconfig=" + kc,
		"--authorization-kubeconfig=" + kc,
		"--profiling=false", "--bind-address=127.0.0.1",
	}
}

// kubeVipArgs: one VIP for workers and kubectl alike (one mechanism, no
// per-worker proxy). Its kubeconfig points at the LOCAL apiserver — leader
// election through the VIP it manages would be circular.
func kubeVipArgs(st *nodestate.NodeState) []string {
	args := []string{
		"manager",
		"--address", st.VIP.Address,
		"--port", fmt.Sprint(version.APIServerPort),
		"--controlplane",
		"--leaderElection",
		"--prometheusHTTPServer", "", // no metrics listener; nothing scrapes it yet
		"--k8sConfigPath", version.KubeVipKubeconfig(),
	}
	if st.VIP.Peered() {
		return append(args, kubeVipBGPArgs(st)...)
	}
	// No --interface: kube-vip auto-detects the default-gateway interface and
	// monitors it. There is no flag for that — omitting it IS the flag.
	if st.VIP.Interface != "" {
		args = append(args, "--interface", st.VIP.Interface)
	}
	// BGP without peering is the state an earlier release wrote for
	// `bgp: true`; its argv is kept so an upgrade does not restart kube-vip.
	if st.VIP.BGP {
		args = append(args, "--bgp")
	} else {
		args = append(args, "--arp")
	}
	return args
}

// kubeVipBGPArgs announces the VIP over BGP from this node. Only the lease
// holder binds the VIP, on lo, and announces it as a /32. Peers are passed
// in kube-vip's address:asn:password:multihop:port form, with no password;
// --peerAddress is never used because it replaces the --bgppeers list.
func kubeVipBGPArgs(st *nodestate.NodeState) []string {
	b := st.VIP.BGPPeering
	routerID := b.RouterID
	if routerID == "" {
		routerID = st.NodeIP
	}
	peers := make([]string, 0, len(b.Peers))
	for _, p := range b.Peers {
		port := p.Port
		if port == 0 {
			port = 179
		}
		peers = append(peers, fmt.Sprintf("%s:%d::%t:%d", p.Address, p.ASN, p.Multihop, port))
	}
	args := []string{
		"--interface", "lo",
		"--bgp",
		"--localAS", fmt.Sprint(b.LocalASN),
		"--bgpRouterID", routerID,
		"--bgppeers", strings.Join(peers, ","),
	}
	if b.SourceAddress != "" {
		args = append(args, "--sourceIP", b.SourceAddress)
	}
	if b.HoldTime != 0 {
		args = append(args, "--bgpHoldTimer", fmt.Sprint(b.HoldTime))
	}
	if b.KeepaliveTime != 0 {
		args = append(args, "--bgpKeepAliveInterval", fmt.Sprint(b.KeepaliveTime))
	}
	return args
}
