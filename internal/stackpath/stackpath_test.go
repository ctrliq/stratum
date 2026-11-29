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
	} {
		if err := CheckIn("gpu", rel); (err == nil) != ok {
			t.Errorf("CheckIn(gpu, %q) = %v, want ok %v", rel, err, ok)
		}
	}
}

func TestCheckName(t *testing.T) {
	for name, ok := range map[string]bool{"gpu": true, "gpu-api": true, "GPU": false, "": false, "coredns": false} {
		if err := CheckName(name); (err == nil) != ok {
			t.Errorf("CheckName(%q) = %v, want ok %v", name, err, ok)
		}
	}
}
