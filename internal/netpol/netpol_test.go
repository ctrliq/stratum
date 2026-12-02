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
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/addons"
)

var update = flag.Bool("update", false, "rewrite testdata/render.golden from what Render renders")

// everything is a cluster with every base service, two default-deny
// namespaces that exist and one that does not yet.
func everything() State {
	return State{
		CRDsReady:     true,
		SettingsFound: true,
		DefaultDeny:   []string{"tenant-a", "tenant-b", "tenant-later"},
		Namespaces: map[string]bool{
			"default": true, "kube-system": true, "local-path-storage": true, "stratum-dashboard": true,
			"tenant-a": true, "tenant-b": true, "unlisted": true,
		},
	}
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
		"10-base-coredns.yaml", "10-base-dashboard.yaml", "10-base-local-path.yaml",
		"20-allow-same-namespace.yaml", "90-default-deny.yaml",
	}
	got := fileNames(mustRender(t, everything()))
	if !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	// Files are applied in name order, and the deny must land last.
	if got[len(got)-1] != "90-default-deny.yaml" {
		t.Errorf("the default deny is applied before %s", got[len(got)-1])
	}
}

func TestEveryPolicyIsLabelledAndOfTheRightKind(t *testing.T) {
	for _, p := range policiesIn(t, mustRender(t, everything())) {
		wantKind := kindCNP
		if p.file == fileDefaultDeny {
			wantKind = kindCCNP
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
		if empty := len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0; empty != (p.Metadata.Name == sameNamespace) {
			t.Errorf("%s selects %+v: only the same-namespace allow selects every pod of its namespace", p.at(), sel)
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
		if len(p.Spec.Egress) == 0 || !reflect.DeepEqual(p.Spec.Egress[0], rule{ToEntities: []string{"kube-apiserver"}}) {
			t.Errorf("%s first egress rule is not the API server: %+v", p.at(), p.Spec.Egress)
		}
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
			egress:  []rule{{ToEntities: []string{"kube-apiserver"}}, {ToEntities: []string{"world", "host", "remote-node"}, ToPorts: dnsPorts()}},
		},
		"stratum-local-path-provisioner": {
			namespace: "local-path-storage", manifest: "local-path.yaml",
			pods:    map[string]string{"app": "local-path-provisioner"},
			ingress: []rule{{FromEntities: []string{"host"}}},
			egress:  []rule{{ToEntities: []string{"kube-apiserver"}}},
		},
		"stratum-dashboard": {
			namespace: "stratum-dashboard", manifest: "dashboard.yaml",
			pods:    map[string]string{"app.kubernetes.io/name": "stratum-dashboard"},
			ingress: []rule{{FromEntities: []string{"host"}}, {FromEntities: []string{"all"}, ToPorts: []portRule{{Ports: []port{{Port: "8443", Protocol: "TCP"}}}}}},
			egress:  []rule{{ToEntities: []string{"kube-apiserver"}}},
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
		if len(got) != 4 {
			t.Errorf("without namespace %s, files = %v; want only %s gone", ns, got, file)
		}
	}
}

func TestTheDefaultDenySelectsExactlyTheListedNamespaces(t *testing.T) {
	s := everything()
	// Render does not trust the order or the uniqueness of what it is given.
	s.DefaultDeny = []string{"tenant-b", "tenant-later", "tenant-a", "tenant-b"}
	var deny []decoded
	for _, p := range policiesIn(t, mustRender(t, s)) {
		if p.Kind == kindCCNP {
			deny = append(deny, p)
		}
	}
	if len(deny) != 1 || deny[0].file != fileDefaultDeny || deny[0].Metadata.Name != "stratum-default-deny" {
		t.Fatalf("cluster-wide policies = %+v, want stratum-default-deny alone in %s", deny, fileDefaultDeny)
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
	if !reflect.DeepEqual(p.Spec.Ingress, []rule{{FromEntities: []string{"host"}}}) {
		t.Errorf("ingress = %+v, want only the node's own host", p.Spec.Ingress)
	}
	wantEgress := []rule{
		{
			ToEndpoints: []selector{{MatchLabels: map[string]string{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}}},
			ToPorts:     []portRule{{Ports: []port{{Port: "53", Protocol: "UDP"}, {Port: "53", Protocol: "TCP"}}}},
		},
		{ToEntities: []string{"kube-apiserver"}},
	}
	if !reflect.DeepEqual(p.Spec.Egress, wantEgress) {
		t.Errorf("egress = %+v, want %+v", p.Spec.Egress, wantEgress)
	}
}

func TestTheSameNamespaceAllowsGoOnlyToListedNamespacesThatExist(t *testing.T) {
	files := mustRender(t, everything())
	var got []string
	for _, p := range policiesIn(t, files) {
		if p.file != fileSameNamespace {
			if p.Metadata.Name == sameNamespace {
				t.Errorf("%s is outside %s", p.at(), fileSameNamespace)
			}
			continue
		}
		got = append(got, p.Metadata.Namespace)
		// enableDefaultDeny false both ways: the allow only adds, and the
		// deny is the clusterwide policy's alone.
		want := policySpec{
			EnableDefaultDeny: &enableDefaultDeny{},
			Ingress:           []rule{{FromEndpoints: []selector{{}}}},
			Egress:            []rule{{ToEndpoints: []selector{{}}}},
		}
		if p.Metadata.Name != sameNamespace || !reflect.DeepEqual(p.Spec, want) {
			t.Errorf("%s in %s = %+v, want %+v", p.at(), p.Metadata.Namespace, p.Spec, want)
		}
	}
	if want := []string{"tenant-a", "tenant-b"}; !slices.Equal(got, want) {
		t.Errorf("same-namespace allows in %v, want %v", got, want)
	}
	// An empty selector that is left out would not parse as "every pod".
	for _, want := range []string{"endpointSelector: {}\n", "fromEndpoints:\n    - {}\n", "toEndpoints:\n    - {}\n"} {
		if !bytes.Contains(files[fileSameNamespace], []byte(want)) {
			t.Errorf("%s does not write %q:\n%s", fileSameNamespace, want, files[fileSameNamespace])
		}
	}

	// A listed namespace that does not exist yet is denied, and has no allow
	// to be refused at apply.
	s := everything()
	s.DefaultDeny = []string{"tenant-later"}
	if got, want := fileNames(mustRender(t, s)), []string{"10-base-coredns.yaml", "10-base-dashboard.yaml", "10-base-local-path.yaml", "90-default-deny.yaml"}; !slices.Equal(got, want) {
		t.Errorf("with only a namespace that does not exist listed, files = %v, want %v", got, want)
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
	leaving := namespace("tenant-leaving")
	leaving.DeletionTimestamp = &metav1.Time{}
	cs := fake.NewClientset(settings("tenant-b\ntenant-a\ntenant-b\n"), namespace("kube-system"), namespace("tenant-a"), leaving)
	got, err := readState(ctx, dyn, cs)
	if err != nil {
		t.Fatal(err)
	}
	want := State{
		CRDsReady: true, SettingsFound: true,
		DefaultDeny: []string{"tenant-a", "tenant-b"},
		// A namespace being deleted takes no new policy.
		Namespaces: map[string]bool{"kube-system": true, "tenant-a": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readState = %+v, want %+v", got, want)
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

	for _, tc := range []struct{ verb, resource string }{{"get", "configmaps"}, {"list", "namespaces"}} {
		cs := fake.NewClientset(settings("tenant-a"))
		cs.PrependReactor(tc.verb, tc.resource, fail)
		got, err := readState(ctx, dynfake.NewSimpleDynamicClient(runtime.NewScheme(), readyCRDs()...), cs)
		if err == nil || !strings.Contains(err.Error(), "boom") || !reflect.DeepEqual(got, State{}) {
			t.Errorf("with %s %s failing, readState = %+v, %v; want the error and no state to render from", tc.verb, tc.resource, got, err)
		}
	}
}
