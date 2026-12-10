package addons

import (
	"bytes"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// TestWindowsNodesGrantsNodesTheProxierRoleAndTheSetting decodes the stack
// strictly: every node credential is bound to the built-in proxier role, and
// may read the node-routes ConfigMap and no other.
func TestWindowsNodesGrantsNodesTheProxierRoleAndTheSetting(t *testing.T) {
	nodes := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: "system:nodes"}
	var kinds []string
	for _, doc := range bytes.Split(RenderWindowsNodes(true), []byte("\n---\n")) {
		var tm metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &tm); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, tm.Kind)
		switch tm.Kind {
		case "ClusterRoleBinding":
			var b rbacv1.ClusterRoleBinding
			if err := yaml.UnmarshalStrict(doc, &b); err != nil {
				t.Fatal(err)
			}
			if b.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:node-proxier"}) {
				t.Errorf("the binding grants %+v, want the built-in system:node-proxier", b.RoleRef)
			}
			if len(b.Subjects) != 1 || b.Subjects[0] != nodes {
				t.Errorf("the binding's subjects are %+v, want the group system:nodes", b.Subjects)
			}
		case "Role":
			var r rbacv1.Role
			if err := yaml.UnmarshalStrict(doc, &r); err != nil {
				t.Fatal(err)
			}
			if r.Namespace != NodeRoutesNamespace || len(r.Rules) != 1 {
				t.Fatalf("role %s/%s has %d rules", r.Namespace, r.Name, len(r.Rules))
			}
			rule := r.Rules[0]
			if len(rule.Verbs) != 1 || rule.Verbs[0] != "get" || len(rule.Resources) != 1 || rule.Resources[0] != "configmaps" ||
				len(rule.ResourceNames) != 1 || rule.ResourceNames[0] != NodeRoutesName {
				t.Errorf("the role grants %+v, want get on the ConfigMap %s alone", rule, NodeRoutesName)
			}
		case "RoleBinding":
			var b rbacv1.RoleBinding
			if err := yaml.UnmarshalStrict(doc, &b); err != nil {
				t.Fatal(err)
			}
			if b.Namespace != NodeRoutesNamespace || b.RoleRef.Kind != "Role" || b.RoleRef.Name != "stratum:node-routes" ||
				len(b.Subjects) != 1 || b.Subjects[0] != nodes {
				t.Errorf("the role binding is %+v", b)
			}
		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := yaml.UnmarshalStrict(doc, &cm); err != nil {
				t.Fatal(err)
			}
			if cm.Namespace != NodeRoutesNamespace || cm.Name != NodeRoutesName {
				t.Errorf("the ConfigMap is %s/%s", cm.Namespace, cm.Name)
			}
			if on, err := ParseNodeRoutes(cm.Data); err != nil || !on {
				t.Errorf("the rendered setting reads back as %t, %v", on, err)
			}
		default:
			t.Fatalf("windows-nodes holds a %s %s", tm.APIVersion, tm.Kind)
		}
	}
	if want := "ClusterRoleBinding Role RoleBinding ConfigMap"; len(kinds) != 4 {
		t.Errorf("windows-nodes holds %v, want %s", kinds, want)
	}
}

func TestNodeRoutesSettingRoundTrips(t *testing.T) {
	for _, on := range []bool{true, false} {
		var cm corev1.ConfigMap
		docs := bytes.Split(RenderWindowsNodes(on), []byte("\n---\n"))
		if err := yaml.UnmarshalStrict(docs[len(docs)-1], &cm); err != nil {
			t.Fatal(err)
		}
		if got, err := ParseNodeRoutes(cm.Data); err != nil || got != on {
			t.Errorf("rendered %t, read back %t, %v", on, got, err)
		}
	}
	if on, err := ParseNodeRoutes(nil); err != nil || !on {
		t.Errorf("a ConfigMap without the key reads as %t, %v; want on", on, err)
	}
	if _, err := ParseNodeRoutes(map[string]string{NodeRoutesKey: "sometimes"}); err == nil {
		t.Error("a value that is not a bool was read")
	}
}
