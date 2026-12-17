package addons

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// The settings ConfigMap carries the namespace list to the operator leader,
// which reads it back with ParseNetworkPolicyDefaultDeny.
func TestNetworkPolicySettingsRoundTrip(t *testing.T) {
	for _, want := range [][]string{nil, {"tenant-a"}, {"tenant-a", "tenant-b"}} {
		var cm corev1.ConfigMap
		if err := yaml.UnmarshalStrict(RenderNetworkPolicySettings(want), &cm); err != nil {
			t.Fatalf("%v: the settings do not decode as a ConfigMap: %v", want, err)
		}
		if cm.Kind != "ConfigMap" || cm.Name != NetworkPolicySettingsName || cm.Namespace != NetworkPolicySettingsNamespace {
			t.Errorf("%v: rendered %s %s/%s", want, cm.Kind, cm.Namespace, cm.Name)
		}
		v, ok := cm.Data[NetworkPolicyDefaultDenyKey]
		if !ok {
			t.Fatalf("%v: no %s key: an empty list must still render it", want, NetworkPolicyDefaultDenyKey)
		}
		if got := ParseNetworkPolicyDefaultDeny(v); !slices.Equal(got, want) {
			t.Errorf("round trip of %v = %v", want, got)
		}
	}
}
