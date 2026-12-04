package version

import (
	"math"
	"regexp"
	"strconv"
)

// Release is a stratum release version, v<kubernetes>-stratum.<N>[-rc.<M>]:
// the form tools/version.sh derives and StratumVersion is stamped with.
type Release struct {
	Major, Minor, Patch int // the Kubernetes version the release is built on
	Counter             int // N, the re-release counter on that Kubernetes version
	RC                  int // M of a release candidate; 0 for the release itself
}

// Anchored and exact: a version an importer reports for its own product, or an
// unstamped build's placeholder, must not be read as an engine release.
var releaseRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-stratum\.(0|[1-9][0-9]*)(?:-rc\.([1-9][0-9]*))?$`)

// ParseRelease reads s as a stratum release version. ok is false for anything
// else, including a component that overflows an int.
func ParseRelease(s string) (Release, bool) {
	m := releaseRe.FindStringSubmatch(s)
	if m == nil {
		return Release{}, false
	}
	var n [5]int
	for i := range n {
		if m[i+1] == "" {
			continue
		}
		v, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Release{}, false
		}
		n[i] = v
	}
	return Release{Major: n[0], Minor: n[1], Patch: n[2], Counter: n[3], RC: n[4]}, true
}

// Compare orders two releases, returning -1, 0 or +1: by Kubernetes version,
// then the counter, then the candidate number, where a release candidate
// precedes the release it rehearses. The order is the order of release on one
// release line only; across lines a later patch of an older line can carry a
// change an earlier patch of a newer line does not, so compare within a line
// (SameLine) and reason about lines separately.
func (r Release) Compare(o Release) int {
	// A candidate sorts below its release, which has no candidate number.
	rc := func(n int) int {
		if n == 0 {
			return math.MaxInt
		}
		return n
	}
	for _, p := range [5][2]int{
		{r.Major, o.Major}, {r.Minor, o.Minor}, {r.Patch, o.Patch}, {r.Counter, o.Counter}, {rc(r.RC), rc(o.RC)},
	} {
		if p[0] != p[1] {
			if p[0] < p[1] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// SameLine reports whether r and o are on one release line: the same
// Kubernetes minor version.
func (r Release) SameLine(o Release) bool { return r.Major == o.Major && r.Minor == o.Minor }

// LineAfter reports whether r's release line is newer than o's.
func (r Release) LineAfter(o Release) bool {
	return r.Major > o.Major || (r.Major == o.Major && r.Minor > o.Minor)
}
