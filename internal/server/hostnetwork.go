package server

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
	"q8s/pkg/install"
)

// hostNetworkNeedsServiceNames reports whether a pod spec asks for the
// ClusterIP aliases a hostNetwork pod only gets with
// dnsPolicy: ClusterFirstWithHostNet.
func hostNetworkNeedsServiceNames(spec *corev1.PodSpec) bool {
	return spec != nil && spec.HostNetwork && spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet
}

// hostNetworkEndpointAddress is the address a Service backend on a
// hostNetwork pod has. Rootful it is the node InternalIP, the address the node
// status reports. Rootless the namespace network cannot reach the host
// address, so podman maps host.containers.internal to HostGatewayIP instead.
func (s *Server) hostNetworkEndpointAddress() string {
	if s.config.Mode == systemd.ModeRootless {
		if ip := strings.TrimSpace(s.config.HostGatewayIP); ip != "" {
			return ip
		}
		return install.DefaultHostGatewayIP
	}
	return getInternalIP()
}

// hostNetworkBackendAddress is where Traefik, a container on the namespace
// networks, dials a hostNetwork pod that publishes no hostPort: the host
// endpoint address the Service network also uses (the node InternalIP when
// rootful, the host gateway address when rootless) with the container port,
// which is what the pod's k8s endpoint (status.podIP:targetPort) would be.
// It returns "" when there is no usable address.
func (s *Server) hostNetworkBackendAddress(port int32) string {
	ip := net.ParseIP(s.hostNetworkEndpointAddress())
	if ip == nil || ip.IsUnspecified() || port < 1 || port > 65535 {
		return ""
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
}

// hostNetworkTargetAddress is the address Traefik dials for a hostNetwork
// backend pod. Kubernetes defaults hostPort to containerPort on hostNetwork,
// so both name the same port. A hostIP pinned to one non-loopback address is
// the only place the pod listens and is dialed directly. A loopback hostIP is
// kept as before (only an on-host Traefik can reach it). Otherwise the pod is
// dialed like its endpoint, at hostNetworkBackendAddress: dialing 127.0.0.1
// from Traefik's own network namespace would reach Traefik itself.
func (s *Server) hostNetworkTargetAddress(target backendTarget) string {
	port := target.containerPort
	if target.hostPort != 0 {
		port = target.hostPort
	}
	if ip := net.ParseIP(target.hostIP); ip != nil && !ip.IsUnspecified() {
		return backendHostPort(target.hostIP, port)
	}
	return s.hostNetworkBackendAddress(port)
}

// hostAliasesFor builds the AddHost entries of one pod spec. Only a
// hostNetwork pod with dnsPolicy ClusterFirstWithHostNet gets entries, and only
// for Services with a ClusterIP in its namespace. The podman AddHost syntax is
// host:ip; the renderer sorts and validates the result.
func (s *Server) hostAliasesFor(namespace string, spec *corev1.PodSpec) []quadlet.HostAlias {
	if s.config.Store == nil || !hostNetworkNeedsServiceNames(spec) {
		return nil
	}
	services := s.config.Store.Services(namespace)
	sort.Slice(services, func(i, j int) bool {
		if services[i].Name != services[j].Name {
			return services[i].Name < services[j].Name
		}
		return string(services[i].UID) < string(services[j].UID)
	})
	rootless := s.config.Mode == systemd.ModeRootless
	serviceCIDR := s.config.Store.ServiceCIDR()
	var aliases []quadlet.HostAlias
	for _, svc := range services {
		if svc == nil || svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		clusterIP := svcnet.ClusterIPv4(svc.Spec.ClusterIP)
		if clusterIP == "" {
			continue
		}
		address := clusterIP
		if rootless {
			loopback, ok := svcnet.LoopbackForClusterIP(clusterIP, serviceCIDR)
			if !ok {
				s.hostLoopbackWarn.Do(func() {
					fmt.Printf("service network: hostNetwork ClusterFirstWithHostNet names need a service CIDR of /16 or longer, got %s; skipping AddHost entries\n", serviceCIDR)
				})
				continue
			}
			address = loopback
		}
		aliases = append(aliases, quadlet.HostAlias{IP: address, Names: svcnet.DNSNames(namespace, svc.Name)})
	}
	return aliases
}

// rerenderHostNetworkPods re-renders the hostNetwork ClusterFirstWithHostNet
// pods and Deployment instances of one namespace after a Service with a
// ClusterIP was created or deleted. The normal deploy paths compare the
// rendered unit content, so only a unit whose file changes is restarted.
func (s *Server) rerenderHostNetworkPods(namespace string) {
	if s.config.Store == nil {
		return
	}
	for _, pod := range s.config.Store.Pods(namespace) {
		if pod == nil || isDeploymentOwned(pod) || !hostNetworkNeedsServiceNames(&pod.Spec) {
			continue
		}
		s.redeployPodQuadlet(pod)
	}
	for _, dep := range s.config.Store.Deployments(namespace) {
		if dep == nil || !hostNetworkNeedsServiceNames(&dep.Spec.Template.Spec) {
			continue
		}
		for i := int32(0); i < deploymentReplicas(dep); i++ {
			s.redeployDeploymentInstanceQuadlet(dep, i)
		}
	}
}
