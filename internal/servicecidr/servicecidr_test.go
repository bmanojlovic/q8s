package servicecidr

import (
	"net"
	"strings"
	"testing"
)

func TestParseRejectsIPv6AndInvalidRanges(t *testing.T) {
	for _, cidr := range []string{"", "not-a-cidr", "192.0.2.0", "fd00::/64", " 192.0.2.0/24"} {
		if _, err := Parse(cidr); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", cidr)
		}
	}
}

func TestCheckRejectsSubnetPoolOverlap(t *testing.T) {
	err := Check("10.96.0.0/16", []string{"10.96.0.0/11", "192.0.2.0/24"}, nil)
	if err == nil {
		t.Fatal("Check accepted a CIDR inside a podman subnet pool")
	}
	if !strings.Contains(err.Error(), "overlaps podman subnet pool 10.96.0.0/11") {
		t.Errorf("error = %q, want the overlapping pool", err)
	}
}

func TestCheckRejectsNamespaceNetworkOverlap(t *testing.T) {
	networks := map[string]string{
		"q8s-demo":    "192.0.2.128/25",
		"q8s-default": "198.51.100.0/24",
	}
	err := Check("192.0.2.0/24", []string{"10.96.0.0/11"}, networks)
	if err == nil {
		t.Fatal("Check accepted a CIDR overlapping a namespace network")
	}
	if !strings.Contains(err.Error(), "overlaps the subnet 192.0.2.128/25 of podman network q8s-demo") {
		t.Errorf("error = %q, want the overlapping namespace network", err)
	}
}

func TestCheckAcceptsFreeRange(t *testing.T) {
	networks := map[string]string{
		"q8s-demo": "198.51.100.0/24",
	}
	if err := Check("192.0.2.0/24", []string{"10.96.0.0/11"}, networks); err != nil {
		t.Fatalf("Check rejected a free range: %v", err)
	}
}

func TestOverlaps(t *testing.T) {
	a := mustNetwork(t, "192.0.2.0/24")
	b := mustNetwork(t, "192.0.2.128/25")
	c := mustNetwork(t, "198.51.100.0/24")
	if !Overlaps(a, b) || !Overlaps(b, a) {
		t.Error("contained CIDRs do not report an overlap")
	}
	if Overlaps(a, c) {
		t.Error("disjoint CIDRs report an overlap")
	}
}

func mustNetwork(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return network
}
