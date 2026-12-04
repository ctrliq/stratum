package k8sutil

import "testing"

func TestParseUserCertMax(t *testing.T) {
	for s, want := range map[string]int32{"600": 600, "2592000": 2592000, "2147483647": 2147483647} {
		if got, err := ParseUserCertMax(s); err != nil || got != want {
			t.Errorf("ParseUserCertMax(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"", "30d", "599", "-1", "2147483648", "600.0", " 600"} {
		got, err := ParseUserCertMax(s)
		want := `maxExpirationSeconds is "` + s + `", want whole seconds from 600 to 2147483647`
		if err == nil || err.Error() != want {
			t.Errorf("ParseUserCertMax(%q) = %d, %v; want the error %q", s, got, err, want)
		}
	}
}
