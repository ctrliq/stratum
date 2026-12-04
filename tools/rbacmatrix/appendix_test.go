package rbacmatrix

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the generated section of the RBAC matrix page")

const (
	pagePath = "docs/docs/appendices/rbac-matrix.md"
	beginGen = "<!-- Generated: go test ./tools/rbacmatrix -update -->"
	endGen   = "<!-- End of generated section -->"
)

func strs(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, s := range l {
		str, _ := s.(string)
		out = append(out, str)
	}
	return out
}

func joined(v any, empty string) string {
	s := strs(v)
	if len(s) == 0 {
		return empty
	}
	for i := range s {
		if s[i] == "" {
			s[i] = "core"
		}
	}
	return strings.Join(s, ", ")
}

func rules(u map[string]any) string {
	l, _ := u["rules"].([]any)
	if len(l) == 0 {
		return "none"
	}
	var lines []string
	for _, r := range l {
		m, _ := r.(map[string]any)
		var line string
		if urls := strs(m["nonResourceURLs"]); len(urls) > 0 {
			line = "URLs " + strings.Join(urls, ", ")
		} else {
			line = joined(m["apiGroups"], "core") + ": " + joined(m["resources"], "-")
		}
		if names := strs(m["resourceNames"]); len(names) > 0 {
			line += " (" + strings.Join(names, ", ") + ")"
		}
		lines = append(lines, "`"+line+"` "+joined(m["verbs"], "-"))
	}
	return strings.Join(lines, "<br>")
}

func aggregation(u map[string]any) string {
	md, _ := u["metadata"].(map[string]any)
	labels, _ := md["labels"].(map[string]any)
	var to []string
	for k := range labels {
		if v, ok := strings.CutPrefix(k, "rbac.authorization.k8s.io/aggregate-to-"); ok {
			to = append(to, v)
		}
	}
	slices.Sort(to)
	return strings.Join(to, ", ")
}

func subjects(u map[string]any) string {
	l, _ := u["subjects"].([]any)
	if len(l) == 0 {
		return "none"
	}
	var out []string
	for _, s := range l {
		m, _ := s.(map[string]any)
		name := fmt.Sprint(m["name"])
		if ns, ok := m["namespace"].(string); ok && ns != "" {
			name = ns + "/" + name
		}
		out = append(out, fmt.Sprintf("%s `%s`", m["kind"], name))
	}
	return strings.Join(out, "<br>")
}

func roleRef(u map[string]any) string {
	m, _ := u["roleRef"].(map[string]any)
	return fmt.Sprintf("%s `%s`", m["kind"], m["name"])
}

func source(o object) string {
	if o.Component == "" {
		return "Stratum"
	}
	return o.Component
}

// generated is the page's generated section, from the renders alone.
func generated(objs []object, comps []component) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("%s\n\n### Client certificates\n\n| Certificate | CN | O |\n|---|---|---|\n", beginGen)
	for _, c := range certificates() {
		w("| `Certificate %s` | `%s` | %s |\n", c.Name, c.CN, joined(anySlice(c.O), "none"))
	}
	w("\n### Third-party versions\n\n| Component | Version |\n|---|---|\n")
	for _, c := range comps {
		w("| %s | `%s` |\n", c.Name, c.Version)
	}
	w("\n### ServiceAccounts\n\n| ServiceAccount | From |\n|---|---|\n")
	for _, o := range objs {
		if o.Kind == "ServiceAccount" {
			w("| `%s` | %s |\n", o.key(), source(o))
		}
	}
	w("\n### Roles and ClusterRoles\n\n| Role | From | Aggregates to | Rules |\n|---|---|---|---|\n")
	for _, o := range objs {
		if o.Kind == "Role" || o.Kind == "ClusterRole" {
			w("| `%s` | %s | %s | %s |\n", o.key(), source(o), aggregation(o.U), rules(o.U))
		}
	}
	w("\n### Bindings\n\n| Binding | From | Role | Subjects |\n|---|---|---|---|\n")
	for _, o := range objs {
		if o.Kind == "RoleBinding" || o.Kind == "ClusterRoleBinding" {
			w("| `%s` | %s | %s | %s |\n", o.key(), source(o), roleRef(o.U), subjects(o.U))
		}
	}
	w("\n%s\n", endGen)
	return b.String()
}

func anySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func readPage(t *testing.T) (before, gen, after string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, pagePath))
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	i, j := strings.Index(page, beginGen), strings.Index(page, endGen)
	if i < 0 || j < i || strings.Count(page, beginGen) != 1 || strings.Count(page, endGen) != 1 {
		t.Fatalf("%s needs exactly one %q line followed by one %q line", pagePath, beginGen, endGen)
	}
	return page[:i], page[i : j+len(endGen)+1], page[j+len(endGen)+1:]
}

func TestGeneratedSectionIsCurrent(t *testing.T) {
	objs, comps := rendered(t)
	want := generated(objs, comps)
	before, got, after := readPage(t)
	if got == want {
		return
	}
	if *update {
		if err := os.WriteFile(filepath.Join(root, pagePath), []byte(before+want+after), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Errorf("the generated section of %s differs from what Stratum ships. Run `go test ./tools/rbacmatrix -update`, "+
		"then review the hand-written rows for every change:\n%s", pagePath, lineDiff(got, want))
}

func lineDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var out []string
	for _, l := range w {
		if !slices.Contains(g, l) {
			out = append(out, "+ "+l)
		}
	}
	for _, l := range g {
		if !slices.Contains(w, l) {
			out = append(out, "- "+l)
		}
	}
	return strings.Join(out, "\n")
}

// handKey is the first cell of a hand-written row: `Kind name` in backquotes.
var handKey = regexp.MustCompile("(?m)^\\| `([A-Za-z]+ [^`]+)` \\|")

func handRows(t *testing.T) map[string]bool {
	t.Helper()
	before, _, after := readPage(t)
	rows := map[string]bool{}
	for _, m := range handKey.FindAllStringSubmatch(before+after, -1) {
		if rows[m[1]] {
			t.Errorf("%s has two rows for %s", pagePath, m[1])
		}
		rows[m[1]] = true
	}
	return rows
}

func TestEveryIdentityHasARow(t *testing.T) {
	objs, comps := rendered(t)
	rows := handRows(t)
	for _, o := range objs {
		if o.Component == "" && !rows[o.key()] {
			t.Errorf("%s ships %s, but %s has no row for it", source(o), o.key(), pagePath)
		}
	}
	for _, c := range certificates() {
		if !rows["Certificate "+c.Name] {
			t.Errorf("a control plane holds the %s certificate, but %s has no row for it", c.Name, pagePath)
		}
	}
	for _, c := range comps {
		if k := "Component " + c.Name + " " + c.Version; !rows[k] {
			t.Errorf("%s ships at %s, but %s has no row `%s`: review its RBAC for this version", c.Name, c.Version, pagePath, k)
		}
	}
}

func TestEveryRowStillShips(t *testing.T) {
	objs, comps := rendered(t)
	ships := map[string]bool{}
	for _, o := range objs {
		ships[o.key()] = true
	}
	for _, c := range certificates() {
		ships["Certificate "+c.Name] = true
	}
	for _, c := range comps {
		ships["Component "+c.Name+" "+c.Version] = true
	}
	for k := range handRows(t) {
		kind, _, _ := strings.Cut(k, " ")
		if (slices.Contains(rbacKinds, kind) || kind == "Certificate" || kind == "Component") && !ships[k] {
			t.Errorf("%s has a row for %s, which Stratum no longer ships", pagePath, k)
		}
	}
}
