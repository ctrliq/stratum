// Package rbacmatrix checks docs/docs/appendices/rbac-matrix.md against what Stratum ships.
package rbacmatrix

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/ha"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/token"
)

const root = "../.."

var rbacKinds = []string{"ServiceAccount", "ClusterRole", "Role", "ClusterRoleBinding", "RoleBinding"}

// object is one identity or grant a render produces.
type object struct {
	Kind, Namespace, Name string
	Component             string // "" for Stratum's own objects
	U                     map[string]any
}

func (o object) key() string {
	if o.Namespace == "" {
		return o.Kind + " " + o.Name
	}
	return o.Kind + " " + o.Namespace + "/" + o.Name
}

// component is a third-party add-on and the image tag it ships at.
type component struct{ Name, Version string }

// thirdParty renders each add-on Stratum installs from an upstream manifest, every option that adds RBAC on.
var thirdParty = []struct {
	name, image string
	render      func() []byte
}{
	{"cilium", "quay.io/cilium/cilium", func() []byte { return addons.RenderCilium(false, addons.CiliumSettings{BGPControlPlane: true}) }},
	{"coredns", "docker.io/coredns/coredns", addons.RenderCoreDNS},
	{"local-path", "docker.io/rancher/local-path-provisioner", addons.RenderLocalPath},
}

// builtInGo are the RBAC objects Stratum builds in Go, by package.
func builtInGo() [][]runtime.Object {
	return [][]runtime.Object{k8sutil.RBAC(), token.RBAC(), ha.RBAC()}
}

func rendered(t *testing.T) ([]object, []component) {
	t.Helper()
	var out []object
	for _, objs := range builtInGo() {
		for _, o := range objs {
			u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
			if err != nil {
				t.Fatal(err)
			}
			kind := strings.TrimPrefix(fmt.Sprintf("%T", o), "*v1.")
			out = append(out, toObject(kind, u, ""))
		}
	}
	out = append(out, decode(t, addons.RenderDashboard(addons.DashboardSettings{TokenSecrets: true}), "")...)
	out = append(out, decode(t, addons.RenderUserRoles(), "")...)
	out = append(out, decode(t, addons.RenderWindowsNodes(true), "")...)
	images := imageTags(t)
	var comps []component
	for _, c := range thirdParty {
		out = append(out, decode(t, c.render(), c.name)...)
		v, ok := images[c.image]
		if !ok {
			t.Fatalf("build/images.txt has no %s", c.image)
		}
		comps = append(comps, component{c.name, v})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out, comps
}

func toObject(kind string, u map[string]any, comp string) object {
	md, _ := u["metadata"].(map[string]any)
	ns, _ := md["namespace"].(string)
	name, _ := md["name"].(string)
	return object{Kind: kind, Namespace: ns, Name: name, Component: comp, U: u}
}

func decode(t *testing.T, manifest []byte, comp string) []object {
	t.Helper()
	var out []object
	d := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for {
		var u unstructured.Unstructured
		if err := d.Decode(&u.Object); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatalf("decode a %q manifest: %v", comp, err)
		}
		if u.Object == nil || !slices.Contains(rbacKinds, u.GetKind()) {
			continue
		}
		out = append(out, toObject(u.GetKind(), u.Object, comp))
	}
}

var imageLine = regexp.MustCompile(`^([^#\s:@]+(?:\.[^\s:@]+)?/[^\s:@]+):([^\s@]+)@`)

func imageTags(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(filepath.Join(root, "build/images.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tags := map[string]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		if m := imageLine.FindStringSubmatch(s.Text()); m != nil {
			tags[m[1]] = m[2]
		}
	}
	return tags
}

// certificates are the client identities a control plane holds, for a node named "<node>".
func certificates() []pki.CertSpec {
	var out []pki.CertSpec
	for _, s := range pki.NodeLeafSpecs("<node>", "10.0.0.1") {
		if s.ClientAuth {
			out = append(out, s)
		}
	}
	return out
}
