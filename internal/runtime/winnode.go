package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/version"
)

// WindowsRuntime is the containerd runtime handler a Windows node's pods run
// under: process-isolated Windows containers, started by the runhcs shim.
const (
	WindowsRuntime     = "runhcs-wcow-process"
	windowsRuntimeType = "io.containerd.runhcs.v1"
)

// WindowsSandboxImage is the pause image a Windows node's pod sandboxes start
// from: the upstream image, at the version build/images.txt pins, which
// carries a Windows variant. A Windows node pulls it when its first pod
// starts, through any mirror registries.yaml names for its registry: the
// payload carries no Windows image, since its base layers are Microsoft's and
// not Stratum's to redistribute. Stamped by the Makefile.
var WindowsSandboxImage = "registry.k8s.io/pause:unknown"

// WindowsContainerd is what a Windows node's containerd config is rendered
// from. Every field is a path or a name on the node.
type WindowsContainerd struct {
	// Root and State are containerd's persistent and runtime directories.
	Root, State string
	// Address is the named pipe containerd serves its API on.
	Address string
	// OptDir is where containerd looks for add-on binaries of its own.
	OptDir string
	// SandboxImage is the pause image every pod sandbox starts from.
	SandboxImage string
	// RegistryConfigPath is the certs.d directory holding each registry's
	// hosts.toml.
	RegistryConfigPath string
	// CNIBinDir holds the CNI plugins and CNIConfDir the network
	// configuration they are called with.
	CNIBinDir, CNIConfDir string
}

// RenderWindowsContainerd renders a Windows node's containerd config whole,
// rather than editing `containerd config default` as a Linux node does: the
// Windows defaults name host paths under C:\Program Files\containerd and the
// pipe a host containerd would serve, none of which Stratum may share.
func RenderWindowsContainerd(c WindowsContainerd) string {
	q := tomlString
	var b strings.Builder
	fmt.Fprintf(&b, "%s\nversion = %d\nroot = %s\nstate = %s\n\n", version.GeneratedMarker, handlersConfigVersion, q(c.Root), q(c.State))
	b.WriteString("[plugins]\n")
	fmt.Fprintf(&b, "  [plugins.'io.containerd.cri.v1.images']\n    snapshotter = 'windows'\n\n")
	fmt.Fprintf(&b, "    [plugins.'io.containerd.cri.v1.images'.pinned_images]\n      sandbox = %s\n\n", q(c.SandboxImage))
	fmt.Fprintf(&b, "    [plugins.'io.containerd.cri.v1.images'.registry]\n      config_path = %s\n\n", q(c.RegistryConfigPath))
	fmt.Fprintf(&b, "  [plugins.'io.containerd.cri.v1.runtime']\n")
	fmt.Fprintf(&b, "    [plugins.'io.containerd.cri.v1.runtime'.containerd]\n      default_runtime_name = %s\n\n", q(WindowsRuntime))
	fmt.Fprintf(&b, "      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes]\n")
	fmt.Fprintf(&b, "        [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.%s]\n          runtime_type = %s\n\n", WindowsRuntime, q(windowsRuntimeType))
	fmt.Fprintf(&b, "    [plugins.'io.containerd.cri.v1.runtime'.cni]\n      bin_dirs = [%s]\n      conf_dir = %s\n\n", q(c.CNIBinDir), q(c.CNIConfDir))
	fmt.Fprintf(&b, "  [plugins.'io.containerd.internal.v1.opt']\n    path = %s\n\n", q(c.OptDir))
	fmt.Fprintf(&b, "  [plugins.'io.containerd.server.v1.grpc']\n    address = %s\n\n", q(c.Address))
	fmt.Fprintf(&b, "  [plugins.'io.containerd.server.v1.ttrpc']\n    address = %s\n", q(c.Address+".ttrpc"))
	return b.String()
}

// tomlString renders s as a TOML string: a literal one, which keeps a Windows
// path's backslashes as they are, unless s holds the quote that would end it.
func tomlString(s string) string {
	if strings.ContainsAny(s, "'\n\r") {
		return strconv.Quote(s)
	}
	return "'" + s + "'"
}

// windowsContainerd is the node's own layout, as RenderWindowsContainerd takes
// it.
func windowsContainerd() WindowsContainerd {
	return WindowsContainerd{
		Root:               version.ContainerdRootDir,
		State:              version.ContainerdStateDir,
		Address:            version.ContainerdAddress,
		OptDir:             filepath.Join(version.DataDir, "containerd-opt"),
		SandboxImage:       WindowsSandboxImage,
		RegistryConfigPath: version.CertsDir,
		CNIBinDir:          version.BinDir,
		CNIConfDir:         version.WindowsCNIConfDir(),
	}
}

// ensureWindowsConfig writes a Windows node's containerd config and reports
// whether it changed the file. Like the Linux render it restarts nothing.
func ensureWindowsConfig() (bool, error) {
	cfg := version.ContainerdConfig
	want := RenderWindowsContainerd(windowsContainerd())
	if prev, err := os.ReadFile(cfg); err == nil && string(prev) == want {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		return false, err
	}
	if err := atomicfile.WriteFileWith(cfg, []byte(want), 0o644, atomicfileSeams()); err != nil {
		return errors.Is(err, atomicfile.ErrNotDurable), err
	}
	return true, nil
}

// WindowsKubelet is what a Windows node's kubelet.conf is rendered from.
type WindowsKubelet struct {
	// ClientCAFile is the bundle the kubelet verifies its API clients with.
	ClientCAFile string
	// ClusterDNS and ClusterDomain are the resolver and the domain pods get.
	ClusterDNS, ClusterDomain string
	// RuntimeEndpoint is containerd's CRI endpoint, an npipe:// URL.
	RuntimeEndpoint string
	// TLSCipherSuites is the comma-separated suites the kubelet serves with.
	TLSCipherSuites string
	// Taints are the taints the Node registers with, each key[=value]:Effect.
	Taints []string
}

// RenderWindowsKubelet renders a Windows node's kubelet.conf. It leaves out
// what only a Linux kubelet reads: the cgroup driver, the iptables chains,
// swap, and the static pod path, as a Windows node runs no control plane. A
// Windows node is a token-joined worker, so it always bootstraps its serving
// certificate and rotates its client certificate.
func RenderWindowsKubelet(k WindowsKubelet) (string, error) {
	taints, err := registerWithTaintsLine(k.Taints)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
authentication:
  anonymous: {enabled: false}
  webhook: {enabled: true}
  x509: {clientCAFile: %s}
authorization: {mode: Webhook}
clusterDNS: [%s]
clusterDomain: %q
containerRuntimeEndpoint: %s
cgroupsPerQOS: false
enforceNodeAllocatable: []
resolvConf: ""
readOnlyPort: 0
streamingConnectionIdleTimeout: 5m
eventRecordQPS: 5
tlsCipherSuites: [%s]
serverTLSBootstrap: true
rotateCertificates: true
%s`, yamlString(k.ClientCAFile), k.ClusterDNS, k.ClusterDomain, yamlString(k.RuntimeEndpoint), k.TLSCipherSuites, taints), nil
}

// yamlString renders s as a single-quoted YAML scalar, which keeps a Windows
// path's backslashes as they are.
func yamlString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// writeWindowsKubeletConfig renders kubelet.conf on a Windows node.
func writeWindowsKubeletConfig(st *nodestate.NodeState) error {
	if name := st.ProfileName(); name != "" {
		return fmt.Errorf("render kubelet.conf: profile %q: a Windows node runs no profile", name)
	}
	dnsIP, err := ClusterDNSIP(st)
	if err != nil {
		return err
	}
	if err := pki.EnsureKubeletClientBundle(); err != nil {
		return err
	}
	conf, err := RenderWindowsKubelet(WindowsKubelet{
		ClientCAFile:    pki.KubeletClientBundlePath(),
		ClusterDNS:      dnsIP,
		ClusterDomain:   st.Domain(),
		RuntimeEndpoint: version.ContainerdSock,
		TLSCipherSuites: version.TLSCipherSuites,
		Taints:          st.NodeTaints,
	})
	if err != nil {
		return fmt.Errorf("render kubelet.conf: %w; repair nodeTaints in %s", err, nodestate.StatePath())
	}
	return atomicfile.WriteFile(KubeletConfigPath(), []byte(conf), 0o600)
}

// WindowsKubeProxy is what a Windows node's kube-proxy.conf is rendered from.
type WindowsKubeProxy struct {
	// Kubeconfig is the credential kube-proxy reads the cluster with.
	Kubeconfig string
	// NodeName is the name the node registered under.
	NodeName string
	// ClusterCIDR is the cluster's IPv4 pod range.
	ClusterCIDR string
	// NetworkName is the HNS network the node's pods attach to.
	NetworkName string
}

// RenderWindowsKubeProxy renders a Windows node's kube-proxy.conf: the
// kernelspace proxier, which programs Services into the Host Networking
// Service's load balancer on the pod network.
func RenderWindowsKubeProxy(p WindowsKubeProxy) string {
	return fmt.Sprintf(`apiVersion: kubeproxy.config.k8s.io/v1alpha1
kind: KubeProxyConfiguration
clientConnection:
  kubeconfig: %s
mode: kernelspace
hostnameOverride: %s
clusterCIDR: %s
winkernel:
  networkName: %s
`, yamlString(p.Kubeconfig), yamlString(p.NodeName), yamlString(p.ClusterCIDR), yamlString(p.NetworkName))
}

// KubeProxyConfigPath is the kube-proxy.conf WriteWindowsKubeProxyConfig
// writes.
func KubeProxyConfigPath() string { return filepath.Join(version.K8sConfDir, "kube-proxy.conf") }

// WriteWindowsKubeProxyConfig renders kube-proxy.conf on a Windows node.
// kube-proxy runs with the kubelet's credential: a Windows node holds no
// other, and the cluster grants every node the proxier's role.
func WriteWindowsKubeProxyConfig(st *nodestate.NodeState, networkName string) error {
	netc, err := netcfg.WithDefaults(netcfg.IPv4Of(st.PodCIDR), netcfg.IPv4Of(st.ServiceCIDR))
	if err != nil {
		return fmt.Errorf("this node's saved pod and service ranges: %w", err)
	}
	conf := RenderWindowsKubeProxy(WindowsKubeProxy{
		Kubeconfig:  filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig"),
		NodeName:    st.NodeName(),
		ClusterCIDR: netc.PodCIDR,
		NetworkName: networkName,
	})
	if prev, err := os.ReadFile(KubeProxyConfigPath()); err == nil && string(prev) == conf {
		return nil
	}
	return atomicfile.WriteFile(KubeProxyConfigPath(), []byte(conf), 0o600)
}
