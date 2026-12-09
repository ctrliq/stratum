//go:build unix

package cridial

import "testing"

func TestTargetAcceptsAPathWithOrWithoutTheScheme(t *testing.T) {
	for _, in := range []string{"/run/x.sock", "unix:///run/x.sock"} {
		got, opts := Target(in)
		if got != "unix:///run/x.sock" || len(opts) != 0 {
			t.Errorf("Target(%q) = %q, %d options; want unix:///run/x.sock and none", in, got, len(opts))
		}
	}
}
