package server

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
)

// podCIDRRefreshInterval bounds how long a node GET may reuse a pod CIDR
// without checking the namespace networks again. Namespace network create and
// delete invalidate the cache directly; the interval only covers a network
// that appears or disappears without going through those paths.
const podCIDRRefreshInterval = 60 * time.Second

// podCIDRCache holds the last computed node.spec.podCIDR. The zero value is
// ready to use, so tests that build a Server literal directly still work.
type podCIDRCache struct {
	mu      sync.Mutex
	cidr    string
	valid   bool
	expires time.Time
}

func (c *podCIDRCache) get() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || time.Now().After(c.expires) {
		return "", false
	}
	return c.cidr, true
}

func (c *podCIDRCache) set(cidr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cidr = cidr
	c.valid = true
	c.expires = time.Now().Add(podCIDRRefreshInterval)
}

// invalidatePodCIDR forgets the cached pod CIDR. It is called when a namespace
// network is created or deleted, so a node GET reflects the new set of
// subnets immediately instead of waiting for the refresh interval.
func (s *Server) invalidatePodCIDR() {
	s.podCIDR.mu.Lock()
	s.podCIDR.valid = false
	s.podCIDR.expires = time.Time{}
	s.podCIDR.mu.Unlock()
}

// nodePodCIDR returns the IPv4 CIDR reported as node.spec.podCIDR and the
// single entry of node.spec.podCIDRs. It is empty when no namespace network
// exists yet. The result is cached: a node GET must not shell out to podman
// for every network on every request.
func (s *Server) nodePodCIDR() string {
	if cidr, ok := s.podCIDR.get(); ok {
		return cidr
	}
	cidr := s.computePodCIDR()
	s.podCIDR.set(cidr)
	return cidr
}

// computePodCIDR derives the node CIDR from every existing q8s namespace
// network. If podman's configured subnet pool covers all of them, the first
// covering pool base is reported so the value stays stable while namespaces
// come and go. Otherwise the smallest CIDR covering every subnet is used.
func (s *Server) computePodCIDR() string {
	if s.config.Store == nil || s.network == nil || s.network.ops == nil {
		return ""
	}

	subnets := make([]string, 0)
	for _, ns := range s.config.Store.Namespaces() {
		subnet, err := s.subnetForNamespace(ns.Name)
		if err != nil {
			continue
		}
		if _, _, err := net.ParseCIDR(subnet); err != nil {
			continue
		}
		subnets = append(subnets, subnet)
	}
	if len(subnets) == 0 {
		return ""
	}

	if pools, ok := s.network.ops.(subnetPoolOps); ok {
		if cidr := firstPoolCovering(pools.SubnetPools(), subnets); cidr != "" {
			return cidr
		}
	}
	return smallestCoveringIPv4CIDR(subnets)
}

// subnetPoolOps is implemented by network operations that can report podman's
// configured default subnet pool. It is optional so test fakes only need the
// operations they exercise.
type subnetPoolOps interface {
	SubnetPools() []string
}

// firstPoolCovering returns the first pool base that contains every subnet.
// Podman hands out namespace subnets from these pools, so a pool base is the
// stable value clients should trust as the pod network even as the set of
// allocated subnets changes.
func firstPoolCovering(pools, subnets []string) string {
	for _, pool := range pools {
		_, base, err := net.ParseCIDR(pool)
		if err != nil || base.IP.To4() == nil {
			continue
		}
		covered := true
		for _, subnet := range subnets {
			if !cidrContainsCIDR(base, subnet) {
				covered = false
				break
			}
		}
		if covered {
			return base.String()
		}
	}
	return ""
}

// cidrContainsCIDR reports whether outer contains every address of inner. The
// two ranges are CIDRs, so checking the prefix length and the network address
// is enough.
func cidrContainsCIDR(outer *net.IPNet, inner string) bool {
	_, innerNet, err := net.ParseCIDR(inner)
	if err != nil || innerNet.IP.To4() == nil {
		return false
	}
	outerOnes, outerBits := outer.Mask.Size()
	innerOnes, innerBits := innerNet.Mask.Size()
	if outerBits != 32 || innerBits != 32 || outerOnes > innerOnes {
		return false
	}
	return outer.Contains(innerNet.IP)
}

// smallestCoveringIPv4CIDR returns the least specific-range IPv4 CIDR that
// covers every subnet: the common prefix of the lowest and highest address in
// the set. For 10.89.0.0/24 and 10.89.3.0/24 that is 10.89.0.0/22.
func smallestCoveringIPv4CIDR(subnets []string) string {
	var min, max uint32
	first := true
	for _, subnet := range subnets {
		_, network, err := net.ParseCIDR(subnet)
		if err != nil || network.IP.To4() == nil {
			continue
		}
		start := ipv4ToUint32(network.IP)
		mask := binary.BigEndian.Uint32(network.Mask)
		end := start | ^mask
		if first {
			min, max, first = start, end, false
			continue
		}
		if start < min {
			min = start
		}
		if end > max {
			max = end
		}
	}
	if first {
		return ""
	}

	ones := 32
	for diff := min ^ max; diff != 0; diff >>= 1 {
		ones--
	}
	var mask uint32
	if ones > 0 {
		mask = ^uint32(0) << (32 - ones)
	}
	base := min & mask
	return fmt.Sprintf("%s/%d", uint32ToIPv4(base), ones)
}

func ipv4ToUint32(ip net.IP) uint32 {
	return binary.BigEndian.Uint32(ip.To4())
}

func uint32ToIPv4(v uint32) string {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).String()
}
