package server

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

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

// hostAliasPair is one (ip, hostname) pair from an AddHost= line.
type hostAliasPair struct {
	IP   string
	Name string
}

// podInfraContainerID returns the infra container of a Podman pod. An empty
// string means the pod does not exist (or has no infra container), which the
// hosts update skips silently. Tests replace it.
var podInfraContainerID = func(podName string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := podmanCommand(ctx, "pod", "inspect", podName, "--format", "{{.InfraContainerID}}")
	if err != nil {
		if podmanMissing(err) {
			return "", nil
		}
		return "", fmt.Errorf("podman pod inspect %s: %w", podName, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// containerHostsPath returns the hosts file path of a running container. It
// returns an empty string when the container does not exist or is not running,
// so the caller skips silently and the next start picks up the unit's entries.
// Tests replace it.
var containerHostsPath = func(container string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := podmanCommand(ctx, "inspect", "--format", "{{.State.Running}}", container)
	if err != nil {
		if podmanMissing(err) {
			return "", nil
		}
		return "", fmt.Errorf("podman inspect %s: %w", container, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return "", nil
	}
	out, err = podmanCommand(ctx, "inspect", "--format", "{{.HostsPath}}", container)
	if err != nil {
		if podmanMissing(err) {
			return "", nil
		}
		return "", fmt.Errorf("podman inspect %s: %w", container, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// podmanMissing reports whether a podman inspect error means the object is not
// there, which is a normal skip rather than a failure to log.
func podmanMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such") || strings.Contains(msg, "does not exist")
}

// hostAliasDiff returns the (ip, name) pairs removed from and added to one
// unit file between its old and new content, in file order and without
// duplicates.
func hostAliasDiff(oldContent, newContent []byte) (removed, added []hostAliasPair) {
	oldEntries := quadlet.AddHostEntries(oldContent)
	newEntries := quadlet.AddHostEntries(newContent)
	oldSet := make(map[hostAliasPair]bool, len(oldEntries))
	newSet := make(map[hostAliasPair]bool, len(newEntries))
	for _, e := range oldEntries {
		oldSet[hostAliasPair{IP: e.IP, Name: e.Name}] = true
	}
	for _, e := range newEntries {
		newSet[hostAliasPair{IP: e.IP, Name: e.Name}] = true
	}
	seen := make(map[hostAliasPair]bool)
	for _, e := range oldEntries {
		p := hostAliasPair{IP: e.IP, Name: e.Name}
		if !newSet[p] && !seen[p] {
			seen[p] = true
			removed = append(removed, p)
		}
	}
	seen = make(map[hostAliasPair]bool)
	for _, e := range newEntries {
		p := hostAliasPair{IP: e.IP, Name: e.Name}
		if !oldSet[p] && !seen[p] {
			seen[p] = true
			added = append(added, p)
		}
	}
	return removed, added
}

// quadletLineValue returns the value of the first rendered key=value line.
func quadletLineValue(content []byte, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

// updateHostsFiles updates the running containers' hosts files for the files
// whose only change was AddHost= lines. It logs one line per pod and never
// triggers a restart; an error is logged and stops the update for this pod.
func (s *Server) updateHostsFiles(ns, podName string, hostsFiles map[string]bool, oldContents, files map[string][]byte) {
	if len(hostsFiles) == 0 {
		return
	}
	names := make([]string, 0, len(hostsFiles))
	for name := range hostsFiles {
		names = append(names, name)
	}
	sort.Strings(names)

	var removed, added []hostAliasPair
	removedSeen := make(map[hostAliasPair]bool)
	addedSeen := make(map[hostAliasPair]bool)
	for _, name := range names {
		oldContent, ok := oldContents[name]
		if !ok {
			continue
		}
		r, a := hostAliasDiff(oldContent, files[name])
		for _, p := range r {
			if !removedSeen[p] {
				removedSeen[p] = true
				removed = append(removed, p)
			}
		}
		for _, p := range a {
			if !addedSeen[p] {
				addedSeen[p] = true
				added = append(added, p)
			}
		}
	}

	var containers []string
	containerSeen := make(map[string]bool)
	for _, name := range names {
		var container string
		switch {
		case strings.HasSuffix(name, ".pod"):
			pod := quadletLineValue(files[name], "PodName")
			if pod == "" {
				continue
			}
			infra, err := podInfraContainerID(pod)
			if err != nil {
				fmt.Printf("hosts: update %s/%s: %v\n", ns, podName, err)
				return
			}
			if infra == "" {
				continue
			}
			container = infra
		case strings.HasSuffix(name, ".container"):
			container = quadletLineValue(files[name], "ContainerName")
			if container == "" {
				container = strings.TrimSuffix(name, ".container")
			}
		default:
			continue
		}
		if container != "" && !containerSeen[container] {
			containerSeen[container] = true
			containers = append(containers, container)
		}
	}

	var paths []string
	pathSeen := make(map[string]bool)
	for _, container := range containers {
		path, err := containerHostsPath(container)
		if err != nil {
			fmt.Printf("hosts: update %s/%s: %v\n", ns, podName, err)
			return
		}
		if path == "" || pathSeen[path] {
			continue
		}
		pathSeen[path] = true
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return
	}
	for _, path := range paths {
		if err := rewriteHostsFile(path, removed, added); err != nil {
			fmt.Printf("hosts: update %s/%s: %v\n", ns, podName, err)
			return
		}
	}
	fmt.Printf("hosts: updated %s/%s (+%d -%d), no restart\n", ns, podName, len(added), len(removed))
}

// rewriteHostsFile removes exact <ip> <name> lines and appends missing added
// pairs to path in place, truncating the same inode the container bind-mounts.
func rewriteHostsFile(path string, removed, added []hostAliasPair) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	removedSet := make(map[hostAliasPair]bool, len(removed))
	for _, p := range removed {
		removedSet[p] = true
	}
	text := string(data)
	trailingNewline := strings.HasSuffix(text, "\n")
	var lines []string
	if text != "" {
		lines = strings.Split(text, "\n")
		if trailingNewline {
			lines = lines[:len(lines)-1]
		}
	}
	kept := make([]string, 0, len(lines)+len(added))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 2 && removedSet[hostAliasPair{IP: fields[0], Name: fields[1]}] {
			continue
		}
		kept = append(kept, line)
	}
	present := make(map[hostAliasPair]bool)
	for _, line := range kept {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		for _, name := range fields[1:] {
			present[hostAliasPair{IP: fields[0], Name: name}] = true
		}
	}
	appended := 0
	for _, p := range added {
		if present[p] {
			continue
		}
		kept = append(kept, p.IP+"\t"+p.Name)
		present[p] = true
		appended++
	}
	out := strings.Join(kept, "\n")
	if len(kept) > 0 && (trailingNewline || appended > 0) {
		out += "\n"
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(out); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
