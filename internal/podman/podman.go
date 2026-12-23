package podman

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// cmdTimeout bounds one-shot podman invocations. A wedged podman (locked
// store, stalled varlink) must not freeze the reconcile loop that calls
// these — the 30s resync ticker cannot fire while a child hangs.
const cmdTimeout = 10 * time.Second

// ContainerInfo holds the fields we care about from `podman ps --format json`.
type ContainerInfo struct {
	ID        string            `json:"Id"`
	Names     []string          `json:"Names"`
	State     string            `json:"State"`
	Status    string            `json:"Status"`
	ExitCode  int               `json:"ExitCode"`
	Image     string            `json:"Image"`
	StartedAt int64             `json:"StartedAt"`
	ExitedAt  int64             `json:"ExitedAt"`
	Labels    map[string]string `json:"Labels"`
	// Pod is the ID of the Podman pod the container belongs to, "" if none.
	Pod string `json:"Pod"`
	// Networks are the Podman network names the container is attached to.
	Networks []string `json:"Networks"`
	// IsInfra marks a Podman pod's infra container. It carries the pod's
	// labels but is no container of the pod spec.
	IsInfra bool `json:"IsInfra"`
}

func (c ContainerInfo) Name() string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// Health returns the container health reported by Podman, parsed from the
// parenthesised suffix of Status: "Up 2 minutes (starting)", "Up 5 minutes
// (healthy)", "Up 1 minute (unhealthy)". It returns "" when Status carries no
// health suffix, i.e. the container has no health check or the state is
// unknown.
func (c ContainerInfo) Health() string {
	s := c.Status
	if !strings.HasSuffix(s, ")") {
		return ""
	}
	open := strings.LastIndex(s, "(")
	if open < 0 {
		return ""
	}
	switch h := s[open+1 : len(s)-1]; h {
	case "healthy", "unhealthy", "starting":
		return h
	}
	return ""
}

func (c ContainerInfo) PodName() string       { return c.Labels["io.kubernetes.pod.name"] }
func (c ContainerInfo) PodNamespace() string  { return c.Labels["io.kubernetes.pod.namespace"] }
func (c ContainerInfo) PodDeployment() string { return c.Labels["io.kubernetes.pod.deployment"] }

// ContainerName returns the Kubernetes container name q8s writes on a
// multi-container pod member. It is empty for single-container pods, which
// keep the historical pod-only labels.
func (c ContainerInfo) ContainerName() string {
	return c.Labels["io.kubernetes.container.name"]
}

// EphemeralContainerLabel marks a container started by `podman run` for
// kubectl debug (an ephemeral container), not by a quadlet unit. Its value is
// the Kubernetes ephemeral container name. Every grouping of pod containers
// must skip these: they are not app containers, have no systemd unit and are
// not owned by a quadlet file.
const EphemeralContainerLabel = "q8s.io/ephemeral-container"

// EphemeralName returns the ephemeral container name, or "" for an ordinary
// pod container.
func (c ContainerInfo) EphemeralName() string { return c.Labels[EphemeralContainerLabel] }

// IsEphemeral reports whether the container is an ephemeral container.
func (c ContainerInfo) IsEphemeral() bool { return c.EphemeralName() != "" }

// List returns all containers (running and stopped).
func List() ([]ContainerInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "ps", "--all", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("podman ps: %w", err)
	}
	var containers []ContainerInfo
	if err := json.Unmarshal(out, &containers); err != nil {
		return nil, fmt.Errorf("podman ps parse: %w", err)
	}
	return containers, nil
}

// ContainerState holds the minimal state from `podman inspect`.
type ContainerState struct {
	State    string `json:"Status"`
	ExitCode int    `json:"ExitCode"`
}

// InspectState returns the current state of a single container by name.
// Returns an error if the container does not exist.
func InspectState(name string) (*ContainerState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "inspect", "--format", "json", name).Output()
	if err != nil {
		return nil, fmt.Errorf("podman inspect %s: %w", name, err)
	}
	// inspect returns a JSON array with one element
	var items []struct {
		State struct {
			Status   string `json:"Status"`
			ExitCode int    `json:"ExitCode"`
		} `json:"State"`
	}
	if err := json.Unmarshal(out, &items); err != nil || len(items) == 0 {
		return nil, fmt.Errorf("podman inspect %s: parse error", name)
	}
	return &ContainerState{
		State:    items[0].State.Status,
		ExitCode: items[0].State.ExitCode,
	}, nil
}

// InspectLabels returns the labels of a single container by id or name.
// The workload credential socket uses it to map a cgroup container id to the
// q8s pod labels that identify the requesting pod.
func InspectLabels(id string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "inspect", "--format", "json", id).Output()
	if err != nil {
		return nil, fmt.Errorf("podman inspect %s: %w", id, err)
	}
	var items []struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("podman inspect %s: parse error", id)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("podman inspect %s: container not found", id)
	}
	return items[0].Config.Labels, nil
}

// RemoveEphemeralContainers force-removes every ephemeral container of one
// pod, selected by label. It is a no-op when none exists. Callers run it when
// the pod goes away: an ephemeral container is not part of any quadlet unit,
// so the unit stop does not remove it.
func RemoveEphemeralContainers(ns, pod string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "rm", "-f",
		"--filter", "label=io.kubernetes.pod.namespace="+ns,
		"--filter", "label=io.kubernetes.pod.name="+pod,
		"--filter", "label="+EphemeralContainerLabel).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm ephemeral containers of %s/%s: %w: %s", ns, pod, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RemoveContainer force-removes one container by name. A container that is
// already gone is not an error.
func RemoveContainer(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "rm", "-f", "--ignore", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ListOwned returns the q8s pod containers that are not ephemeral. Callers
// that group containers by pod label (pod import, pruning, migrate and
// orphan detection) use this, so a debug container can never be mistaken for
// an app container.
func ListOwned() ([]ContainerInfo, error) {
	return listOwned(false)
}

// ListOwnedWithEphemeral is ListOwned plus the ephemeral containers. The
// reconcile loop uses it because it also refreshes
// status.ephemeralContainerStatuses.
func ListOwnedWithEphemeral() ([]ContainerInfo, error) {
	return listOwned(true)
}

func listOwned(includeEphemeral bool) ([]ContainerInfo, error) {
	all, err := List()
	if err != nil {
		return nil, err
	}
	var owned []ContainerInfo
	for _, c := range all {
		if c.PodName() == "" || c.PodNamespace() == "" {
			continue
		}
		if !includeEphemeral && c.IsEphemeral() {
			continue
		}
		owned = append(owned, c)
	}
	return owned, nil
}

// ManagedNetworks returns the names of the podman networks q8s created for
// namespaces. They carry the same managed-by label as the generated quadlet
// files.
func ManagedNetworks() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "network", "ls",
		"--filter", "label=app.kubernetes.io/managed-by=q8s",
		"--format", "{{.Name}}").Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("podman network ls: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// NetworkSubnet returns the first IPv4 subnet of a podman network.
// Callers derive a fixed address from it, so a network without an IPv4
// subnet is an error rather than an empty string.
func NetworkSubnet(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	// stdout only: podman logs warnings to stderr (e.g. level=error lines
	// about runtimes missing from containers.conf) even when it succeeds,
	// and those would corrupt the JSON.
	out, err := exec.CommandContext(ctx, "podman", "network", "inspect", "--format", "json", name).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		return "", fmt.Errorf("podman network inspect %s: %w: %s", name, err, strings.TrimSpace(string(stderr)))
	}
	subnet, err := parseNetworkSubnet(out)
	if err != nil {
		return "", fmt.Errorf("podman network inspect %s: %w", name, err)
	}
	return subnet, nil
}

// NetworkDNSServers returns the DNS servers configured on a podman network
// (network_dns_servers). aardvark-dns uses them as upstream resolvers.
func NetworkDNSServers(name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	// stdout only: podman logs warnings to stderr even when it succeeds, and
	// those would corrupt the JSON.
	out, err := exec.CommandContext(ctx, "podman", "network", "inspect", "--format", "json", name).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("podman network inspect %s: %w: %s", name, err, strings.TrimSpace(string(stderr)))
	}
	servers, err := parseNetworkDNSServers(out)
	if err != nil {
		return nil, fmt.Errorf("podman network inspect %s: %w", name, err)
	}
	return servers, nil
}

// NetworkDNSAdd appends a DNS server to an existing podman network. The
// generated network unit runs `podman network create --ignore`, which never
// changes a network that already exists, so this is how an older namespace
// network gets the pasta DNS forwarder.
func NetworkDNSAdd(name, server string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "network", "update", "--dns-add", server, name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman network update --dns-add %s %s: %w: %s", server, name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ContainerNetworkIPs returns the IPv4 address of every network a container
// is attached to, keyed by container id and then by network name. Podman's
// `ps` listing carries only network names, so the addresses come from one
// `podman inspect` for the given containers. Ids are deduplicated, so a
// caller can pass one entry per listed container.
func ContainerNetworkIPs(ids []string) (map[string]map[string]string, error) {
	if len(ids) == 0 {
		return map[string]map[string]string{}, nil
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return map[string]map[string]string{}, nil
	}
	args := append([]string{"inspect", "--format", "json"}, unique...)
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", args...).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("podman inspect containers: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	ips, err := parseContainerNetworkIPs(out)
	if err != nil {
		return nil, fmt.Errorf("podman inspect containers: %w", err)
	}
	return ips, nil
}

func parseContainerNetworkIPs(out []byte) (map[string]map[string]string, error) {
	var items []struct {
		ID              string `json:"Id"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parse container inspect: %w", err)
	}
	result := make(map[string]map[string]string, len(items))
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		networks := make(map[string]string, len(item.NetworkSettings.Networks))
		for name, settings := range item.NetworkSettings.Networks {
			ip := net.ParseIP(settings.IPAddress)
			if ip == nil || ip.To4() == nil {
				continue
			}
			networks[name] = ip.To4().String()
		}
		result[item.ID] = networks
	}
	return result, nil
}

// PodNetworkIPs returns the IPv4 addresses of every Podman pod, keyed by pod
// name and then by network name. A pod's app containers share the infra
// container's network namespace, and only the infra container reliably reports
// NetworkSettings, so its address is read instead.
func PodNetworkIPs(names []string) (map[string]map[string]string, error) {
	if len(names) == 0 {
		return map[string]map[string]string{}, nil
	}
	seen := make(map[string]bool, len(names))
	unique := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		unique = append(unique, name)
	}
	if len(unique) == 0 {
		return map[string]map[string]string{}, nil
	}
	args := append([]string{"pod", "inspect", "--format", "json"}, unique...)
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", args...).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("podman pod inspect: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	infra, err := parsePodInfraIDs(out)
	if err != nil {
		return nil, fmt.Errorf("podman pod inspect: %w", err)
	}
	ids := make([]string, 0, len(infra))
	for _, id := range infra {
		ids = append(ids, id)
	}
	containerIPs, err := ContainerNetworkIPs(ids)
	if err != nil {
		return nil, err
	}
	result := make(map[string]map[string]string, len(infra))
	for name, id := range infra {
		result[name] = containerIPs[id]
	}
	return result, nil
}

func parsePodInfraIDs(out []byte) (map[string]string, error) {
	var pods []struct {
		Name             string `json:"Name"`
		InfraContainerID string `json:"InfraContainerID"`
	}
	if err := json.Unmarshal(out, &pods); err != nil {
		return nil, fmt.Errorf("parse pod inspect: %w", err)
	}
	result := make(map[string]string, len(pods))
	for _, pod := range pods {
		if pod.Name != "" && pod.InfraContainerID != "" {
			result[pod.Name] = pod.InfraContainerID
		}
	}
	return result, nil
}

// networkInspect is the subset of `podman network inspect --format json`
// q8s needs.
type networkInspect struct {
	Subnets []struct {
		Subnet string `json:"subnet"`
	} `json:"subnets"`
	DNSServers []string `json:"network_dns_servers"`
}

// parseNetworkSubnet extracts the first IPv4 subnet from network inspect
// output. Podman may list an IPv6 subnet first, so entries are inspected
// rather than taking subnets[0].
func parseNetworkSubnet(out []byte) (string, error) {
	var networks []networkInspect
	if err := json.Unmarshal(out, &networks); err != nil {
		return "", fmt.Errorf("parse network inspect: %w", err)
	}
	for _, network := range networks {
		for _, s := range network.Subnets {
			ip, _, err := net.ParseCIDR(s.Subnet)
			if err != nil || ip.To4() == nil {
				continue
			}
			return s.Subnet, nil
		}
	}
	return "", fmt.Errorf("network has no IPv4 subnet")
}

// parseNetworkDNSServers returns every network_dns_servers entry from network
// inspect output. A network without the key yields an empty list, which is
// the state q8s wants to repair.
func parseNetworkDNSServers(out []byte) ([]string, error) {
	var networks []networkInspect
	if err := json.Unmarshal(out, &networks); err != nil {
		return nil, fmt.Errorf("parse network inspect: %w", err)
	}
	if len(networks) == 0 {
		return nil, fmt.Errorf("network inspect returned no network")
	}
	var servers []string
	for _, network := range networks {
		servers = append(servers, network.DNSServers...)
	}
	return servers, nil
}

// NetworkConnect attaches a container to a network, optionally with a fixed
// IPv4 address. Connecting twice is the desired end state, not an error, so
// the idempotent reconcile path can retry freely.
func NetworkConnect(network, container, ip string) error {
	args := []string{"network", "connect"}
	if ip != "" {
		args = append(args, "--ip", ip)
	}
	args = append(args, network, container)
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", args...).CombinedOutput()
	if err != nil {
		if isAlreadyConnected(string(out)) {
			return nil
		}
		return fmt.Errorf("podman network connect %s %s: %w: %s", network, container, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// NetworkDisconnect detaches a container from a network. A container that is
// already absent from the network is the desired end state, so "not
// connected" and "no such ..." count as success.
func NetworkDisconnect(network, container string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "podman", "network", "disconnect", network, container).CombinedOutput()
	if err != nil {
		if isAlreadyDisconnected(string(out)) {
			return nil
		}
		return fmt.Errorf("podman network disconnect %s %s: %w: %s", network, container, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// isAlreadyConnected matches podman's wording for a redundant connect.
func isAlreadyConnected(output string) bool {
	return strings.Contains(strings.ToLower(output), "already connected")
}

// isAlreadyDisconnected matches podman's wording for a redundant disconnect.
func isAlreadyDisconnected(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "not connected") || strings.Contains(lower, "no such")
}

// containersConfPaths lists containers.conf in increasing precedence, the way
// podman reads it. CONTAINERS_CONF overrides the user and system files when
// set (podman accepts a colon separated list there).
func containersConfPaths() []string {
	paths := []string{
		"/usr/share/containers/containers.conf",
		"/etc/containers/containers.conf",
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		paths = append(paths, filepath.Join(dir, "containers", "containers.conf"))
	} else if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".config", "containers", "containers.conf"))
	}
	if override := os.Getenv("CONTAINERS_CONF"); override != "" {
		paths = append(paths, strings.Split(override, ":")...)
	}
	return paths
}

var (
	containersConfCommentRE = regexp.MustCompile(`(?m)^[ 	]*#.*$`)
	subnetPoolsRE           = regexp.MustCompile(`(?ms)^[ 	]*default_subnet_pools[ 	]*=[ 	]*\[(.*?)\]`)
	subnetPoolBaseRE        = regexp.MustCompile(`"?base"?[ 	]*=[ 	]*"([^"]+)"`)
	defaultSubnetRE         = regexp.MustCompile(`(?m)^[ 	]*default_subnet[ 	]*=[ 	]*"([^"]+)"`)
)

// builtinSubnetPools are podman's default_subnet_pools when containers.conf
// sets none (containers/common defaults). Without them a host with no pool
// configured reported the smallest CIDR covering the current namespace
// networks, which changed every time a namespace came or went.
var builtinSubnetPools = []string{"10.89.0.0/16", "10.90.0.0/15", "10.92.0.0/14", "10.96.0.0/11", "10.128.0.0/9"}

// DefaultSubnetPools returns the configured default subnet pool bases, with
// the highest precedence containers.conf file winning, followed by podman's
// built-in pools. It reads files only, so it never shells out to podman.
func DefaultSubnetPools() []string {
	var pools []string
	for _, path := range containersConfPaths() {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if parsed, ok := parseDefaultSubnetPools(string(data)); ok {
			pools = parsed
		}
	}
	return append(pools, builtinSubnetPools...)
}

// BuiltinSubnetPools returns a copy of podman's built-in subnet pools.
func BuiltinSubnetPools() []string {
	return append([]string(nil), builtinSubnetPools...)
}

// parseDefaultSubnetPools extracts [network] default_subnet_pools (or the
// older single default_subnet) from containers.conf text. It returns
// found=false when the file does not set either key.
func parseDefaultSubnetPools(contents string) (pools []string, found bool) {
	contents = containersConfCommentRE.ReplaceAllString(contents, "")
	if match := subnetPoolsRE.FindStringSubmatch(contents); match != nil {
		for _, base := range subnetPoolBaseRE.FindAllStringSubmatch(match[1], -1) {
			pools = append(pools, base[1])
		}
		return pools, true
	}
	if match := defaultSubnetRE.FindStringSubmatch(contents); match != nil {
		return []string{match[1]}, true
	}
	return nil, false
}
