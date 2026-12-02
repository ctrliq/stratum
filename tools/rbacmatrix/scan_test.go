package rbacmatrix

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const allowlistPath = "tools/rbacmatrix/allowlist.txt"

// skipDirs hold no shipped code at any depth; topSkipDirs hold none at the repo's top level.
var (
	skipDirs    = []string{".git", ".local", "node_modules", "testdata", ".venv", "vendor"}
	topSkipDirs = []string{"docs", "tools", "dist", "site"}
)

var yamlKind = regexp.MustCompile(`"?kind"?\s*:\s*"?(ServiceAccount|ClusterRole|Role|ClusterRoleBinding|RoleBinding)\b`)

// identityTypes are the composite literals that define an RBAC object, a grant or a certificate subject.
var identityTypes = map[string]bool{
	"rbacv1.Role": true, "rbacv1.ClusterRole": true, "rbacv1.RoleBinding": true, "rbacv1.ClusterRoleBinding": true,
	"rbacv1.Subject": true, "rbacv1.PolicyRule": true,
	"corev1.ServiceAccount": true, "x509.CertificateRequest": true, "pki.CertSpec": true, "CertSpec": true,
}

// scan finds every place in shipped source that defines an identity, by file, as file:line.
func scan(t *testing.T) map[string][]string {
	t.Helper()
	hits := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (slices.Contains(skipDirs, d.Name()) || slices.Contains(topSkipDirs, rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
			hits[rel] = append(hits[rel], scanGo(t, path, rel)...)
		case strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml"):
			hits[rel] = append(hits[rel], scanYAML(t, path, rel)...)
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

func scanGo(t *testing.T, path, rel string) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	var out []string
	at := func(n ast.Node) { out = append(out, fmt.Sprintf("%s:%d", rel, fset.Position(n.Pos()).Line)) }
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if identityTypes[typeName(n.Type)] || typeName(n.Type) == "pkix.Name" && hasField(n, "CommonName") {
				at(n)
			}
			// Elements of []T{{...}} carry no type of their own.
			if a, ok := n.Type.(*ast.ArrayType); ok && identityTypes[typeName(a.Elt)] {
				for _, e := range n.Elts {
					if c, ok := e.(*ast.CompositeLit); ok && c.Type == nil {
						at(c)
					}
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if s, err := strconv.Unquote(n.Value); err == nil && yamlKind.MatchString(s) {
					at(n)
				}
			}
		}
		return true
	})
	return out
}

func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if x, ok := e.X.(*ast.Ident); ok {
			return x.Name + "." + e.Sel.Name
		}
	case *ast.StarExpr:
		return typeName(e.X)
	}
	return ""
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

func scanYAML(t *testing.T, path, rel string) []string {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; s.Scan(); n++ {
		if yamlKind.MatchString(s.Text()) {
			out = append(out, fmt.Sprintf("%s:%d", rel, n))
		}
	}
	return out
}

type allowed struct {
	count  int
	reason string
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
		f := strings.SplitN(line, " ", 3)
		if len(f) < 3 || strings.TrimSpace(f[2]) == "" {
			t.Fatalf("%s:%d: want `<path> <count> <reason>`, got %q", allowlistPath, i+1, line)
		}
		n, err := strconv.Atoi(f[1])
		if err != nil {
			t.Fatalf("%s:%d: %q is not a count", allowlistPath, i+1, f[1])
		}
		if _, dup := out[f[0]]; dup {
			t.Fatalf("%s:%d: %s is listed twice", allowlistPath, i+1, f[0])
		}
		out[f[0]] = allowed{n, f[2]}
	}
	return out
}

func TestNoUnlistedIdentityInSource(t *testing.T) {
	hits := scan(t)
	allow := readAllowlist(t)
	for file, at := range hits {
		a, ok := allow[file]
		switch {
		case !ok:
			t.Errorf("%s defines an RBAC object or certificate subject the matrix does not cover: %s. "+
				"Render it in tools/rbacmatrix and add its row to %s, or list the file in %s with the reason it is not an identity",
				file, strings.Join(at, ", "), pagePath, allowlistPath)
		case a.count != len(at):
			t.Errorf("%s now has %d identity definitions (%s), %s lists %d: check each against %s and update the count",
				file, len(at), strings.Join(at, ", "), allowlistPath, a.count, pagePath)
		}
	}
	for file := range allow {
		if _, ok := hits[file]; !ok {
			t.Errorf("%s lists %s, which no longer defines an identity: remove the entry", allowlistPath, file)
		}
	}
}
