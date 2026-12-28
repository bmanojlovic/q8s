package store

import (
	"errors"
	"fmt"
	"net"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/quadlet"
)

// ErrPodIPRangeFull reports that every address q8s may assign on a namespace
// network is already taken. Callers keep the pod Pending instead of falling
// back to a podman-assigned address, which would not be stable across a
// container restart.
var ErrPodIPRangeFull = errors.New("no free pod IP address in the namespace network")

// podIPRange is the closed interval of addresses q8s may assign to pods on a
// namespace network. It excludes the network address, the gateway (the first
// host address) and the last usable address, which is Traefik's pinned
// attach-all-networks address on every namespace network.
type podIPRange struct {
	first uint32
	last  uint32
}

func (r podIPRange) contains(value uint32) bool {
	return value >= r.first && value <= r.last
}

// podIPRangeForSubnet parses the first IPv4 subnet of a namespace network.
// q8s allocates from the top of the range downward: podman's own IPAM hands
// out dynamic addresses from the bottom, so fixed and dynamic addresses do
// not meet until the network is nearly full.
func podIPRangeForSubnet(subnet string) (podIPRange, error) {
	ip, network, err := net.ParseCIDR(subnet)
	if err != nil {
		return podIPRange{}, fmt.Errorf("%q is not a valid CIDR: %w", subnet, err)
	}
	ones, bits := network.Mask.Size()
	if ip.To4() == nil || network.IP.To4() == nil || bits != 32 || ones > 30 {
		return podIPRange{}, fmt.Errorf("%q is not an IPv4 CIDR with a prefix of /30 or shorter", subnet)
	}
	base := ipToUint32(network.IP.To4())
	broadcast := base + uint32((uint64(1)<<(32-ones))-1)
	// base+1 is the gateway, broadcast-1 is the last usable address (Traefik's
	// pinned address). A /30 has no address left between them.
	return podIPRange{first: base + 2, last: broadcast - 2}, nil
}

// AssignPodIP gives a stored pod the fixed IPv4 address it keeps for its
// lifetime. The address is allocated under the store lock from the top of the
// namespace subnet, considering every stored pod of the same namespace
// (stopped ones included), so it survives a q8s restart without extra
// bookkeeping. preferred is the address the pod already has; it is kept when
// it is inside the allocatable range and no other stored pod uses it.
func (s *Store) AssignPodIP(ns, name, subnet, preferred string) (string, error) {
	var assigned string
	err := s.mutate(func() (bool, error) {
		key := types.NamespacedName{Namespace: ns, Name: name}
		pod, ok := s.pods[key]
		if !ok {
			return false, fmt.Errorf("pod %q not found in namespace %q", name, ns)
		}
		ip, err := s.nextFreePodIPLocked(ns, subnet, key, "", preferred)
		if err != nil {
			return false, err
		}
		assigned = ip
		bound := s.bindPodToNodeLocked(pod, true)
		if pod.Status.PodIP == ip && len(pod.Status.PodIPs) == 1 && pod.Status.PodIPs[0].IP == ip {
			if !bound {
				return false, nil
			}
			pod.ResourceVersion = s.incRV()
			return true, nil
		}
		pod.Status.PodIP = ip
		pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
		s.bindPodToNodeLocked(pod, true)
		pod.ResourceVersion = s.incRV()
		return true, nil
	})
	if err != nil {
		return "", err
	}
	return assigned, nil
}

// AssignJobPodIP gives a stored Job the fixed address its run pod uses. A Job
// is rendered directly from its object rather than from a stored Pod, so its
// address is kept in the server-owned AnnotationPodIP annotation; deletion of
// the Job releases it, because allocation is derived from the stored objects.
// The address is unique among the stored pods and Jobs of the namespace.
func (s *Store) AssignJobPodIP(ns, name, subnet, preferred string) (string, error) {
	var assigned string
	err := s.mutate(func() (bool, error) {
		key := types.NamespacedName{Namespace: ns, Name: name}
		job, ok := s.jobs[key]
		if !ok {
			return false, fmt.Errorf("job %q not found in namespace %q", name, ns)
		}
		ip, err := s.nextFreePodIPLocked(ns, subnet, types.NamespacedName{}, name, preferred)
		if err != nil {
			return false, err
		}
		assigned = ip
		if job.Annotations != nil && job.Annotations[quadlet.AnnotationPodIP] == ip {
			return false, nil
		}
		if job.Annotations == nil {
			job.Annotations = make(map[string]string)
		}
		job.Annotations[quadlet.AnnotationPodIP] = ip
		job.ResourceVersion = s.incRV()
		return true, nil
	})
	if err != nil {
		return "", err
	}
	return assigned, nil
}

// ClearJobPodIP removes a Job's fixed address annotation, for a Job whose
// template changed to hostNetwork.
func (s *Store) ClearJobPodIP(ns, name string) error {
	return s.mutate(func() (bool, error) {
		key := types.NamespacedName{Namespace: ns, Name: name}
		job, ok := s.jobs[key]
		if !ok {
			return false, fmt.Errorf("job %q not found in namespace %q", name, ns)
		}
		if job.Annotations == nil || job.Annotations[quadlet.AnnotationPodIP] == "" {
			return false, nil
		}
		delete(job.Annotations, quadlet.AnnotationPodIP)
		job.ResourceVersion = s.incRV()
		return true, nil
	})
}

// SetPodIP records a fixed pod address that is not allocated from the
// namespace subnet, such as the node address a hostNetwork pod reports. The
// caller is responsible for deciding that the address must change; the
// observation path (UpdatePodIP) never calls this.
func (s *Store) SetPodIP(ns, name, ip string) error {
	if ip == "" {
		return nil
	}
	return s.mutate(func() (bool, error) {
		key := types.NamespacedName{Namespace: ns, Name: name}
		pod, ok := s.pods[key]
		if !ok {
			return false, fmt.Errorf("pod %q not found in namespace %q", name, ns)
		}
		bound := s.bindPodToNodeLocked(pod, true)
		if pod.Status.PodIP == ip && len(pod.Status.PodIPs) == 1 && pod.Status.PodIPs[0].IP == ip {
			if !bound {
				return false, nil
			}
			pod.ResourceVersion = s.incRV()
			return true, nil
		}
		pod.Status.PodIP = ip
		pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
		s.bindPodToNodeLocked(pod, true)
		pod.ResourceVersion = s.incRV()
		return true, nil
	})
}

// NextPodIP returns the address AssignPodIP would give a pod right now,
// without storing anything. Dry-run requests use it so their response carries
// the address the real create would use.
func (s *Store) NextPodIP(ns, subnet, preferred string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nextFreePodIPLocked(ns, subnet, types.NamespacedName{}, "", preferred)
}

// nextFreePodIPLocked returns preferred when it is usable, otherwise the
// highest free address of the namespace subnet. The caller holds s.mu.
func (s *Store) nextFreePodIPLocked(ns, subnet string, excludePod types.NamespacedName, excludeJob, preferred string) (string, error) {
	ipRange, err := podIPRangeForSubnet(subnet)
	if err != nil {
		return "", err
	}
	used := s.podIPsInUseLocked(ns, excludePod, excludeJob)
	if ip, ok := normalizeIPv4(preferred); ok {
		if value := ipToUint32(net.ParseIP(ip).To4()); ipRange.contains(value) && !used[ip] {
			return ip, nil
		}
	}
	if ipRange.first > ipRange.last {
		return "", fmt.Errorf("%w: namespace %q subnet %s", ErrPodIPRangeFull, ns, subnet)
	}
	for value := ipRange.last; ; value-- {
		ip := uint32ToIP(value).String()
		if !used[ip] {
			return ip, nil
		}
		if value == ipRange.first {
			break
		}
	}
	return "", fmt.Errorf("%w: namespace %q subnet %s", ErrPodIPRangeFull, ns, subnet)
}

// podIPsInUseLocked returns every IPv4 address assigned to a stored pod or
// Job of ns, except the pod named by excludePod and the Job named by
// excludeJob. status.podIPs covers a pod that carries more than one address; a
// Job's address is its AnnotationPodIP. The caller holds s.mu.
func (s *Store) podIPsInUseLocked(ns string, excludePod types.NamespacedName, excludeJob string) map[string]bool {
	used := make(map[string]bool)
	for key, pod := range s.pods {
		if key.Namespace != ns || key == excludePod {
			continue
		}
		// A hostNetwork or isolated pod is not on the namespace network and
		// does not consume one of its addresses.
		if pod.Spec.HostNetwork || quadlet.PodNetworkIsolated(&pod.Spec) {
			continue
		}
		if ip, ok := normalizeIPv4(pod.Status.PodIP); ok {
			used[ip] = true
		}
		for _, candidate := range pod.Status.PodIPs {
			if ip, ok := normalizeIPv4(candidate.IP); ok {
				used[ip] = true
			}
		}
	}
	for key, job := range s.jobs {
		if key.Namespace != ns || key.Name == excludeJob {
			continue
		}
		if quadlet.PodNetworkIsolated(&job.Spec.Template.Spec) {
			continue
		}
		if ip, ok := normalizeIPv4(job.Annotations[quadlet.AnnotationPodIP]); ok {
			used[ip] = true
		}
	}
	return used
}

// normalizeIPv4 returns the canonical IPv4 form of an address, or ok=false
// for an empty or non-IPv4 value.
func normalizeIPv4(value string) (string, bool) {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return "", false
	}
	return ip.To4().String(), true
}
