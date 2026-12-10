package runtime

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/assets"
	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/enginesettings"
	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/profile"
	"github.com/ctrliq/stratum/internal/staticpod"
	"github.com/ctrliq/stratum/internal/version"
)

// PrepareNodeConfigs writes what kubelet+containerd need: the kubelet config
// (driver-matched to containerd), containerd's config.toml and its
// runtime-handler drop-in. Lives here (not
// in internal/cluster) so the HA join path can call it without an import cycle
// through certs — every node runs kubelet.
//
// The render's change flag is dropped here on purpose: a join (and a
// controller's prepare) run before any supervisor exists, so nothing is
// running to restart and the supervisor brings containerd up on the config
// just written.
func PrepareNodeConfigs(st *nodestate.NodeState) error {
	if _, err := EnsureContainerdConfigs(os.Stdout, st); err != nil {
		return err
	}
	return writeKubeletConfig(st)
}

// EnsureContainerdConfigs is EnsureConfig plus the node's runtime-handler
// drop-in: what containerd reads at its next start, on every node that runs
// it. Every start path goes through it, so a node's declared handlers are on
// disk before the supervisor launches containerd, and a drop-in removed by
// hand is restored. Like EnsureConfig it restarts nothing, and changed reports
// either file changing.
func EnsureContainerdConfigs(w io.Writer, st *nodestate.NodeState) (bool, error) {
	changed, err := EnsureConfig()
	if err != nil {
		return changed, fmt.Errorf("containerd config: %w", err)
	}
	handlersChanged, err := writeHandlers(w, st.RuntimeHandlers)
	if err != nil {
		return changed || handlersChanged, fmt.Errorf("containerd runtime handlers: %w", err)
	}
	return changed || handlersChanged, nil
}

// WriteNodeConfigs is PrepareNodeConfigs without the legacy-config heal
// (see WriteConfig): the in-place upgrade's entry point, which reaps the legacy
// file only after the supervisor has containerd on the new config path.
//
// It reports whether the render changed containerd's config, so its caller can
// fold that change into its own single host reload instead of restarting
// containerd a second time: the render restarts nothing, and the reload the
// upgrade runs after it is the one restart an upgrade gives containerd.
func WriteNodeConfigs(st *nodestate.NodeState) (bool, error) {
	return WriteNodeConfigsWithWriter(os.Stdout, st)
}

// WriteNodeConfigsWithWriter writes node configs and reports progress to w.
func WriteNodeConfigsWithWriter(w io.Writer, st *nodestate.NodeState) (bool, error) {
	changed, err := WriteConfigWithWriter(w)
	if err != nil {
		return changed, fmt.Errorf("containerd config: %w", err)
	}
	handlersChanged, err := writeHandlers(w, st.RuntimeHandlers)
	changed = changed || handlersChanged
	if err != nil {
		return changed, fmt.Errorf("containerd runtime handlers: %w", err)
	}
	if err := writeKubeletConfig(st); err != nil {
		return changed, err
	}
	return changed, nil
}

// writeKubeletConfig renders the kubelet.conf template. The node profile's
// settings render first, in its order; then the serving certificate: a node
// whose profile bootstraps it, or that has no local serving-cert leaf (a
// token-joined worker), bootstraps it through a CSR, and any other pins the
// static kubelet pair; the lines are internal/enginesettings' serving lines,
// which carry each branch's reason.
func writeLinuxKubeletConfig(st *nodestate.NodeState) error {
	pkiDir := version.PKIDir
	prof, err := profile.ForNode(st.ProfileName())
	if err != nil {
		return fmt.Errorf("render kubelet.conf: %w", err)
	}
	dnsIP, err := ClusterDNSIP(st)
	if err != nil {
		return err
	}
	if err := pki.EnsureKubeletClientBundle(); err != nil {
		return err
	}
	pullPolicy, err := payloadImagePullPolicy()
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
authentication:
  anonymous: {enabled: false}
  webhook: {enabled: true}
  x509: {clientCAFile: %s}
authorization: {mode: Webhook}
cgroupDriver: %s
clusterDNS: [%s]
clusterDomain: %q
containerRuntimeEndpoint: %s
failSwapOn: false
readOnlyPort: 0
streamingConnectionIdleTimeout: 5m
makeIPTablesUtilChains: true
eventRecordQPS: 5
tlsCipherSuites: [%s]
%s`, pki.KubeletClientBundlePath(), CgroupDriver(), dnsIP, st.Domain(),
		version.ContainerdSock, version.TLSCipherSuites, pullPolicy)
	pkiFile := func(f string) string { return pkiDir + "/" + f }
	b.WriteString(prof.KubeletLines(version.ProfileLocations(pkiFile)))
	b.WriteString(enginesettings.ServingLines(servingBootstrapped(prof, pkiDir), pkiFile))
	// A worker's client certificate comes from TLS bootstrap and the
	// controller-manager signs it for a year. Nothing renews it unless the
	// kubelet asks: without rotateCertificates (default false) every worker went
	// NotReady a year after its join and could not recover, since its bootstrap
	// token had long expired. The renewal CSR is approved by the
	// stratum-csr-renewal binding (internal/token). A controller's client
	// certificate is a Stratum PKI leaf the certificate-renewal loop rotates,
	// so it does not get a second renewer here.
	if st.Role == "worker" {
		b.WriteString("rotateCertificates: true\n")
	}
	taints, err := registerWithTaintsLine(st.NodeTaints)
	if err != nil {
		return fmt.Errorf("render kubelet.conf: %w; repair nodeTaints in %s", err, nodestate.StatePath())
	}
	b.WriteString(taints)
	fmt.Fprintf(&b, "staticPodPath: %s\n", staticpod.Dir())
	if err := os.MkdirAll(staticpod.Dir(), 0o755); err != nil {
		return err
	}
	// 0600 as CIS 4.1.1 asks. The atomic writer replaces the file whole: the
	// rename swaps in a freshly created inode at the given mode, so a
	// kubelet.conf an older release wrote 0644 comes back 0600 without a
	// separate chmod, and a crash mid-write leaves the previous config, not
	// a torn one the kubelet cannot start from.
	return atomicfile.WriteFile(KubeletConfigPath(), []byte(b.String()), 0o600)
}

// DropInImportStamp is where the record that an operator archive in
// version.ImagesDropInDir was imported and its images pinned is kept, apart
// from a payload archive's of the same name so neither can mark the other
// imported.
func DropInImportStamp(tar string) string {
	return filepath.Join(version.K8sConfDir, "images.d", filepath.Base(tar)+".imported")
}

// ImportStampValue is what an import stamp records of its archive: its size
// and modification time, so a replaced archive is imported again.
func ImportStampValue(fi os.FileInfo) string {
	return fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
}

// DropInImported reports whether the operator archive tar, as it is now, was
// imported and its images pinned.
func DropInImported(tar string) bool {
	fi, err := os.Stat(tar)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(DropInImportStamp(tar))
	return err == nil && string(b) == ImportStampValue(fi)
}

// payloadImagePullPolicy is the kubelet.conf lines that exempt every payload
// image from kubelet's pull-credential check, so a payload image is always used
// from the node. The exemption covers the payload registry namespace and the
// repository of every image the staged archives carry: an importer's images
// sit outside the namespace, and without their own entries kubelet asks the
// registry for them, which an airgapped node cannot reach. The operator's
// archives in version.ImagesDropInDir are exempted the same way, but only once
// they are imported and pinned (DropInImported): the exemption covers a whole
// repository, so one for an archive whose import failed would let pods use
// other images of that repository on the node without their own credentials.
// The stamp is checked again after the names are read, so an archive replaced
// in between exempts nothing. One kubelet cannot read is skipped with a
// warning, since a bad file an operator dropped must not stop the node's
// kubelet from starting. A build with none of these renders none, leaving
// kubelet on its default policy rather than exempting a namespace that is not
// the payload's.
func payloadImagePullPolicy() (string, error) {
	var allow []string
	r := addons.ImageRegistry
	stamped := r != "" && r != "unknown"
	if stamped {
		allow = append(allow, r+"/*")
	}
	archives, _ := filepath.Glob(filepath.Join(version.DataDir, assets.ImagesDir, "*.tar"))
	names, err := assets.ImageNames(archives)
	if err != nil {
		return "", fmt.Errorf("list the payload images kubelet must not re-verify: %w", err)
	}
	dropIns, _ := filepath.Glob(filepath.Join(version.ImagesDropInDir, "*.tar"))
	for _, archive := range dropIns {
		if !DropInImported(archive) {
			continue
		}
		got, err := assets.ArchiveImageNames(archive)
		if err != nil {
			fmt.Fprintf(os.Stderr, "stratum: warning: %s is not exempt from kubelet's pull-credential check: read its image names: %v\n", archive, err)
			continue
		}
		if !DropInImported(archive) { // replaced while its names were read
			continue
		}
		for _, n := range got {
			names[n] = true
		}
	}
	repos := map[string]bool{}
	for n := range names {
		repo := assets.Repository(n)
		if !stamped || !strings.HasPrefix(repo, r+"/") {
			repos[repo] = true
		}
	}
	allow = append(allow, slices.Sorted(maps.Keys(repos))...)
	if len(allow) == 0 {
		return "", nil
	}
	quoted := make([]string, len(allow))
	for i, a := range allow {
		quoted[i] = strconv.Quote(a)
	}
	return "imagePullCredentialsVerificationPolicy: NeverVerifyAllowlistedImages\n" +
		"preloadedImagesVerificationAllowlist: [" + strings.Join(quoted, ", ") + "]\n", nil
}

// ClusterDNSIP is the cluster DNS Service IP this node's resolver hands its
// pods, and the one derivation for every renderer of that address — the
// kubelet's clusterDNS (writeKubeletConfig) and the CoreDNS stack writeBundles
// stages: the tenth address of the cluster's service CIDR (netcfg.DNSIPFor).
// Every controller records the CIDR in its state; a worker records it from
// --service-cidr, which `stratum token create` prints on a cluster with a
// non-default range. A worker that joined before that records none, and
// learns the address from the cluster's kube-dns Service instead; the recorded
// address stands in only where no range is recorded, because the range is the
// authority where it exists. With neither it is the default 10.96.0.10, as it
// always was.
func ClusterDNSIP(st *nodestate.NodeState) (string, error) {
	switch {
	case st.ServiceCIDR != "":
		return netcfg.DNSIPFor(st.ServiceCIDR)
	case st.ClusterDNSIP != "":
		return st.ClusterDNSIP, nil
	}
	return netcfg.Default().DNSIPv4, nil
}

// IPv4Network is the cluster's IPv4 pod and service ranges as st records
// them. A worker records the cluster's ranges only when its join line gave
// them, and is on the defaults otherwise.
func IPv4Network(st *nodestate.NodeState) (netcfg.Config, error) {
	netc, err := netcfg.WithDefaults(netcfg.IPv4Of(st.PodCIDR), netcfg.IPv4Of(st.ServiceCIDR))
	if err != nil {
		return netcfg.Config{}, fmt.Errorf("this node's saved pod and service ranges: %w", err)
	}
	return netc, nil
}

// WriteKubeletConfig renders kubelet.conf alone.
func WriteKubeletConfig(st *nodestate.NodeState) error { return writeKubeletConfig(st) }

// KubeletConfigPath is the kubelet.conf writeKubeletConfig renders.
func KubeletConfigPath() string { return filepath.Join(version.K8sConfDir, "kubelet.conf") }

// ServingBootstrapped reports whether the kubelet writeKubeletConfig configures
// for st gets its serving cert through a kubelet-serving CSR (serverTLSBootstrap)
// rather than the static kubelet.crt leaf in pkiDir: when the node's profile
// bootstraps it, and on a node with no kubelet.crt, which is a token-joined
// worker. It resolves the profile as the renderer does, and refuses a profile
// the renderer would refuse.
func ServingBootstrapped(st *nodestate.NodeState, pkiDir string) (bool, error) {
	prof, err := profile.ForNode(st.ProfileName())
	if err != nil {
		return false, err
	}
	return servingBootstrapped(prof, pkiDir), nil
}

// servingBootstrapped is the serving-certificate decision the renderer and
// ServingBootstrapped share.
func servingBootstrapped(p profile.Profile, pkiDir string) bool {
	return p.KubeletServerTLSBootstrap || !hasServingLeaf(pkiDir)
}

// hasServingLeaf reports whether the node holds the local kubelet serving-cert
// leaf a control plane carries.
func hasServingLeaf(pkiDir string) bool {
	_, err := os.Stat(filepath.Join(pkiDir, "kubelet.crt"))
	return err == nil
}

// SplitTaint splits a key[=value]:Effect taint into its parts, without
// validating them; ok is false when t has no effect or a second ":". It is
// the one reading of the spelling, for the validation, the flag-over-file
// merge and the kubelet.conf rendering alike.
func SplitTaint(t string) (key, value, effect string, ok bool) {
	kv, effect, ok := strings.Cut(t, ":")
	if !ok || strings.Contains(effect, ":") {
		return "", "", "", false
	}
	key, value, _ = strings.Cut(kv, "=")
	return key, value, effect, true
}

// TaintEffects are the effects a node taint may carry.
var TaintEffects = []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}

// ParseTaint splits a key[=value]:Effect taint and validates each part as the
// API server would.
func ParseTaint(t string) (key, value, effect string, err error) {
	key, value, effect, ok := SplitTaint(t)
	if !ok {
		return "", "", "", fmt.Errorf("node taint %q is not key[=value]:Effect", t)
	}
	if !slices.Contains(TaintEffects, effect) {
		return "", "", "", fmt.Errorf("node taint %q: effect %q is not one of %s", t, effect, strings.Join(TaintEffects, ", "))
	}
	if errs := validation.IsQualifiedName(key); len(errs) > 0 {
		return "", "", "", fmt.Errorf("node taint %q: key: %s", t, strings.Join(errs, "; "))
	}
	if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
		return "", "", "", fmt.Errorf("node taint %q: value: %s", t, strings.Join(errs, "; "))
	}
	return key, value, effect, nil
}

// registerWithTaintsLine renders the node's spec.node taints, each
// key[=value]:Effect, as the kubelet's registerWithTaints: the taints the Node
// is created with. The kubelet applies them only when it registers the Node,
// which is what holds a new node's workloads off until it is released; empty
// renders nothing. Every writer of the taints validates them, but a worker
// restart renders node.yaml as it finds it, so a taint the kubelet would
// refuse to read is refused here, by name, instead of failing every kubelet
// start.
func registerWithTaintsLine(taints []string) (string, error) {
	if len(taints) == 0 {
		return "", nil
	}
	entries := make([]string, 0, len(taints))
	for _, t := range taints {
		key, value, effect, err := ParseTaint(t)
		if err != nil {
			return "", err
		}
		entries = append(entries, fmt.Sprintf("{key: %q, value: %q, effect: %s}", key, value, effect))
	}
	return "registerWithTaints: [" + strings.Join(entries, ", ") + "]\n", nil
}
