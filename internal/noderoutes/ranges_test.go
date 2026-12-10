package noderoutes

import (
	"net/netip"
	"testing"
)

func TestRangesFindTheOverlapEitherWay(t *testing.T) {
	r := newRanges()
	r.take(netip.MustParsePrefix("10.245.2.0/24"), "a")
	r.take(netip.MustParsePrefix("10.245.4.0/23"), "b")
	for _, tc := range []struct {
		p    string
		want string
	}{
		{"10.245.2.0/24", "10.245.2.0/24"},
		{"10.245.2.128/25", "10.245.2.0/24"},
		{"10.245.2.0/23", "10.245.2.0/24"},
		{"10.245.0.0/16", "10.245.2.0/24"},
		{"10.245.5.0/24", "10.245.4.0/23"},
		{"10.245.4.0/22", "10.245.4.0/23"},
		{"10.245.3.0/24", ""},
		{"10.245.6.0/23", ""},
		{"10.244.0.0/16", ""},
	} {
		got, ok := r.overlapping(netip.MustParsePrefix(tc.p))
		if tc.want == "" {
			if ok {
				t.Errorf("%s: overlaps %s, want none", tc.p, got)
			}
			continue
		}
		if !ok || got != netip.MustParsePrefix(tc.want) {
			t.Errorf("%s: overlaps %v (%v), want %s", tc.p, got, ok, tc.want)
		}
	}
}

func TestRangesAgreeWithPrefixOverlaps(t *testing.T) {
	r := newRanges()
	var taken []netip.Prefix
	for i := 0; i < 64; i += 3 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 245, byte(i), 0}), 24)
		r.take(p, "n")
		taken = append(taken, p)
	}
	for bits := 16; bits <= 26; bits++ {
		for i := 0; i < 64; i++ {
			p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 245, byte(i), 0}), bits).Masked()
			want := false
			for _, o := range taken {
				want = want || o.Overlaps(p)
			}
			if _, got := r.overlapping(p); got != want {
				t.Errorf("%s: overlapping = %v, Prefix.Overlaps says %v", p, got, want)
			}
		}
	}
}
