package registry

import "testing"

func TestCertsDirNameHasNoColonOnWindows(t *testing.T) {
	for in, want := range map[string]string{
		"registry.corp:5000": "registry.corp_5000_",
		"docker.io":          "docker.io",
		"[::1]:5000":         "[1]_5000_",
		"[::1]":              "[1]",
		"[fd00::10]:443":     "[fd0010]_443_",
		"*":                  "_default",
	} {
		if got := certsDirName(in); got != want {
			t.Errorf("certsDirName(%q) = %q; want %q", in, got, want)
		}
	}
}
