package cridial

import "testing"

func TestPipePathAcceptsBothSpellings(t *testing.T) {
	const want = `\\.\pipe\stratum-containerd`
	for _, in := range []string{want, "npipe:////./pipe/stratum-containerd"} {
		if got := pipePath(in); got != want {
			t.Errorf("pipePath(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestTargetDialsThroughThePipeDialer(t *testing.T) {
	got, opts := Target("npipe:////./pipe/x")
	if got != `passthrough:///\\.\pipe\x` || len(opts) != 1 {
		t.Errorf("Target = %q, %d options", got, len(opts))
	}
}
