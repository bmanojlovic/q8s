// Package servicecidr validates the IPv4 range q8s allocates ClusterIPs from
// and checks that it does not overlap a podman network.
package servicecidr

import (
	"fmt"
	"net"
	"sort"
	"strings"
)

// Default is the Service CIDR used when config.json does not set one. It is
// outside podman's built-in subnet pools (10.89.0.0/16, 10.90.0.0/15,
// 10.92.0.0/14, 10.96.0.0/11 and 10.128.0.0/9).
const Default = "172.30.0.0/16"

// Parse validates an IPv4 CIDR and returns its network.
func Parse(cidr string) (*net.IPNet, error) {
	if strings.TrimSpace(cidr) != cidr || cidr == "" {
		return nil, fmt.Errorf("invalid service CIDR %q", cidr)
	}
	ip, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("invalid service CIDR %q: %v", cidr, err)
	}
	_, bits := network.Mask.Size()
	if ip.To4() == nil || network.IP.To4() == nil || bits != 32 {
		return nil, fmt.Errorf("invalid service CIDR %q: only IPv4 is supported", cidr)
	}
	return network, nil
}

// Overlaps reports whether a and b share at least one address.
func Overlaps(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// Check rejects a Service CIDR that overlaps one of the given podman subnet
// pools or one of the given existing namespace network subnets. networks maps
// the podman network name to its first IPv4 subnet.
func Check(cidr string, pools []string, networks map[string]string) error {
	serviceNet, err := Parse(cidr)
	if err != nil {
		return err
	}
	for _, pool := range pools {
		poolNet, err := Parse(pool)
		if err != nil {
			// A malformed configured pool cannot allocate an address, so it
			// cannot collide with the Service CIDR either.
			continue
		}
		if Overlaps(serviceNet, poolNet) {
			return fmt.Errorf("service CIDR %s overlaps podman subnet pool %s", cidr, pool)
		}
	}
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		subnetNet, err := Parse(networks[name])
		if err != nil {
			continue
		}
		if Overlaps(serviceNet, subnetNet) {
			return fmt.Errorf("service CIDR %s overlaps the subnet %s of podman network %s", cidr, networks[name], name)
		}
	}
	return nil
}
