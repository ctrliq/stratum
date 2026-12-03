package netpol

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/version"
)

var update = flag.Bool("update", false, "rewrite testdata/render.golden from what Render renders")

// everything is a cluster with every base service and three default-deny
// namespaces. Render is not told which of them exist.
func everything() State {
	return State{
		CRDsReady:     true,
		SettingsFound: true,
		DefaultDeny:   []string{"tenant-a", "tenant-b", "tenant-later"},
		Namespaces:    map[string]bool{"kube-system": true, "local-path-storage": true, "stratum-dashboard": true},
	}
}

// apiServer is the egress rule every policy reaches the API server by.
func apiServer() rule {
	return rule{ToEntities: []string{"kube-apiserver"}, ToPorts: []portRule{{Ports: []port{{Port: "6443", Protocol: "TCP"}}}}}
}

func mustRender(t *testing.T, s State) map[string][]byte {
	t.Helper()
	files, hold, err := Render(s)
	if err != nil || hold {
		t.Fatalf("Render = hold %v, %v", hold, err)
	}
	return files
}

type decoded struct {
	policy
	file string
}

func (d decoded) at() string { return d.file + " " + d.Metadata.Name }

// policiesIn decodes every document of every file strictly, so a field the
// package's types do not know fails.
func policiesIn(t *testing.T, files map[string][]byte) []decoded {
	t.Helper()
	var out []decoded
	for _, file := range slices.Sorted(maps.Keys(files)) {
		// The deployer takes only <stack>/<file>.yaml keys of the stack.
		if name, ok := strings.CutPrefix(file, "network-policy/"); !ok || name == "" || strings.Contains(name, "/") || !strings.HasSuffix(name, ".yaml") {
			t.Errorf("file key %q: want network-policy/<file>.yaml", file)
		}
		for _, doc := range strings.Split(string(files[file]), "\n---\n") {
			var p policy
			if err := yaml.UnmarshalStrict([]byte(doc), &p); err != nil {
				t.Fatalf("%s: %v\n%s", file, err, doc)
			}
			out = append(out, decoded{p, file})
		}
	}
	return out
}

func basePolicies(t *testing.T, files map[string][]byte) []decoded {
	t.Helper()
	var out []decoded
	for _, p := range policiesIn(t, files) {
		if strings.HasPrefix(p.file, addons.NetworkPolicyStack+"/10-base-") {
			out = append(out, p)
		}
	}
	return out
}

func (r rule) portList() []string {
	var out []string
	for _, tp := range r.ToPorts {
		for _, p := range tp.Ports {
			out = append(out, p.Port+"/"+p.Protocol)
		}
	}
	return out
}

func fileNames(files map[string][]byte) []string {
	var out []string
	for _, f := range slices.Sorted(maps.Keys(files)) {
		out = append(out, strings.TrimPrefix(f, addons.NetworkPolicyStack+"/"))
	}
	return out
}

func TestRenderHoldsUntilTheCRDsAndTheSettingsAreThere(t *testing.T) {
	for name, change := range map[string]func(*State){
		"no CRDs":     func(s *State) { s.CRDsReady = false },
		"no settings": func(s *State) { s.SettingsFound = false },
		"neither":     func(s *State) { s.CRDsReady, s.SettingsFound = false, false },
	} {
		s := everything()
		change(&s)
		files, hold, err := Render(s)
		if !hold || err != nil || len(files) != 0 {
			t.Errorf("%s: Render = %d files, hold %v, %v; want it held with no files", name, len(files), hold, err)
		}
	}
}

func TestRenderWritesEachFileInOrder(t *testing.T) {
	want := []string{
		"10-base-coredns.yaml", "10-base-dashboard.yaml", "10-base-local-path.yaml", "90-default-deny.yaml",
	}
	// Files are applied in name order, and the deny's file must land last.
	if got := fileNames(mustRender(t, everything())); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

// A file's documents are applied in order, and the apply stops at the first
// one refused. With every allow ahead of the deny in the deny's own file, no
// apply can put a namespace under the deny without its allow.
func TestTheDenyFollowsEveryAllowInOneFile(t *testing.T) {
	s := everything()
	s.DefaultDeny = []string{"tenant-b", "tenant-later", "tenant-a"}
	var got []string
	for _, p := range policiesIn(t, mustRender(t, s)) {
		if p.Kind == kindCCNP {
			if p.file != fileDefaultDeny {
				t.Errorf("%s is outside %s", p.at(), fileDefaultDeny)
			}
			got = append(got, p.Metadata.Name)
		}
	}
	want := []string{
		"stratum-allow-same-namespace-tenant-a", "stratum-allow-same-namespace-tenant-b",
		"stratum-allow-same-namespace-tenant-later", "stratum-default-deny",
	}
	if !slices.Equal(got, want) {
		t.Errorf("cluster-wide policies, in the order they are applied = %v, want %v", got, want)
	}
}

func TestEveryPolicyIsLabelledAndOfTheRightKind(t *testing.T) {
	for _, p := range policiesIn(t, mustRender(t, everything())) {
		wantKind := kindCNP
		if p.file == fileDefaultDeny {
			wantKind = kindCCNP
		}
		if p.Metadata.Name == "" || len(p.Metadata.Name) > 253 {
			t.Errorf("%s: a name of %d characters", p.at(), len(p.Metadata.Name))
		}
		if p.APIVersion != "cilium.io/v2" || p.Kind != wantKind {
			t.Errorf("%s is a %s %s, want a cilium.io/v2 %s", p.at(), p.APIVersion, p.Kind, wantKind)
		}
		if (p.Metadata.Namespace == "") != (wantKind == kindCCNP) {
			t.Errorf("%s: a %s in namespace %q", p.at(), p.Kind, p.Metadata.Namespace)
		}
		if !maps.Equal(p.Metadata.Labels, map[string]string{"app.kubernetes.io/part-of": "stratum", "app.kubernetes.io/component": "network-policy"}) {
			t.Errorf("%s labels = %v", p.at(), p.Metadata.Labels)
		}
	}
}

func TestEveryNamespacedPolicyStaysInItsOwnNamespace(t *testing.T) {
	for _, p := range policiesIn(t, mustRender(t, everything())) {
		if p.Kind != kindCNP {
			continue
		}
		sel := p.Spec.EndpointSelector
		if len(sel.MatchLabels) == 0 {
			t.Errorf("%s selects %+v: every pod of its namespace", p.at(), sel)
		}
		for k := range sel.MatchLabels {
			if strings.Contains(k, "io.kubernetes.pod.namespace") {
				t.Errorf("%s selects pods by namespace label %s", p.at(), k)
			}
		}
		for _, e := range sel.MatchExpressions {
			t.Errorf("%s selects pods by expression %+v", p.at(), e)
		}
	}
}

func TestTheBasePoliciesOnlyAddToWhatTheClusterAdmits(t *testing.T) {
	base := basePolicies(t, mustRender(t, everything()))
	if len(base) != 3 {
		t.Fatalf("%d base policies, want 3", len(base))
	}
	for _, p := range base {
		dd := p.Spec.EnableDefaultDeny
		if dd == nil || dd.Ingress || dd.Egress {
			t.Errorf("%s: enableDefaultDeny = %+v; want false both ways, so it changes nothing until a default deny covers its pods", p.at(), dd)
		}
		if !bytes.Contains(mustRender(t, everything())[p.file], []byte("enableDefaultDeny:\n    egress: false\n    ingress: false\n")) {
			t.Errorf("%s does not write enableDefaultDeny's false values out, and an omitted one is true", p.at())
		}
	}
}

func TestTheBasePoliciesAdmitTheBaseFlows(t *testing.T) {
	for _, p := range basePolicies(t, mustRender(t, everything())) {
		if len(p.Spec.Ingress) == 0 || !slices.Equal(p.Spec.Ingress[0].FromEntities, []string{"host"}) || len(p.Spec.Ingress[0].ToPorts) != 0 {
			t.Errorf("%s does not admit the node's own host first, for the kubelet's probes", p.at())
		}
		if len(p.Spec.Egress) == 0 || !reflect.DeepEqual(p.Spec.Egress[0], apiServer()) {
			t.Errorf("%s first egress rule is not the API server on its port: %+v", p.at(), p.Spec.Egress)
		}
	}
}

// The kube-apiserver entity is the control planes' node addresses, so a rule
// to it with no port opens the kubelet, etcd and every other listener there.
func TestNoPolicyReachesAControlPlaneNodeBeyondTheAPIPort(t *testing.T) {
	if version.APIServerPort != 6443 {
		t.Fatalf("the API server's port is %d: the policies' port and the documented one must follow", version.APIServerPort)
	}
	var seen int
	for _, p := range policiesIn(t, mustRender(t, everything())) {
		for _, r := range p.Spec.Egress {
			if slices.Contains(r.ToEntities, "kube-apiserver") {
				seen++
				if !reflect.DeepEqual(r, apiServer()) {
					t.Errorf("%s reaches the API server's addresses by %+v, want only TCP 6443", p.at(), r)
				}
			}
			for _, e := range []string{"host", "remote-node", "cluster", "all"} {
				if slices.Contains(r.ToEntities, e) && !slices.Equal(r.portList(), []string{"53/UDP", "53/TCP"}) {
					t.Errorf("%s reaches %s, which takes in the control planes, on %v", p.at(), e, r.portList())
				}
			}
		}
	}
	// The three base services and the default deny.
	if seen != 4 {
		t.Errorf("%d policies reach the API server, want 4", seen)
	}
}

func TestTheBasePoliciesSelectWhatTheManifestsDeploy(t *testing.T) {
	want := map[string]struct {
		namespace, manifest string
		pods                map[string]string
		ingress, egress     []rule
	}{
		"stratum-coredns": {
			namespace: "kube-system", manifest: "coredns.yaml",
			pods:    map[string]string{"k8s-app": "kube-dns"},
			ingress: []rule{{FromEntities: []string{"host"}}, {FromEntities: []string{"cluster"}, ToPorts: dnsPorts()}},
			egress:  []rule{apiServer(), {ToEntities: []string{"world", "host", "remote-node"}, ToPorts: dnsPorts()}},
		},
		"stratum-local-path-provisioner": {
			namespace: "local-path-storage", manifest: "local-path.yaml",
			pods:    map[string]string{"app": "local-path-provisioner"},
			ingress: []rule{{FromEntities: []string{"host"}}},
			egress:  []rule{apiServer()},
		},
		"stratum-dashboard": {
			namespace: "stratum-dashboard", manifest: "dashboard.yaml",
			pods:    map[string]string{"app.kubernetes.io/name": "stratum-dashboard"},
			ingress: []rule{{FromEntities: []string{"host"}}, {FromEntities: []string{"all"}, ToPorts: []portRule{{Ports: []port{{Port: "8443", Protocol: "TCP"}}}}}},
			egress:  []rule{apiServer()},
		},
	}
	base := basePolicies(t, mustRender(t, everything()))
	for _, p := range base {
		w, ok := want[p.Metadata.Name]
		if !ok {
			t.Errorf("unexpected base policy %s", p.at())
			continue
		}
		if p.Metadata.Namespace != w.namespace || !maps.Equal(p.Spec.EndpointSelector.MatchLabels, w.pods) {
			t.Errorf("%s is in %s selecting %v, want %s selecting %v", p.at(), p.Metadata.Namespace, p.Spec.EndpointSelector.MatchLabels, w.namespace, w.pods)
		}
		if !reflect.DeepEqual(p.Spec.Ingress, w.ingress) {
			t.Errorf("%s ingress = %+v, want %+v", p.at(), p.Spec.Ingress, w.ingress)
		}
		if !reflect.DeepEqual(p.Spec.Egress, w.egress) {
			t.Errorf("%s egress = %+v, want %+v", p.at(), p.Spec.Egress, w.egress)
		}
		// The policy is worth nothing once the manifest labels its pods
		// otherwise or moves them.
		manifest, err := os.ReadFile(filepath.Join("..", "addons", "manifests", w.manifest))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range w.pods {
			if !bytes.Contains(manifest, []byte("        "+k+": "+v+"\n")) {
				t.Errorf("%s selects %s=%s, a label %s gives no pod template", p.at(), k, v, w.manifest)
			}
		}
		if !bytes.Contains(manifest, []byte("  namespace: "+w.namespace+"\n")) {
			t.Errorf("%s is in %s, where %s deploys nothing", p.at(), w.namespace, w.manifest)
		}
	}
	if len(base) != len(want) {
		t.Errorf("%d base policies, want %d", len(base), len(want))
	}
	for manifest, port := range map[string]string{"coredns.yaml": "containerPort: 53\n", "dashboard.yaml": "containerPort: 8443\n"} {
		b, err := os.ReadFile(filepath.Join("..", "addons", "manifests", manifest))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, []byte(port)) {
			t.Errorf("%s no longer serves on %s", manifest, strings.TrimSpace(port))
		}
	}
}

func TestOnlyDNSAndTheDashboardReachBeyondTheCluster(t *testing.T) {
	wide := func(entities []string) bool {
		return slices.Contains(entities, "world") || slices.Contains(entities, "all")
	}
	var got []string
	for _, p := range policiesIn(t, mustRender(t, everything())) {
		for _, r := range p.Spec.Ingress {
			if wide(r.FromEntities) {
				got = append(got, p.Metadata.Name+" ingress from "+strings.Join(r.FromEntities, ",")+" on "+strings.Join(r.portList(), ","))
			}
		}
		for _, r := range p.Spec.Egress {
			if wide(r.ToEntities) {
				got = append(got, p.Metadata.Name+" egress to "+strings.Join(r.ToEntities, ",")+" on "+strings.Join(r.portList(), ","))
			}
		}
	}
	want := []string{
		"stratum-coredns egress to world,host,remote-node on 53/UDP,53/TCP",
		"stratum-dashboard ingress from all on 8443/TCP",
	}
	if !slices.Equal(got, want) {
		t.Errorf("flows beyond the cluster = %q, want %q", got, want)
	}
}

func TestABaseFileIsOmittedWhenItsNamespaceIsAbsent(t *testing.T) {
	for ns, file := range map[string]string{
		"kube-system":        "10-base-coredns.yaml",
		"local-path-storage": "10-base-local-path.yaml",
		"stratum-dashboard":  "10-base-dashboard.yaml",
	} {
		s := everything()
		delete(s.Namespaces, ns)
		got := fileNames(mustRender(t, s))
		if slices.Contains(got, file) {
			t.Errorf("without namespace %s, %s is still rendered", ns, file)
		}
		if len(got) != 3 {
			t.Errorf("without namespace %s, files = %v; want only %s gone", ns, got, file)
		}
	}
}

func TestTheDefaultDenySelectsExactlyTheListedNamespaces(t *testing.T) {
	s := everything()
	// Render does not trust the order or the uniqueness of what it is given.
	s.DefaultDeny = []string{"tenant-b", "tenant-later", "tenant-a", "tenant-b"}
	// The deny is selected by name, so that its enableDefaultDeny is checked
	// below rather than being what picked it; and it alone may deny.
	var deny []decoded
	for _, p := range policiesIn(t, mustRender(t, s)) {
		if p.Metadata.Name == "stratum-default-deny" {
			deny = append(deny, p)
		} else if dd := p.Spec.EnableDefaultDeny; dd == nil || dd.Ingress || dd.Egress {
			t.Errorf("%s %s denies by default (enableDefaultDeny %+v); only stratum-default-deny may", p.Kind, p.Metadata.Name, dd)
		}
	}
	if len(deny) != 1 || deny[0].file != fileDefaultDeny || deny[0].Kind != kindCCNP {
		t.Fatalf("stratum-default-deny = %+v, want one %s in %s", deny, kindCCNP, fileDefaultDeny)
	}
	p := deny[0]
	want := selector{MatchExpressions: []expression{{
		Key: "k8s:io.kubernetes.pod.namespace", Operator: "In", Values: []string{"tenant-a", "tenant-b", "tenant-later"},
	}}}
	if !reflect.DeepEqual(p.Spec.EndpointSelector, want) {
		t.Errorf("selector = %+v, want %+v", p.Spec.EndpointSelector, want)
	}
	if p.Spec.EnableDefaultDeny != nil {
		t.Errorf("enableDefaultDeny = %+v; want it left out, which denies both ways", p.Spec.EnableDefaultDeny)
	}
	// The API server reaches a webhook or an aggregated API on another node
	// as that node, not as the pod's own host, and on any port. It arrives
	// as remote-node: kube-apiserver is the identity of the addresses it
	// listens on, not of the one it calls from.
	if !reflect.DeepEqual(p.Spec.Ingress, []rule{{FromEntities: []string{"host", "remote-node"}}}) {
		t.Errorf("ingress = %+v, want the pod's own node and the other nodes, on any port", p.Spec.Ingress)
	}
	wantEgress := []rule{
		{
			ToEndpoints: []selector{{MatchLabels: map[string]string{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}}},
			ToPorts:     []portRule{{Ports: []port{{Port: "53", Protocol: "UDP"}, {Port: "53", Protocol: "TCP"}}}},
		},
		apiServer(),
	}
	if !reflect.DeepEqual(p.Spec.Egress, wantEgress) {
		t.Errorf("egress = %+v, want %+v", p.Spec.Egress, wantEgress)
	}
}

func TestEveryListedNamespaceHasItsSameNamespaceAllow(t *testing.T) {
	files := mustRender(t, everything())
	var got []string
	for _, p := range policiesIn(t, files) {
		ns, ok := strings.CutPrefix(p.Metadata.Name, "stratum-allow-same-namespace-")
		if !ok {
			continue
		}
		got = append(got, ns)
		// Cluster-wide, so it needs no namespace to exist; and with the
		// namespace named on both sides, since a cluster-wide policy's peer
		// selector that names none matches the pods of every namespace.
		pods := selector{MatchLabels: map[string]string{"k8s:io.kubernetes.pod.namespace": ns}}
		// enableDefaultDeny false both ways: the allow only adds, and the
		// deny is stratum-default-deny's alone.
		want := policySpec{
			EndpointSelector:  pods,
			EnableDefaultDeny: &enableDefaultDeny{},
			Ingress:           []rule{{FromEndpoints: []selector{pods}}},
			Egress:            []rule{{ToEndpoints: []selector{pods}}},
		}
		if p.Kind != kindCCNP || p.Metadata.Namespace != "" || !reflect.DeepEqual(p.Spec, want) {
			t.Errorf("%s = %s %+v, want a %s %+v", p.at(), p.Kind, p.Spec, kindCCNP, want)
		}
	}
	// tenant-later does not exist: Render is not told, and does not ask.
	if want := []string{"tenant-a", "tenant-b", "tenant-later"}; !slices.Equal(got, want) {
		t.Errorf("same-namespace allows for %v, want %v", got, want)
	}

	// The allows and the deny cover the same namespaces, whatever exists.
	s := everything()
	s.Namespaces = nil
	s.DefaultDeny = []string{"tenant-later"}
	if got, want := fileNames(mustRender(t, s)), []string{"90-default-deny.yaml"}; !slices.Equal(got, want) {
		t.Errorf("with no namespace there, files = %v, want %v", got, want)
	}
	if n := len(policiesIn(t, mustRender(t, s))); n != 2 {
		t.Errorf("with one namespace listed, %d policies, want its allow and the deny", n)
	}
}

func TestAnEmptyListRendersOnlyTheBasePolicies(t *testing.T) {
	for _, list := range [][]string{nil, {}} {
		s := everything()
		s.DefaultDeny = list
		// What a pass no longer renders, it prunes.
		if got, want := fileNames(mustRender(t, s)), []string{"10-base-coredns.yaml", "10-base-dashboard.yaml", "10-base-local-path.yaml"}; !slices.Equal(got, want) {
			t.Errorf("DefaultDeny %v: files = %v, want %v", list, got, want)
		}
	}
	s := everything()
	s.DefaultDeny, s.Namespaces = nil, nil
	if files := mustRender(t, s); len(files) != 0 {
		t.Errorf("with no namespaces and nothing listed, files = %v", fileNames(files))
	}
}

func TestRenderRefusesANameThatIsNoNamespace(t *testing.T) {
	s := everything()
	s.DefaultDeny = []string{"tenant-a", "Not_A_Namespace"}
	files, hold, err := Render(s)
	if err == nil || !strings.Contains(err.Error(), `default-deny namespace "Not_A_Namespace"`) || hold || files != nil {
		t.Errorf("Render = %d files, hold %v, %v; want the name refused", len(files), hold, err)
	}
}

func TestRenderIsDeterministicAndLeavesItsInputAlone(t *testing.T) {
	s := everything()
	s.DefaultDeny = []string{"tenant-b", "tenant-a"}
	a, b := mustRender(t, s), mustRender(t, s)
	if !reflect.DeepEqual(a, b) {
		t.Error("two renders of the same state differ")
	}
	if !slices.Equal(s.DefaultDeny, []string{"tenant-b", "tenant-a"}) {
		t.Errorf("Render reordered its input: %v", s.DefaultDeny)
	}
}

func TestGolden(t *testing.T) {
	files := mustRender(t, everything())
	var got bytes.Buffer
	for _, f := range slices.Sorted(maps.Keys(files)) {
		got.WriteString("##### " + f + "\n")
		got.Write(files[f])
	}
	path := filepath.Join("testdata", "render.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run the test with -update to write it)", err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("Render differs from %s (run the test with -update to accept):\n%s", path, got.Bytes())
	}
}

func crd(name string, conditions ...map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
	}}
	if len(conditions) > 0 {
		var list []any
		for _, c := range conditions {
			list = append(list, c)
		}
		u.Object["status"] = map[string]any{"conditions": list}
	}
	return u
}

func cond(kind, status string) map[string]any {
	return map[string]any{"type": kind, "status": status}
}

func readyCRDs() []runtime.Object {
	var out []runtime.Object
	for _, name := range policyCRDs {
		out = append(out, crd(name, cond("NamesAccepted", "True"), cond("Established", "True")))
	}
	return out
}

func settings(value string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "stratum-network-policy"},
		Data:       map[string]string{"defaultDenyNamespaces": value},
	}
}

func namespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func TestReadState(t *testing.T) {
	ctx := context.Background()
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), readyCRDs()...)
	leaving := namespace("stratum-dashboard")
	leaving.DeletionTimestamp = &metav1.Time{}
	cs := fake.NewClientset(settings("tenant-b\ntenant-a\ntenant-b\n"), namespace("kube-system"), namespace("tenant-a"), leaving)
	got, err := readState(ctx, dyn, cs)
	if err != nil {
		t.Fatal(err)
	}
	want := State{
		CRDsReady: true, SettingsFound: true,
		DefaultDeny: []string{"tenant-a", "tenant-b"},
		// Only the base services' namespaces, and of those only the ones
		// that are there: local-path-storage is absent, and a namespace
		// being deleted takes no new policy.
		Namespaces: map[string]bool{"kube-system": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readState = %+v, want %+v", got, want)
	}
	// The pass reads the namespaces it needs by name and lists none.
	for _, a := range cs.Actions() {
		if a.GetResource().Resource == "namespaces" && a.GetVerb() != "get" {
			t.Errorf("readState made a %s of namespaces; want only gets of the base services' own", a.GetVerb())
		}
	}

	// What the settings stack stages round-trips.
	var cm corev1.ConfigMap
	if err := yaml.Unmarshal(addons.RenderNetworkPolicySettings(nil), &cm); err != nil {
		t.Fatal(err)
	}
	got, err = readState(ctx, dyn, fake.NewClientset(&cm))
	if err != nil || !got.SettingsFound || len(got.DefaultDeny) != 0 {
		t.Errorf("with the settings staged for no default deny, readState = %+v, %v", got, err)
	}
}

func TestReadStateWaitsForBothCRDsToBeEstablished(t *testing.T) {
	cnp, ccnp := policyCRDs[0], policyCRDs[1]
	established := []map[string]any{cond("Established", "True")}
	for name, crds := range map[string][]runtime.Object{
		"neither CRD":             nil,
		"only the namespaced CRD": {crd(cnp, established...)},
		"only the cluster-wide":   {crd(ccnp, established...)},
		"one with no status":      {crd(cnp, established...), crd(ccnp)},
		"one not yet Established": {crd(cnp, established...), crd(ccnp, cond("NamesAccepted", "True"), cond("Established", "False"))},
		"one only NamesAccepted":  {crd(cnp, cond("NamesAccepted", "True")), crd(ccnp, established...)},
	} {
		dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), crds...)
		got, err := readState(context.Background(), dyn, fake.NewClientset(settings("tenant-a"), namespace("tenant-a")))
		if err != nil || got.CRDsReady {
			t.Errorf("%s: readState = %+v, %v; want CRDsReady false", name, got, err)
		}
		if _, hold, err := Render(got); !hold || err != nil {
			t.Errorf("%s: Render = hold %v, %v; want it held", name, hold, err)
		}
	}
}

func TestReadStateTakesAMissingConfigMapForNoSettings(t *testing.T) {
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), readyCRDs()...)
	got, err := readState(context.Background(), dyn, fake.NewClientset(namespace("kube-system")))
	if err != nil || !got.CRDsReady || got.SettingsFound {
		t.Fatalf("readState = %+v, %v; want the CRDs ready and no settings", got, err)
	}
	if _, hold, err := Render(got); !hold || err != nil {
		t.Errorf("Render = hold %v, %v; want it held, so a default deny is never pruned by a pass that cannot see the settings", hold, err)
	}
}

func TestReadStateReportsWhatItCouldNotRead(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	fail := func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(boom)
	}

	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), readyCRDs()...)
	dyn.PrependReactor("get", "customresourcedefinitions", fail)
	if _, err := readState(ctx, dyn, fake.NewClientset(settings(""))); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("with the CRD read failing, readState = %v", err)
	}

	for _, tc := range []struct{ verb, resource string }{{"get", "configmaps"}, {"get", "namespaces"}} {
		cs := fake.NewClientset(settings("tenant-a"))
		cs.PrependReactor(tc.verb, tc.resource, fail)
		got, err := readState(ctx, dynfake.NewSimpleDynamicClient(runtime.NewScheme(), readyCRDs()...), cs)
		if err == nil || !strings.Contains(err.Error(), "boom") || !reflect.DeepEqual(got, State{}) {
			t.Errorf("with %s %s failing, readState = %+v, %v; want the error and no state to render from", tc.verb, tc.resource, got, err)
		}
	}

	// The deny in the cluster is what keeps each allow until the deny has let
	// its namespace go. A failed read of it must hold the stack, not read as
	// "no deny", which would drop the allows with the deny.
	dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ccnpResource: "CiliumClusterwideNetworkPolicyList",
		crdResource:  "CustomResourceDefinitionList",
	}, readyCRDs()...)
	dyn.PrependReactor("get", "ciliumclusterwidenetworkpolicies", fail)
	got, err := readState(ctx, dyn, fake.NewClientset(settings("tenant-a")))
	if err == nil || !strings.Contains(err.Error(), "boom") || !reflect.DeepEqual(got, State{}) {
		t.Errorf("with the deny's read failing, readState = %+v, %v; want the error and no state to render from", got, err)
	}
}

// namesIn is the kind and name of every policy in files, in file order.
func namesIn(t *testing.T, files map[string][]byte) []string {
	t.Helper()
	var out []string
	for _, p := range policiesIn(t, files) {
		out = append(out, p.Kind+"/"+p.Metadata.Name)
	}
	return out
}

// A namespace keeps its allow until the deny in the cluster no longer selects
// it. The pass prunes allows before the deny, so dropping both at once would
// close traffic inside the namespace until the deny's delete lands.
func TestAnAllowOutlivesTheDenyThatCoversItsNamespace(t *testing.T) {
	base := State{CRDsReady: true, SettingsFound: true}
	for _, tc := range []struct {
		name            string
		listed, applied []string
		want            []string
	}{
		{"turned off: the allows stay, the deny goes", nil, []string{"tenant-a", "tenant-b"},
			[]string{kindCCNP + "/" + sameNamespace + "tenant-a", kindCCNP + "/" + sameNamespace + "tenant-b"}},
		{"turned off, the deny gone: nothing", nil, nil, nil},
		{"one namespace dropped: its allow stays a pass", []string{"tenant-a"}, []string{"tenant-a", "tenant-b"},
			[]string{kindCCNP + "/" + sameNamespace + "tenant-a", kindCCNP + "/" + sameNamespace + "tenant-b", kindCCNP + "/" + defaultDeny}},
		{"one namespace added: its allow lands with the deny", []string{"tenant-a", "tenant-b"}, []string{"tenant-a"},
			[]string{kindCCNP + "/" + sameNamespace + "tenant-a", kindCCNP + "/" + sameNamespace + "tenant-b", kindCCNP + "/" + defaultDeny}},
		{"a hand-edited deny's bad name is ignored", nil, []string{"Not_A_Namespace", "tenant-a"},
			[]string{kindCCNP + "/" + sameNamespace + "tenant-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			s.DefaultDeny, s.AppliedDeny = tc.listed, tc.applied
			if got := namesIn(t, mustRender(t, s)); !slices.Equal(got, tc.want) {
				t.Errorf("rendered %v, want %v", got, tc.want)
			}
		})
	}
	// The deny the cluster applied selects only what is still listed.
	files := mustRender(t, State{CRDsReady: true, SettingsFound: true, DefaultDeny: []string{"tenant-a"}, AppliedDeny: []string{"tenant-a", "tenant-b"}})
	for _, p := range policiesIn(t, files) {
		if p.Metadata.Name == defaultDeny {
			if got := p.Spec.EndpointSelector.MatchExpressions[0].Values; !slices.Equal(got, []string{"tenant-a"}) {
				t.Errorf("the deny selects %v, want only the listed tenant-a", got)
			}
		}
	}
}

// readState reads the namespaces the deny in the cluster selects.
func TestReadStateReadsTheAppliedDeny(t *testing.T) {
	deny := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       kindCCNP,
		"metadata":   map[string]any{"name": defaultDeny},
		"spec": map[string]any{"endpointSelector": map[string]any{"matchExpressions": []any{
			map[string]any{"key": namespaceKey, "operator": "In", "values": []any{"tenant-b", "tenant-a"}},
			// Only the namespace In expression names covered namespaces.
			map[string]any{"key": namespaceKey, "operator": "NotIn", "values": []any{"not-covered"}},
			map[string]any{"key": "k8s:app", "operator": "In", "values": []any{"not-a-namespace"}},
		}}},
	}}
	scheme := runtime.NewScheme()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		ccnpResource: "CiliumClusterwideNetworkPolicyList",
		crdResource:  "CustomResourceDefinitionList",
	}, append(readyCRDs(), deny)...)
	got, err := readState(context.Background(), dyn, fake.NewClientset(settings("")))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.AppliedDeny, []string{"tenant-a", "tenant-b"}) || len(got.DefaultDeny) != 0 {
		t.Errorf("readState = %+v, want the applied deny's tenant-a and tenant-b and nothing listed", got)
	}
	// And with no deny in the cluster, nothing applied.
	got, err = readState(context.Background(), dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		ccnpResource: "CiliumClusterwideNetworkPolicyList",
		crdResource:  "CustomResourceDefinitionList",
	}, readyCRDs()...), fake.NewClientset(settings("tenant-a")))
	if err != nil || got.AppliedDeny != nil {
		t.Errorf("with no deny in the cluster, readState = %+v, %v", got, err)
	}
}
