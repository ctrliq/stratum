package rbacmatrix

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	allowlistPath = "tools/rbacmatrix/allowlist.txt"
	modulePath    = "github.com/ctrliq/stratum"
	// applyRBAC builds RBAC objects through calls, so a file that imports it counts as a definition.
	applyRBAC = "k8s.io/client-go/applyconfigurations/rbac/v1"
)

// skipDirs hold no shipped code at any depth; topSkipDirs hold none at the repo's top level.
var (
	skipDirs    = []string{"node_modules", "testdata", "vendor"}
	topSkipDirs = []string{"docs", "tools", "dist", "site"}
)

// skipDir also skips what the go tool skips: a directory whose name starts with "." or "_".
func skipDir(rel, name string) bool {
	return rel != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		slices.Contains(skipDirs, name) || slices.Contains(topSkipDirs, rel))
}

var yamlKind = regexp.MustCompile(`["']?kind["']?\s*:\s*["']?(ServiceAccount|ClusterRole|Role|ClusterRoleBinding|RoleBinding)\b`)

// identityTypes are the composite literals that define an RBAC object, a grant or a certificate
// subject, as <import path>.<type>, so an import alias cannot hide one.
var identityTypes = map[string]bool{
	"k8s.io/api/rbac/v1.Role": true, "k8s.io/api/rbac/v1.ClusterRole": true,
	"k8s.io/api/rbac/v1.RoleBinding": true, "k8s.io/api/rbac/v1.ClusterRoleBinding": true,
	"k8s.io/api/rbac/v1.Subject": true, "k8s.io/api/rbac/v1.PolicyRule": true,
	"k8s.io/api/core/v1.ServiceAccount": true, "crypto/x509.CertificateRequest": true,
	modulePath + "/internal/pki.CertSpec": true,
}

// hit is one definition: where it is, and its source text with white space collapsed.
type hit struct {
	at, text string
	// object marks a whole RBAC object built in Go, which its package's RBAC() must return.
	object bool
}

// objectTypes are the identityTypes that are whole objects, not a rule, a subject or a certificate.
var objectTypes = map[string]bool{
	"k8s.io/api/rbac/v1.Role": true, "k8s.io/api/rbac/v1.ClusterRole": true,
	"k8s.io/api/rbac/v1.RoleBinding": true, "k8s.io/api/rbac/v1.ClusterRoleBinding": true,
	"k8s.io/api/core/v1.ServiceAccount": true,
}

func places(hits []hit) string {
	at := make([]string, len(hits))
	for i, h := range hits {
		at[i] = h.at
	}
	return strings.Join(at, ", ")
}

// fingerprint changes when any definition in a file is added, removed or edited.
func fingerprint(hits []hit) string {
	h := sha256.New()
	for _, x := range hits {
		h.Write([]byte(x.text))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// scan finds every place in shipped source that defines an identity, by file.
func scan(t *testing.T) map[string][]hit {
	t.Helper()
	hits := map[string][]hit{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDir(rel, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			found, err := scanGo(rel, src)
			if err != nil {
				return err
			}
			hits[rel] = append(hits[rel], found...)
		case strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml"):
			hits[rel] = append(hits[rel], scanYAML(t, p, rel)...)
		}
		if len(hits[rel]) == 0 {
			delete(hits, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// scanGo resolves each type through the file's imports, whatever name the file gives the package.
func scanGo(rel string, src []byte) ([]hit, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", rel, err)
	}
	var out []hit
	at := func(n ast.Node, text string) {
		out = append(out, hit{at: fmt.Sprintf("%s:%d", rel, fset.Position(n.Pos()).Line), text: strings.Join(strings.Fields(text), " ")})
	}
	textOf := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}

	named := map[string]string{}
	// An unqualified type belongs to the file's own package, or to a dot import.
	bare := []string{modulePath + "/" + path.Dir(rel)}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: import %s: %w", rel, imp.Path.Value, err)
		}
		if p == applyRBAC {
			at(imp, p)
		}
		switch {
		case imp.Name == nil:
			named[path.Base(p)] = p
		case imp.Name.Name == ".":
			bare = append(bare, p)
		case imp.Name.Name != "_":
			named[imp.Name.Name] = p
		}
	}
	is := func(e ast.Expr, want func(string) bool) bool {
		if s, ok := e.(*ast.StarExpr); ok {
			e = s.X
		}
		switch e := e.(type) {
		case *ast.Ident:
			return slices.ContainsFunc(bare, func(p string) bool { return want(p + "." + e.Name) })
		case *ast.SelectorExpr:
			if x, ok := e.X.(*ast.Ident); ok && named[x.Name] != "" {
				return want(named[x.Name] + "." + e.Sel.Name)
			}
		}
		return false
	}
	identity := func(name string) bool { return identityTypes[name] }
	object := func(name string) bool { return objectTypes[name] }
	pkixName := func(name string) bool { return name == "crypto/x509/pkix.Name" }

	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if n.Type == nil {
				return true
			}
			if is(n.Type, identity) || is(n.Type, pkixName) && hasField(n, "CommonName") {
				at(n, textOf(n))
				out[len(out)-1].object = is(n.Type, object)
			}
			// Elements of []T{{...}} carry no type of their own.
			if a, ok := n.Type.(*ast.ArrayType); ok && is(a.Elt, identity) {
				for _, e := range n.Elts {
					if c, ok := e.(*ast.CompositeLit); ok && c.Type == nil {
						at(c, textOf(c))
						out[len(out)-1].object = is(a.Elt, object)
					}
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if s, err := strconv.Unquote(n.Value); err == nil && yamlKind.MatchString(s) {
					at(n, s)
				}
			}
		}
		return true
	})
	return out, nil
}

func hasField(lit *ast.CompositeLit, field string) bool {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if k, ok := kv.Key.(*ast.Ident); ok && k.Name == field {
				return true
			}
		}
	}
	return false
}

func scanYAML(t *testing.T, path, rel string) []hit {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []hit
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; s.Scan(); n++ {
		if yamlKind.MatchString(s.Text()) {
			out = append(out, hit{at: fmt.Sprintf("%s:%d", rel, n), text: strings.TrimSpace(s.Text())})
		}
	}
	return out
}

type allowed struct {
	count       int
	fingerprint string
	reason      string
}

func readAllowlist(t *testing.T) map[string]allowed {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, allowlistPath))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]allowed{}
	for i, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, " ", 4)
		if len(f) < 4 || strings.TrimSpace(f[3]) == "" {
			t.Fatalf("%s:%d: want `<path> <count> <fingerprint> <reason>`, got %q", allowlistPath, i+1, line)
		}
		n, err := strconv.Atoi(f[1])
		if err != nil {
			t.Fatalf("%s:%d: %q is not a count", allowlistPath, i+1, f[1])
		}
		if _, dup := out[f[0]]; dup {
			t.Fatalf("%s:%d: %s is listed twice", allowlistPath, i+1, f[0])
		}
		out[f[0]] = allowed{n, f[2], f[3]}
	}
	return out
}

func TestNoUnlistedIdentityInSource(t *testing.T) {
	hits := scan(t)
	allow := readAllowlist(t)
	for file, found := range hits {
		a, ok := allow[file]
		got := fingerprint(found)
		switch {
		case !ok:
			t.Errorf("%s defines an RBAC object or certificate subject the matrix does not cover: %s. "+
				"Render it in tools/rbacmatrix and add its row to %s, then list the file in %s with how the matrix covers it: `%s %d %s <reason>`",
				file, places(found), pagePath, allowlistPath, file, len(found), got)
		case a.count != len(found) || a.fingerprint != got:
			t.Errorf("the identity definitions in %s changed: %d now (%s), fingerprint %s; %s lists %d, fingerprint %s. "+
				"Add any new object to the package's RBAC() and its row to %s, check each changed definition against that page, "+
				"then update the entry to `%s %d %s`",
				file, len(found), places(found), got, allowlistPath, a.count, a.fingerprint, pagePath, file, len(found), got)
		}
	}
	for file := range allow {
		if _, ok := hits[file]; !ok {
			t.Errorf("%s lists %s, which no longer defines an identity: remove the entry", allowlistPath, file)
		}
	}
}

// A new object in a listed file must reach the page, not only the allowlist.
func TestEveryObjectBuiltInGoIsRendered(t *testing.T) {
	var built []hit
	for _, found := range scan(t) {
		for _, h := range found {
			if h.object {
				built = append(built, h)
			}
		}
	}
	slices.SortFunc(built, func(a, b hit) int { return strings.Compare(a.at, b.at) })
	returned := 0
	for _, objs := range builtInGo() {
		returned += len(objs)
	}
	if len(built) != returned {
		t.Errorf("Go code builds %d RBAC objects (%s), but the RBAC() functions of k8sutil, token and ha return %d. "+
			"Return every object from its package's RBAC(), so the generated section of %s shows it and it needs a row",
			len(built), places(built), returned, pagePath)
	}
}

func TestScanFindsQuotedKinds(t *testing.T) {
	for _, line := range []string{
		`kind: ClusterRole`, `kind: "ClusterRole"`, `kind: 'ClusterRole'`,
		`'kind': ClusterRole`, `"kind": "ClusterRole"`, `'kind' : 'RoleBinding'`,
	} {
		p := filepath.Join(t.TempDir(), "m.yaml")
		if err := os.WriteFile(p, []byte("apiVersion: rbac.authorization.k8s.io/v1\n"+line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := scanYAML(t, p, "m.yaml"); len(got) != 1 {
			t.Errorf("a manifest with %s: %d definitions found, want 1", line, len(got))
		}
		src := "package p\n\nconst m = " + strconv.Quote("metadata:\n  name: x\n"+line+"\n") + "\n"
		got, err := scanGo("internal/p/p.go", []byte(src))
		if err != nil || len(got) != 1 {
			t.Errorf("a Go string with %s: %+v, %v; want 1 definition", line, got, err)
		}
	}
	if got, _ := scanGo("internal/p/p.go", []byte("package p\n\nconst m = \"kind: Deployment\"\n")); len(got) != 0 {
		t.Errorf("kind: Deployment counted as an identity: %+v", got)
	}
}

func TestScanResolvesTypesThroughImports(t *testing.T) {
	const binding = `{ObjectMeta: metav1.ObjectMeta{Name: "x"}}`
	for _, tc := range []struct {
		name, imports, body string
		want                int
	}{
		{"the usual alias", `rbacv1 "k8s.io/api/rbac/v1"`, `rbacv1.ClusterRoleBinding` + binding, 1},
		{"another alias", `rbac "k8s.io/api/rbac/v1"`, `rbac.ClusterRoleBinding` + binding, 1},
		{"no alias", `"k8s.io/api/rbac/v1"`, `v1.ClusterRoleBinding` + binding, 1},
		{"a pointer to it", `rbac "k8s.io/api/rbac/v1"`, `&rbac.ClusterRoleBinding` + binding, 1},
		{"a dot import", `. "k8s.io/api/rbac/v1"`, `ClusterRoleBinding` + binding, 1},
		{"elements of a slice", `r "k8s.io/api/rbac/v1"`, `[]r.Subject{{Kind: "Group", Name: "a"}, {Kind: "User", Name: "b"}}`, 2},
		{"elements of a slice of pointers", `r "k8s.io/api/rbac/v1"`, `[]*r.PolicyRule{{Verbs: []string{"*"}}}`, 1},
		{"a ServiceAccount under another alias", `core "k8s.io/api/core/v1"`, `core.ServiceAccount{}`, 1},
		{"a certificate subject under another alias", `name "crypto/x509/pkix"`, `name.Name{CommonName: "admin"}`, 1},
		{"apply configurations", `rbacac "k8s.io/client-go/applyconfigurations/rbac/v1"`, `rbacac.ClusterRoleBinding("x")`, 1},
		{"another package under the usual alias", `rbacv1 "example.com/other"`, `rbacv1.ClusterRoleBinding{}`, 0},
		{"the same type name in this package", `"fmt"`, `ClusterRoleBinding{}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "package p\n\nimport " + tc.imports + "\n\nvar _ = " + tc.body + "\n"
			got, err := scanGo("internal/p/p.go", []byte(src))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Errorf("%d definitions found in\n%s\nwant %d: %+v", len(got), src, tc.want, got)
			}
		})
	}
	got, err := scanGo("internal/pki/x.go", []byte("package pki\n\nvar _ = CertSpec{CN: \"a\"}\n"))
	if err != nil || len(got) != 1 {
		t.Errorf("CertSpec inside internal/pki: %+v, %v; want one definition", got, err)
	}
}

func TestFingerprintChangesWhenADefinitionIsEdited(t *testing.T) {
	scanOne := func(lit string) []hit {
		t.Helper()
		got, err := scanGo("internal/operator/x.go", []byte(
			"package operator\n\nimport \"github.com/ctrliq/stratum/internal/pki\"\n\nvar _ = "+lit+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	serving := scanOne(`pki.CertSpec{CN: "dashboard", ServerAuth: true}`)
	admin := scanOne(`pki.CertSpec{CN: "dashboard", O: []string{"system:masters"}, ClientAuth: true}`)
	if len(serving) != 1 || len(admin) != 1 {
		t.Fatalf("definitions = %+v and %+v, want one each", serving, admin)
	}
	if fingerprint(serving) == fingerprint(admin) {
		t.Errorf("a serving certificate and a system:masters client certificate share the fingerprint %s", fingerprint(serving))
	}
	aligned := scanOne("pki.CertSpec{\n\tCN:         \"dashboard\",\n\tServerAuth: true,\n}")
	plain := scanOne("pki.CertSpec{\n\tCN: \"dashboard\",\n\tServerAuth: true,\n}")
	if fingerprint(aligned) != fingerprint(plain) {
		t.Errorf("realigning a definition changed its fingerprint")
	}
}

func TestScanSkipsDirectoriesTheGoToolSkips(t *testing.T) {
	for rel, want := range map[string]bool{
		".": false, "internal": false, "internal/addons": false, "internal/docs": false,
		".claude": true, ".opencode": true, ".envtest": true, "_output": true, "internal/_scratch": true,
		".git": true, ".local": true, "docs": true, "tools": true, "internal/testdata": true, "dash/node_modules": true,
	} {
		if got := skipDir(rel, path.Base(rel)); got != want {
			t.Errorf("skipDir(%q) = %v, want %v", rel, got, want)
		}
	}
}
