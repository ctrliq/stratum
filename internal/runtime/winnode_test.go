package runtime

import (
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/version"
)

func windowsContainerdFixture() WindowsContainerd {
	return WindowsContainerd{
		Root:               `C:\ProgramData\stratum\data\containerd`,
		State:              `C:\ProgramData\stratum\run\containerd`,
		Address:            `\\.\pipe\stratum-containerd`,
		OptDir:             `C:\ProgramData\stratum\data\containerd-opt`,
		SandboxImage:       "registry.example/stratum/pause:test",
		RegistryConfigPath: `C:\ProgramData\stratum\etc\containerd\certs.d`,
		CNIBinDir:          `C:\ProgramData\stratum\data\bin`,
		CNIConfDir:         `C:\ProgramData\stratum\data\cni\net.d`,
	}
}

func TestWindowsContainerdConfigReadsAsContainerdReadsIt(t *testing.T) {
	in := windowsContainerdFixture()
	var cfg struct {
		Version int                       `toml:"version"`
		Root    string                    `toml:"root"`
		State   string                    `toml:"state"`
		Imports []string                  `toml:"imports"`
		Plugins map[string]toml.Primitive `toml:"plugins"`
	}
	md, err := toml.Decode(RenderWindowsContainerd(in), &cfg)
	if err != nil {
		t.Fatalf("the rendered config does not parse: %v", err)
	}
	if cfg.Version != handlersConfigVersion || cfg.Root != in.Root || cfg.State != in.State {
		t.Errorf("version, root, state = %d, %q, %q; want %d, %q, %q", cfg.Version, cfg.Root, cfg.State, handlersConfigVersion, in.Root, in.State)
	}
	if len(cfg.Imports) != 0 {
		t.Errorf("imports = %v, want none: a Windows node shares no conf.d with a host containerd", cfg.Imports)
	}

	var images struct {
		Snapshotter  string `toml:"snapshotter"`
		PinnedImages struct {
			Sandbox string `toml:"sandbox"`
		} `toml:"pinned_images"`
		Registry struct {
			ConfigPath string `toml:"config_path"`
		} `toml:"registry"`
	}
	decodePlugin(t, md, cfg.Plugins, "io.containerd.cri.v1.images", &images)
	if images.Snapshotter != "windows" {
		t.Errorf("snapshotter = %q, want windows", images.Snapshotter)
	}
	if images.PinnedImages.Sandbox != in.SandboxImage {
		t.Errorf("sandbox image = %q, want %q", images.PinnedImages.Sandbox, in.SandboxImage)
	}
	if images.Registry.ConfigPath != in.RegistryConfigPath {
		t.Errorf("registry config_path = %q, want %q", images.Registry.ConfigPath, in.RegistryConfigPath)
	}

	var cri struct {
		Containerd struct {
			DefaultRuntimeName string `toml:"default_runtime_name"`
			Runtimes           map[string]struct {
				RuntimeType string `toml:"runtime_type"`
			} `toml:"runtimes"`
		} `toml:"containerd"`
		CNI struct {
			BinDirs []string `toml:"bin_dirs"`
			ConfDir string   `toml:"conf_dir"`
		} `toml:"cni"`
	}
	decodePlugin(t, md, cfg.Plugins, "io.containerd.cri.v1.runtime", &cri)
	if cri.Containerd.DefaultRuntimeName != "runhcs-wcow-process" {
		t.Errorf("default runtime = %q, want runhcs-wcow-process", cri.Containerd.DefaultRuntimeName)
	}
	if got := cri.Containerd.Runtimes["runhcs-wcow-process"].RuntimeType; got != "io.containerd.runhcs.v1" {
		t.Errorf("runhcs-wcow-process runtime_type = %q, want io.containerd.runhcs.v1", got)
	}
	if len(cri.Containerd.Runtimes) != 1 {
		t.Errorf("runtimes = %v, want only runhcs-wcow-process", cri.Containerd.Runtimes)
	}
	if len(cri.CNI.BinDirs) != 1 || cri.CNI.BinDirs[0] != in.CNIBinDir || cri.CNI.ConfDir != in.CNIConfDir {
		t.Errorf("cni bin_dirs, conf_dir = %v, %q; want [%q], %q", cri.CNI.BinDirs, cri.CNI.ConfDir, in.CNIBinDir, in.CNIConfDir)
	}

	for plugin, want := range map[string]string{
		"io.containerd.server.v1.grpc":  in.Address,
		"io.containerd.server.v1.ttrpc": in.Address + ".ttrpc",
	} {
		var server struct {
			Address string `toml:"address"`
		}
		decodePlugin(t, md, cfg.Plugins, plugin, &server)
		if server.Address != want {
			t.Errorf("%s address = %q, want %q", plugin, server.Address, want)
		}
	}
	var opt struct {
		Path string `toml:"path"`
	}
	decodePlugin(t, md, cfg.Plugins, "io.containerd.internal.v1.opt", &opt)
	if opt.Path != in.OptDir {
		t.Errorf("opt path = %q, want %q", opt.Path, in.OptDir)
	}
}

func decodePlugin(t *testing.T, md toml.MetaData, plugins map[string]toml.Primitive, name string, into any) {
	t.Helper()
	p, ok := plugins[name]
	if !ok {
		t.Fatalf("the rendered config has no %s plugin table", name)
	}
	if err := md.PrimitiveDecode(p, into); err != nil {
		t.Fatalf("decode the %s plugin table: %v", name, err)
	}
}

// The key names are the ones the pinned containerd writes in its own default
// config, so a key containerd renamed is caught here, not on a node.
func TestWindowsContainerdConfigUsesThePinnedContainerdsKeys(t *testing.T) {
	def := containerdDefault(t)
	for _, key := range []string{
		"[plugins.'io.containerd.cri.v1.images'.pinned_images]", "sandbox = ",
		"[plugins.'io.containerd.cri.v1.images'.registry]", "config_path = ",
		"[plugins.'io.containerd.cri.v1.runtime'.containerd]", "default_runtime_name = ",
		"[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes]", "runtime_type = ",
		"[plugins.'io.containerd.cri.v1.runtime'.cni]", "bin_dirs = ", "conf_dir = ",
		"[plugins.'io.containerd.internal.v1.opt']", "path = ",
		"[plugins.'io.containerd.server.v1.grpc']", "address = ",
		"[plugins.'io.containerd.server.v1.ttrpc']",
		"snapshotter = ",
	} {
		if !strings.Contains(def, key) {
			t.Errorf("containerd's default config has no %q: the Windows render names a key containerd does not read", key)
		}
	}
	rendered := RenderWindowsContainerd(windowsContainerdFixture())
	for _, line := range strings.Split(rendered, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "version") {
			continue
		}
		key := line
		if i := strings.Index(line, " = "); i >= 0 {
			key = line[:i+3]
		}
		if strings.Contains(key, ".runtimes.") {
			continue
		}
		if !strings.Contains(def, key) {
			t.Errorf("the Windows render writes %q, which containerd's default config does not carry", key)
		}
	}
}

func TestTOMLStringKeepsAWindowsPathLiteral(t *testing.T) {
	for in, want := range map[string]string{
		`C:\ProgramData\stratum`: `'C:\ProgramData\stratum'`,
		`C:\it's`:                `"C:\\it's"`,
	} {
		if got := tomlString(in); got != want {
			t.Errorf("tomlString(%q) = %s, want %s", in, got, want)
		}
		var v struct{ P string }
		if _, err := toml.Decode("P = "+tomlString(in), &v); err != nil || v.P != in {
			t.Errorf("tomlString(%q) reads back as %q (%v)", in, v.P, err)
		}
	}
}

func windowsKubeletFixture() WindowsKubelet {
	return WindowsKubelet{
		ClientCAFile:    `C:\ProgramData\stratum\data\pki\kubelet-client-ca-bundle.crt`,
		ClusterDNS:      "10.96.0.10",
		ClusterDomain:   "cluster.local",
		RuntimeEndpoint: "npipe:////./pipe/stratum-containerd",
		TLSCipherSuites: "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
	}
}

func TestWindowsKubeletConfigReadsAsTheKubeletReadsIt(t *testing.T) {
	in := windowsKubeletFixture()
	in.Taints = []string{"os=windows:NoSchedule"}
	out, err := RenderWindowsKubelet(in)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := yaml.UnmarshalStrict([]byte(out), &cfg); err != nil {
		t.Fatalf("the rendered kubelet.conf does not parse: %v\n%s", err, out)
	}
	x509 := cfg["authentication"].(map[string]any)["x509"].(map[string]any)
	if got := x509["clientCAFile"]; got != in.ClientCAFile {
		t.Errorf("clientCAFile = %q, want %q", got, in.ClientCAFile)
	}
	if got := cfg["authentication"].(map[string]any)["anonymous"].(map[string]any)["enabled"]; got != false {
		t.Errorf("anonymous auth enabled = %v, want false", got)
	}
	if got := cfg["authorization"].(map[string]any)["mode"]; got != "Webhook" {
		t.Errorf("authorization mode = %v, want Webhook", got)
	}
	for key, want := range map[string]any{
		"kind":                     "KubeletConfiguration",
		"clusterDomain":            "cluster.local",
		"containerRuntimeEndpoint": "npipe:////./pipe/stratum-containerd",
		"resolvConf":               "",
		"cgroupsPerQOS":            false,
		"rotateCertificates":       true,
		"serverTLSBootstrap":       true,
		"readOnlyPort":             float64(0),
	} {
		if got, ok := cfg[key]; !ok || got != want {
			t.Errorf("%s = %#v (set: %t), want %#v", key, got, ok, want)
		}
	}
	if dns := cfg["clusterDNS"].([]any); len(dns) != 1 || dns[0] != "10.96.0.10" {
		t.Errorf("clusterDNS = %v, want [10.96.0.10]", dns)
	}
	if ena, ok := cfg["enforceNodeAllocatable"].([]any); !ok || len(ena) != 0 {
		t.Errorf("enforceNodeAllocatable = %#v, want an empty list", cfg["enforceNodeAllocatable"])
	}
	if suites := cfg["tlsCipherSuites"].([]any); len(suites) != 2 {
		t.Errorf("tlsCipherSuites = %v, want the two given", suites)
	}
	taints := cfg["registerWithTaints"].([]any)
	if len(taints) != 1 || taints[0].(map[string]any)["key"] != "os" || taints[0].(map[string]any)["effect"] != "NoSchedule" {
		t.Errorf("registerWithTaints = %v, want os=windows:NoSchedule", taints)
	}
	for _, linuxOnly := range []string{"cgroupDriver", "staticPodPath", "makeIPTablesUtilChains", "failSwapOn", "podInfraContainerImage", "tlsCertFile", "tlsPrivateKeyFile"} {
		if _, ok := cfg[linuxOnly]; ok {
			t.Errorf("the Windows kubelet.conf sets %s, which a Windows kubelet does not use", linuxOnly)
		}
	}
}

func TestWindowsKubeletConfigWithoutTaintsRegistersNone(t *testing.T) {
	out, err := RenderWindowsKubelet(windowsKubeletFixture())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "registerWithTaints") {
		t.Errorf("a node with no taints renders registerWithTaints:\n%s", out)
	}
}

func TestWindowsKubeletConfigRefusesATaintTheKubeletCannotRead(t *testing.T) {
	in := windowsKubeletFixture()
	in.Taints = []string{"no-effect"}
	if _, err := RenderWindowsKubelet(in); err == nil {
		t.Fatal("a taint with no effect was rendered")
	}
}

func TestYAMLStringQuotesAWindowsPath(t *testing.T) {
	for _, in := range []string{`C:\ProgramData\stratum\x.crt`, `C:\it's\x.crt`, "npipe:////./pipe/stratum-containerd"} {
		var v struct{ P string }
		if err := yaml.Unmarshal([]byte("P: "+yamlString(in)), &v); err != nil || v.P != in {
			t.Errorf("yamlString(%q) reads back as %q (%v)", in, v.P, err)
		}
	}
}

func TestWindowsKubeProxyConfigReadsAsKubeProxyReadsIt(t *testing.T) {
	out := RenderWindowsKubeProxy(WindowsKubeProxy{
		Kubeconfig:  `C:\ProgramData\stratum\data\kubeconfig\kubelet.kubeconfig`,
		NodeName:    "win1",
		ClusterCIDR: "10.245.0.0/16",
		NetworkName: "stratum",
	})
	var cfg map[string]any
	if err := yaml.UnmarshalStrict([]byte(out), &cfg); err != nil {
		t.Fatalf("the rendered kube-proxy.conf does not parse: %v\n%s", err, out)
	}
	for key, want := range map[string]any{
		"apiVersion":       "kubeproxy.config.k8s.io/v1alpha1",
		"kind":             "KubeProxyConfiguration",
		"mode":             "kernelspace",
		"hostnameOverride": "win1",
		"clusterCIDR":      "10.245.0.0/16",
	} {
		if got, ok := cfg[key]; !ok || got != want {
			t.Errorf("%s = %#v (set: %t), want %#v", key, got, ok, want)
		}
	}
	if got := cfg["clientConnection"].(map[string]any)["kubeconfig"]; got != `C:\ProgramData\stratum\data\kubeconfig\kubelet.kubeconfig` {
		t.Errorf("clientConnection.kubeconfig = %q, want the path with its backslashes kept", got)
	}
	if got := cfg["winkernel"].(map[string]any)["networkName"]; got != "stratum" {
		t.Errorf("winkernel.networkName = %q, want the pod network's name", got)
	}
	for _, linuxOnly := range []string{"iptables", "ipvs", "nftables", "conntrack"} {
		if _, ok := cfg[linuxOnly]; ok {
			t.Errorf("the Windows kube-proxy.conf sets %s, which the kernelspace proxier does not read", linuxOnly)
		}
	}
}

// TestWindowsSandboxImageIsUpstreamAndNotThePayloads: a Windows node's pause
// image is pulled from its upstream registry, never the payload's mirror,
// whose image has no Windows variant, and by digest: the node pulls it over
// the network, where a tag alone names whatever the registry says it does.
func TestWindowsSandboxImageIsUpstreamAndNotThePayloads(t *testing.T) {
	if got := windowsContainerd().SandboxImage; got != version.WindowsSandboxImage {
		t.Errorf("a Windows node's sandbox image is %q, want version.WindowsSandboxImage %q", got, version.WindowsSandboxImage)
	}
	if !strings.HasPrefix(version.WindowsSandboxImage, "registry.k8s.io/pause:") {
		t.Errorf("version.WindowsSandboxImage = %q, want the upstream pause image", version.WindowsSandboxImage)
	}
	if tag, digest, ok := strings.Cut(strings.TrimPrefix(version.WindowsSandboxImage, "registry.k8s.io/pause:"), "@sha256:"); !ok || tag == "" || digest == "" {
		t.Errorf("version.WindowsSandboxImage = %q, want the pinned tag and its digest, as <tag>@sha256:<digest>", version.WindowsSandboxImage)
	}
	if version.WindowsSandboxImage == SandboxImage {
		t.Error("a Windows node would start its sandboxes from the Linux payload's pause image")
	}
}
