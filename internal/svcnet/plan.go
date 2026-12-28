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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// ServicePort is one Service port the data plane uses. TargetPort is the
// Service's targetPort value as written; EndpointPort carries the value
// resolved for one pod.
type ServicePort struct {
	Name       string
	Port       int32
	Protocol   string
	TargetPort intstr.IntOrString
}

// EndpointPort is the target port one pod resolves for a ServicePort.
// Resolved is false when a named target port does not exist in the pod; the
// pod is then left out for that port.
type EndpointPort struct {
	Name     string
	Port     int32
	Protocol string
	Resolved bool
}

// EndpointPod is one pod selected by a Service. IP is the address the data
// plane uses for it: the pod IP, or the host endpoint address for a
// hostNetwork pod. Ports has one entry per ServicePort, in the same order.
type EndpointPod struct {
	Pod         *corev1.Pod
	IP          string
	Ready       bool
	Terminating bool
	Ports       []EndpointPort
}

// Endpoints is the derived endpoint state of one Service. It contains the
// same address and target-port decisions Build uses for the DNAT plan, so the
// two views cannot disagree. Every pod matching the selector is included,
// ready or not, as long as it has an address and at least one resolved port.
type Endpoints struct {
	Namespace         string
	Name              string
	UID               string
	Labels            map[string]string
	CreationTimestamp metav1.Time
	Ports             []ServicePort
	Pods              []EndpointPod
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

// BuildEndpoints derives the endpoint state of every Service that has a
// non-empty selector and is not ExternalName. A Service without a selector
// has no derived endpoints: q8s does not support hand-written Endpoints
// objects. Headless Services with a selector are included; Build ignores them
// for DNAT because they have no ClusterIP.
func BuildEndpoints(services []*corev1.Service, pods []*corev1.Pod, subnets map[string]string, hostEndpointIP string) []Endpoints {
	podsByNamespace := make(map[string][]*corev1.Pod)
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		podsByNamespace[pod.Namespace] = append(podsByNamespace[pod.Namespace], pod)
	}
	result := make([]Endpoints, 0, len(services))
	for _, svc := range services {
		if svc == nil || svc.Spec.Type == corev1.ServiceTypeExternalName || len(svc.Spec.Selector) == 0 {
			continue
		}
		result = append(result, buildEndpoints(svc, podsByNamespace[svc.Namespace], subnets[svc.Namespace], hostEndpointIP))
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Namespace != result[j].Namespace {
			return result[i].Namespace < result[j].Namespace
		}
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].UID < result[j].UID
	})
	return result
}

func buildEndpoints(svc *corev1.Service, pods []*corev1.Pod, subnet, hostEndpointIP string) Endpoints {
	out := Endpoints{
		Namespace:         svc.Namespace,
		Name:              svc.Name,
		UID:               string(svc.UID),
		Labels:            copyLabels(svc.Labels),
		CreationTimestamp: svc.CreationTimestamp,
		Ports:             dataPlanePorts(svc),
	}
	for _, pod := range pods {
		if pod == nil || !matchesSelector(pod.Labels, svc.Spec.Selector) {
			continue
		}
		ip := endpointAddress(pod, subnet, hostEndpointIP)
		if ip == "" {
			continue
		}
		terminating := pod.DeletionTimestamp != nil
		// A terminating pod is never ready: its address stays visible but
		// must not receive new traffic.
		ready := podReady(pod) && !terminating
		ports := make([]EndpointPort, len(out.Ports))
		resolved := 0
		for i, sp := range out.Ports {
			ports[i] = EndpointPort{Name: sp.Name, Protocol: sp.Protocol}
			target, ok := resolveTargetPort(pod, sp.TargetPort, sp.Port)
			if !ok {
				continue
			}
			ports[i].Port = target
			ports[i].Resolved = true
			resolved++
		}
		// A pod that resolves none of the Service's ports cannot serve it.
		// A Service with no ports still gets its matching pods.
		if len(out.Ports) > 0 && resolved == 0 {
			continue
		}
		out.Pods = append(out.Pods, EndpointPod{
			Pod:         pod,
			IP:          ip,
			Ready:       ready,
			Terminating: terminating,
			Ports:       ports,
		})
	}
	sortEndpointPods(out.Pods)
	return out
}

// dataPlanePorts returns the Service ports Build uses, in spec order, with
// the protocol normalized and invalid or duplicate (port, protocol) entries
// removed. A duplicate is kept once, as the data plane and Endpoints do.
func dataPlanePorts(svc *corev1.Service) []ServicePort {
	var out []ServicePort
	seen := make(map[string]bool)
	for _, sp := range svc.Spec.Ports {
		protocol := strings.ToLower(string(sp.Protocol))
		if protocol == "" {
			protocol = "tcp"
		}
		if protocol != "tcp" && protocol != "udp" {
			continue
		}
		if sp.Port < 1 || sp.Port > 65535 {
			continue
		}
		key := protocol + "/" + strconv.Itoa(int(sp.Port))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ServicePort{
			Name:       sp.Name,
			Port:       sp.Port,
			Protocol:   protocol,
			TargetPort: sp.TargetPort,
		})
	}
	return out
}

func copyLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[key] = value
	}
	return out
}

// endpointAddress is the address svcnet uses for a backend: the pod IP on the
// namespace network, or the host endpoint address for a hostNetwork pod.
func endpointAddress(pod *corev1.Pod, subnet, hostEndpointIP string) string {
	if pod.Spec.HostNetwork {
		return hostEndpointIP
	}
	if pod.Spec.PodNetwork != nil && *pod.Spec.PodNetwork == corev1.PodNetworkIsolated {
		return ""
	}
	return podIPv4(pod, subnet)
}

func sortEndpointPods(pods []EndpointPod) {
	sort.SliceStable(pods, func(i, j int) bool {
		a := net.ParseIP(pods[i].IP).To4()
		b := net.ParseIP(pods[j].IP).To4()
		if a != nil && b != nil {
			if cmp := bytes.Compare(a, b); cmp != 0 {
				return cmp < 0
			}
		} else if pods[i].IP != pods[j].IP {
			return pods[i].IP < pods[j].IP
		}
		if pods[i].Pod.Name != pods[j].Pod.Name {
			return pods[i].Pod.Name < pods[j].Pod.Name
		}
		return string(pods[i].Pod.UID) < string(pods[j].Pod.UID)
	})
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
	endpoints := buildEndpoints(svc, pods, subnet, hostEndpointIP)
	for i, sp := range endpoints.Ports {
		port := Port{
			Name:     sp.Name,
			Port:     sp.Port,
			Protocol: sp.Protocol,
		}
		seen := make(map[string]bool)
		for _, endpoint := range endpoints.Pods {
			if !endpoint.Ready || !endpoint.Ports[i].Resolved {
				continue
			}
			target := endpoint.Ports[i].Port
			key := endpoint.IP + ":" + strconv.Itoa(int(target))
			if seen[key] {
				continue
			}
			seen[key] = true
			port.Backends = append(port.Backends, Backend{IP: endpoint.IP, Port: target})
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
// resolveTargetPort resolves one targetPort for one pod. A numeric port is
// used as is; a named port is looked up in the pod's app containers. An
// unresolvable named port skips the pod for this Service port.
func resolveTargetPort(pod *corev1.Pod, target intstr.IntOrString, port int32) (int32, bool) {
	if target.Type == intstr.Int {
		if target.IntVal == 0 {
			if port < 1 || port > 65535 {
				return 0, false
			}
			return port, true
		}
		if target.IntVal < 1 || target.IntVal > 65535 {
			return 0, false
		}
		return target.IntVal, true
	}
	name := target.StrVal
	if name == "" {
		if port < 1 || port > 65535 {
			return 0, false
		}
		return port, true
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
