package profiletest

import (
	"strings"
	"testing"
)

// The fixture validates, and with the all-interfaces reverse-path filter a
// cis profile set before Cilium's check, it is refused at registration.
func TestHardenedRefusesTheAllInterfacesReversePathFilter(t *testing.T) {
	p := Profile()
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	p.Sysctls = append(p.Sysctls, "net.ipv4.conf.all.rp_filter=1")
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "Cilium sets") {
		t.Errorf("Validate with net.ipv4.conf.all.rp_filter=1 = %v, want the Cilium refusal", err)
	}
}
