package version

import "testing"

func TestParseRelease(t *testing.T) {
	for in, want := range map[string]Release{
		"v1.37.3-stratum.0":        {Major: 1, Minor: 37, Patch: 3},
		"v1.37.3-stratum.2":        {Major: 1, Minor: 37, Patch: 3, Counter: 2},
		"v1.37.3-stratum.0-rc.1":   {Major: 1, Minor: 37, Patch: 3, RC: 1},
		"v1.37.10-stratum.1-rc.12": {Major: 1, Minor: 37, Patch: 10, Counter: 1, RC: 12},
	} {
		got, ok := ParseRelease(in)
		if !ok || got != want {
			t.Errorf("ParseRelease(%q) = %+v, %v; want %+v", in, got, ok, want)
		}
	}
	// Not an engine release: an unstamped build, a bare Kubernetes version, an
	// importer's own product version, a candidate numbered 0, leading zeros,
	// anything around the version, and a component too large for an int.
	for _, in := range []string{
		"", "v0.0.0-dev", "v1.37.3", "1.37.3-stratum.0", "v1.37.3-stratum", "v1.37.3-stratum.0-rc",
		"v1.37.3-stratum.0-rc.0", "v1.37.3-stratum.0-rc.01", "v1.37.03-stratum.0", "v1.37.3-stratum.00",
		"v1.37.3-stratum-pro.0-rc.1", "v1.37.3-stratum.0-rc.1-dirty", " v1.37.3-stratum.0", "v1.37.3-stratum.0\n",
		"v1.37.3-stratum.0+build", "v1.37.99999999999999999999-stratum.0",
	} {
		if got, ok := ParseRelease(in); ok {
			t.Errorf("ParseRelease(%q) = %+v, true; want it refused", in, got)
		}
	}
}

// TestReleaseCompare walks one release line in release order: every candidate
// precedes its release, candidates order by number rather than as text, and
// the counter and the patch each outrank what follows them.
func TestReleaseCompare(t *testing.T) {
	order := []string{
		"v1.36.9-stratum.0",
		"v1.37.2-stratum.0-rc.1",
		"v1.37.2-stratum.0-rc.2",
		"v1.37.2-stratum.0-rc.10",
		"v1.37.2-stratum.0",
		"v1.37.2-stratum.1-rc.1",
		"v1.37.2-stratum.1",
		"v1.37.3-stratum.0-rc.1",
		"v1.37.3-stratum.0",
		"v1.37.10-stratum.0-rc.1",
		"v1.38.0-stratum.0-rc.1",
		"v2.0.0-stratum.0-rc.1",
	}
	parse := func(s string) Release {
		r, ok := ParseRelease(s)
		if !ok {
			t.Fatalf("ParseRelease(%q) refused", s)
		}
		return r
	}
	for i, a := range order {
		for j, b := range order {
			want := 0
			switch {
			case i < j:
				want = -1
			case i > j:
				want = 1
			}
			if got := parse(a).Compare(parse(b)); got != want {
				t.Errorf("%s compared with %s = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestReleaseLines(t *testing.T) {
	a, _ := ParseRelease("v1.37.1-stratum.0-rc.3")
	b, _ := ParseRelease("v1.37.9-stratum.2")
	c, _ := ParseRelease("v1.38.0-stratum.0")
	d, _ := ParseRelease("v2.0.0-stratum.0")
	if !a.SameLine(b) || a.SameLine(c) || c.SameLine(d) {
		t.Errorf("SameLine: want only the two releases on one Kubernetes minor to share a line")
	}
	if !c.LineAfter(a) || a.LineAfter(c) || a.LineAfter(b) || !d.LineAfter(c) || c.LineAfter(d) {
		t.Errorf("LineAfter: want a later Kubernetes minor, or major, and nothing else")
	}
}
