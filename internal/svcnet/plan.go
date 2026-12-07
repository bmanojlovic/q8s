// Package svcnet renders and applies the Service data plane: the nftables
// ruleset that DNATs ClusterIP traffic to pod backends and the extra
// aardvark-dns records that resolve Service names to the ClusterIP.
//
// Everything in this package that computes state from Kubernetes objects is
// pure. The applier runs host commands behind Runner and filesystem
// interfaces so it can be tested without podman, nft or a real network
// namespace.
package svcnet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Plan is the complete desired Service data plane. Namespaces are keyed by
// namespace name; Services and their ports/backends are sorted so rendering
// is deterministic.
type Plan struct {
	Namespaces map[string]*Namespace
}

// Namespace is the Service state of one Kubernetes namespace.
type Namespace struct {
	Name     string
	Subnet   string
	Services []Service
}

// Service is one ClusterIP Service with its rendered ports.
type Service struct {
	Namespace string
	Name      string
	UID       string
	ClusterIP string
	Ports     []Port
}

// Port is one Service port with the ready backends that resolve to it.
type Port struct {
	Name       string
	Port       int32
	Protocol   string // "tcp" or "udp"
	TargetPort int32
	Backends   []Backend
}

// Backend is one pod endpoint. Port is the resolved target port for the pod.
type Backend struct {
	IP   string
	Port int32
}

// Build computes the Plan from Services, Pods, the subnet of every namespace
// network and the host endpoint address. A Service without an IPv4 ClusterIP
// is ignored; so is an ExternalName Service. A pod is a backend when it is
// Ready, matches the Service selector, and has an IPv4 pod IP on the namespace
// network. A hostNetwork pod is a backend at hostEndpointIP instead; an empty
// hostEndpointIP disables that path.
func Build(services []*corev1.Service, pods []*corev1.Pod, subnets map[string]string, hostEndpointIP string) *Plan {
	plan := &Plan{Namespaces: make(map[string]*Namespace)}
	podsByNamespace := make(map[string][]*corev1.Pod)
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		podsByNamespace[pod.Namespace] = append(podsByNamespace[pod.Namespace], pod)
	}

	for _, svc := range services {
		if svc == nil || svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		clusterIP := ClusterIPv4(svc.Spec.ClusterIP)
		if clusterIP == "" {
			continue
		}
		ns := plan.Namespaces[svc.Namespace]
		if ns == nil {
			ns = &Namespace{Name: svc.Namespace, Subnet: subnets[svc.Namespace]}
			plan.Namespaces[svc.Namespace] = ns
		}
		ns.Services = append(ns.Services, buildService(svc, clusterIP, podsByNamespace[svc.Namespace], ns.Subnet, hostEndpointIP))
	}

	for _, ns := range plan.Namespaces {
		sort.Slice(ns.Services, func(i, j int) bool {
			if ns.Services[i].Name != ns.Services[j].Name {
				return ns.Services[i].Name < ns.Services[j].Name
			}
			return ns.Services[i].UID < ns.Services[j].UID
		})
	}
	return plan
}

// ClusterIPv4 returns the canonical IPv4 address of a ClusterIP, or "" for an
// empty value, "None", an IPv6 address or anything that is not an IP address.
func ClusterIPv4(clusterIP string) string {
	clusterIP = strings.TrimSpace(clusterIP)
	if clusterIP == "" || clusterIP == corev1.ClusterIPNone {
		return ""
	}
	ip := net.ParseIP(clusterIP)
	if ip == nil {
		return ""
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return ""
	}
	return ip4.String()
}

// HasClusterIP reports whether the Service has an explicit ClusterIP (not
// empty and not "None"). DNS aliases and the data plane use different rules:
// the data plane needs a valid IPv4 address, while a Service that has any
// ClusterIP must stop using pod-level NetworkAliases.
func HasClusterIP(clusterIP string) bool {
	clusterIP = strings.TrimSpace(clusterIP)
	return clusterIP != "" && clusterIP != corev1.ClusterIPNone
}

// LoopbackForClusterIP maps a ClusterIP to the host loopback address q8s uses
// for rootless hostNetwork pods: the low two octets of an address in a service
// CIDR of /16 or longer become 127.53.<A>.<B>. It returns false for an invalid
// address, an address outside the service CIDR, an IPv4 CIDR with a prefix
// shorter than /16, or invalid input.
func LoopbackForClusterIP(clusterIP, serviceCIDR string) (string, bool) {
	ip := net.ParseIP(strings.TrimSpace(clusterIP))
	if ip == nil || ip.To4() == nil {
		return "", false
	}
	ip4 := ip.To4()
	_, network, err := net.ParseCIDR(strings.TrimSpace(serviceCIDR))
	if err != nil || network.IP.To4() == nil {
		return "", false
	}
	ones, bits := network.Mask.Size()
	if bits != 32 || ones < 16 {
		return "", false
	}
	if !network.Contains(ip4) {
		return "", false
	}
	return fmt.Sprintf("127.53.%d.%d", ip4[2], ip4[3]), true
}

// NamespaceNames returns the namespaces in the plan in sorted order.
func (p *Plan) NamespaceNames() []string {
	if p == nil {
		return nil
	}
	names := make([]string, 0, len(p.Namespaces))
	for name := range p.Namespaces {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DNSRecords returns the records for one namespace, sorted by Service name.
func (n *Namespace) DNSRecords() []DNSRecord {
	if n == nil {
		return nil
	}
	services := append([]Service(nil), n.Services...)
	sort.Slice(services, func(i, j int) bool {
		if services[i].Name != services[j].Name {
			return services[i].Name < services[j].Name
		}
		return services[i].UID < services[j].UID
	})
	records := make([]DNSRecord, 0, len(services))
	for _, svc := range services {
		records = append(records, DNSRecord{
			ID:    DNSID(svc.UID, svc.Namespace, svc.Name),
			IPv4:  svc.ClusterIP,
			Names: DNSNames(svc.Namespace, svc.Name),
		})
	}
	return records
}

// DNSNames returns the names a Service is reachable by, in the order aardvark
// expects them in one record line.
func DNSNames(namespace, name string) []string {
	return []string{
		name,
		name + "." + namespace,
		name + "." + namespace + ".svc",
		name + "." + namespace + ".svc.cluster.local",
	}
}

// DNSID derives the stable 64-character aardvark record id for a Service.
// The first six characters are the q8s marker, the remaining 58 are SHA-256
// hexadecimal characters of the Service UID. A UID-less object (tests, an old
// store) falls back to namespace/name so the id is still stable.
func DNSID(uid, namespace, name string) string {
	seed := uid
	if seed == "" {
		seed = namespace + "/" + name
	}
	sum := sha256.Sum256([]byte(seed))
	return "q8ssvc" + hex.EncodeToString(sum[:])[:58]
}

func buildService(svc *corev1.Service, clusterIP string, pods []*corev1.Pod, subnet, hostEndpointIP string) Service {
	out := Service{
		Namespace: svc.Namespace,
		Name:      svc.Name,
		UID:       string(svc.UID),
		ClusterIP: clusterIP,
	}
	seenPorts := make(map[string]bool)
	for _, sp := range svc.Spec.Ports {
		protocol := strings.ToLower(string(sp.Protocol))
		if protocol == "" {
			protocol = "tcp"
		}
		if protocol != "tcp" && protocol != "udp" {
			// SCTP and unknown protocols have no data plane in this step.
			continue
		}
		if sp.Port < 1 || sp.Port > 65535 {
			continue
		}
		portKey := protocol + "/" + strconv.Itoa(int(sp.Port))
		if seenPorts[portKey] {
			// A duplicate (port, protocol) would render the same nft map key
			// twice; keep the first entry, as an Endpoints object would.
			continue
		}
		seenPorts[portKey] = true
		port := Port{
			Name:     sp.Name,
			Port:     sp.Port,
			Protocol: protocol,
		}
		seen := make(map[string]bool)
		for _, pod := range pods {
			if !podReady(pod) || !matchesSelector(pod.Labels, svc.Spec.Selector) {
				continue
			}
			var ip string
			if pod.Spec.HostNetwork {
				// A hostNetwork pod has no address on a namespace network.
				// Its endpoint is the address clients use to reach the host.
				ip = hostEndpointIP
			} else {
				ip = podIPv4(pod, subnet)
			}
			if ip == "" {
				continue
			}
			target, ok := targetPort(pod, sp)
			if !ok {
				continue
			}
			key := ip + ":" + strconv.Itoa(int(target))
			if seen[key] {
				continue
			}
			seen[key] = true
			port.Backends = append(port.Backends, Backend{IP: ip, Port: target})
		}
		sortBackends(port.Backends)
		if len(port.Backends) > 0 {
			port.TargetPort = port.Backends[0].Port
		}
		out.Ports = append(out.Ports, port)
	}
	sort.SliceStable(out.Ports, func(i, j int) bool {
		if out.Ports[i].Port != out.Ports[j].Port {
			return out.Ports[i].Port < out.Ports[j].Port
		}
		if out.Ports[i].Protocol != out.Ports[j].Protocol {
			return out.Ports[i].Protocol < out.Ports[j].Protocol
		}
		return out.Ports[i].Name < out.Ports[j].Name
	})
	return out
}

// PodReady is the endpoint readiness rule, as for Kubernetes Endpoints: a
// Running pod with Ready=True. Service DNAT and Ingress backends both use it.
func PodReady(pod *corev1.Pod) bool {
	return podReady(pod)
}

// podReady is the endpoint readiness rule: a Running pod with Ready=True.
func podReady(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// matchesSelector is Service.spec.selector matching: every key must be
// present with the same value, and an empty selector matches nothing.
func matchesSelector(labels, selector map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for key, value := range selector {
		if labels[key] != value {
			return false
		}
	}
	return true
}

// podIPv4 returns the pod address on the namespace network. status.podIP is
// preferred when it is inside subnet; status.podIPs covers a pod that has
// several addresses. A pod without a usable IPv4 address has no backend.
func podIPv4(pod *corev1.Pod, subnet string) string {
	var candidates []string
	if pod.Status.PodIP != "" {
		candidates = append(candidates, pod.Status.PodIP)
	}
	for _, pip := range pod.Status.PodIPs {
		if pip.IP != "" {
			candidates = append(candidates, pip.IP)
		}
	}
	var network *net.IPNet
	if subnet != "" {
		_, parsed, err := net.ParseCIDR(subnet)
		if err == nil {
			network = parsed
		}
	}
	for _, candidate := range candidates {
		ip := net.ParseIP(candidate)
		if ip == nil || ip.To4() == nil {
			continue
		}
		if network != nil && !network.Contains(ip) {
			continue
		}
		return ip.To4().String()
	}
	return ""
}

// targetPort resolves Service.spec.ports[].targetPort for one pod. A numeric
// port is used as is; a named port is looked up in the pod's app containers.
// An unresolvable named port skips the pod for this Service port.
func targetPort(pod *corev1.Pod, sp corev1.ServicePort) (int32, bool) {
	if sp.TargetPort.Type == intstr.Int {
		if sp.TargetPort.IntVal == 0 {
			if sp.Port < 1 || sp.Port > 65535 {
				return 0, false
			}
			return sp.Port, true
		}
		if sp.TargetPort.IntVal < 1 || sp.TargetPort.IntVal > 65535 {
			return 0, false
		}
		return sp.TargetPort.IntVal, true
	}
	name := sp.TargetPort.StrVal
	if name == "" {
		if sp.Port < 1 || sp.Port > 65535 {
			return 0, false
		}
		return sp.Port, true
	}
	for _, container := range pod.Spec.Containers {
		for _, port := range container.Ports {
			if port.Name == name && port.ContainerPort > 0 {
				return port.ContainerPort, true
			}
		}
	}
	return 0, false
}

func sortBackends(backends []Backend) {
	sort.SliceStable(backends, func(i, j int) bool {
		a := net.ParseIP(backends[i].IP).To4()
		b := net.ParseIP(backends[j].IP).To4()
		if a != nil && b != nil {
			if cmp := bytes.Compare(a, b); cmp != 0 {
				return cmp < 0
			}
		} else if backends[i].IP != backends[j].IP {
			return backends[i].IP < backends[j].IP
		}
		return backends[i].Port < backends[j].Port
	})
}
