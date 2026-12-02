package stackpath

import "testing"

func TestCheckIn(t *testing.T) {
	for rel, ok := range map[string]bool{
		"gpu/a.yaml":     true,
		"gpu/a.yml":      true,
		"other/a.yaml":   false,
		"gpu/sub/a.yaml": false,
		"gpu/.a.yaml":    false,
		"gpu/a.json":     false,
		"cilium/a.yaml":  false,
		// The engine's own cluster stack is reserved like the bundled ones.
		"network-policy/a.yaml": false,
	} {
		if err := CheckIn("gpu", rel); (err == nil) != ok {
			t.Errorf("CheckIn(gpu, %q) = %v, want ok %v", rel, err, ok)
		}
	}
}

func TestCheckName(t *testing.T) {
	for name, ok := range map[string]bool{"gpu": true, "gpu-api": true, "GPU": false, "": false, "coredns": false,
		"network-policy-settings": false, "network-policy": false} {
		if err := CheckName(name); (err == nil) != ok {
			t.Errorf("CheckName(%q) = %v, want ok %v", name, err, ok)
		}
	}
}

// Only the engine's own stack names pass CheckEngineIn, and its keys keep the
// shape an importer's must have.
func TestCheckEngineIn(t *testing.T) {
	for _, tc := range []struct {
		name, rel string
		ok        bool
	}{
		{"network-policy", "network-policy/90-default-deny.yaml", true},
		{"network-policy", "network-policy/sub/a.yaml", false},
		{"network-policy", "network-policy/a.json", false},
		{"network-policy", "coredns/a.yaml", false},
		{"gpu", "gpu/a.yaml", false},
		{"coredns", "coredns/a.yaml", false},
	} {
		if err := CheckEngineIn(tc.name, tc.rel); (err == nil) != tc.ok {
			t.Errorf("CheckEngineIn(%s, %q) = %v, want ok %v", tc.name, tc.rel, err, tc.ok)
		}
	}
}
