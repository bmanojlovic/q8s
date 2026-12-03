package svcnet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// RenderRuleset renders the complete nftables ruleset for plan. useDestroy
// selects the modern `destroy table` form; when false the renderer emits the
// portable `add table` + `delete table` pair used by older nft versions.
//
// The output is deterministic: namespaces, Services, ports, map entries and
// endpoint chains are all emitted in a stable order.
func RenderRuleset(plan *Plan, useDestroy bool) string {
	if useDestroy {
		return renderRuleset(plan, "destroy table inet q8s\n")
	}
	return renderRuleset(plan, "add table inet q8s\ndelete table inet q8s\n")
}

type serviceChain struct {
	name    string
	port    Port
	service Service
}

func renderRuleset(plan *Plan, prefix string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString("table inet q8s {\n")

	type mapEntry struct {
		clusterIP string
		protocol  string
		port      int32
		chain     string
	}
	var entries []mapEntry
	var chains []serviceChain
	endpoints := make(map[string]Backend)

	for _, nsName := range plan.NamespaceNames() {
		ns := plan.Namespaces[nsName]
		for _, svc := range ns.Services {
			for _, port := range svc.Ports {
				name := ServiceChainName(svc.Namespace, svc.Name, port.Port, port.Protocol)
				chains = append(chains, serviceChain{name: name, port: port, service: svc})
				entries = append(entries, mapEntry{
					clusterIP: svc.ClusterIP,
					protocol:  port.Protocol,
					port:      port.Port,
					chain:     name,
				})
				if len(port.Backends) > 1 {
					for _, backend := range port.Backends {
						endpoints[EndpointChainName(backend)] = backend
					}
				}
			}
		}
	}

	endpointNames := make([]string, 0, len(endpoints))
	for name := range endpoints {
		endpointNames = append(endpointNames, name)
	}
	sort.Strings(endpointNames)
	for _, name := range endpointNames {
		backend := endpoints[name]
		fmt.Fprintf(&b, "\tchain %s {\n", name)
		// A port in a dnat needs a transport protocol match in the same
		// rule; the match from the prerouting map does not carry into a
		// jumped-to chain. Endpoint chains are shared by TCP and UDP ports.
		fmt.Fprintf(&b, "\t\tmeta l4proto { tcp, udp } dnat ip to %s:%d\n", backend.IP, backend.Port)
		b.WriteString("\t}\n\n")
	}

	for _, chain := range chains {
		fmt.Fprintf(&b, "\tchain %s {\n", chain.name)
		switch len(chain.port.Backends) {
		case 0:
			b.WriteString("\t\treject\n")
		case 1:
			backend := chain.port.Backends[0]
			fmt.Fprintf(&b, "\t\tmeta l4proto { tcp, udp } dnat ip to %s:%d\n", backend.IP, backend.Port)
		default:
			fmt.Fprintf(&b, "\t\tnumgen random mod %d vmap {\n", len(chain.port.Backends))
			for i, backend := range chain.port.Backends {
				comma := ","
				if i == len(chain.port.Backends)-1 {
					comma = ""
				}
				fmt.Fprintf(&b, "\t\t\t%d : jump %s%s\n", i, EndpointChainName(backend), comma)
			}
			b.WriteString("\t\t}\n")
		}
		b.WriteString("\t}\n\n")
	}

	writeServiceVMAP := func() {
		b.WriteString("\t\tip daddr . meta l4proto . th dport vmap {\n")
		for i, entry := range entries {
			comma := ","
			if i == len(entries)-1 {
				comma = ""
			}
			fmt.Fprintf(&b, "\t\t\t%s . %s . %d : jump %s%s\n", entry.clusterIP, entry.protocol, entry.port, entry.chain, comma)
		}
		b.WriteString("\t\t}\n")
	}

	b.WriteString("\tchain prerouting {\n")
	b.WriteString("\t\ttype nat hook prerouting priority dstnat - 1; policy accept;\n")
	if len(entries) > 0 {
		writeServiceVMAP()
	}
	b.WriteString("\t}\n\n")

	// Locally generated traffic (host processes and hostNetwork pods
	// rootful, the rootless proxy helper later) never traverses
	// prerouting, so the same ClusterIP map is needed on output.
	b.WriteString("\tchain output {\n")
	b.WriteString("\t\ttype nat hook output priority dstnat - 1; policy accept;\n")
	if len(entries) > 0 {
		writeServiceVMAP()
	}
	b.WriteString("\t}\n\n")

	b.WriteString("\tchain postrouting {\n")
	b.WriteString("\t\ttype nat hook postrouting priority srcnat - 1; policy accept;\n")
	for _, subnet := range serviceSubnets(plan) {
		fmt.Fprintf(&b, "\t\tct status dnat ip daddr %s masquerade\n", subnet)
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String()
}

// serviceSubnets returns the sorted, unique namespace subnets that have at
// least one rendered Service.
func serviceSubnets(plan *Plan) []string {
	set := make(map[string]bool)
	for _, ns := range plan.Namespaces {
		if ns == nil || ns.Subnet == "" || len(ns.Services) == 0 {
			continue
		}
		set[ns.Subnet] = true
	}
	subnets := make([]string, 0, len(set))
	for subnet := range set {
		subnets = append(subnets, subnet)
	}
	sort.Strings(subnets)
	return subnets
}

// ServiceChainName returns the nft chain for one Service port. The name is a
// hash of namespace, Service name, port and protocol, so it only contains
// valid nft identifier characters and stays short.
func ServiceChainName(namespace, name string, port int32, protocol string) string {
	seed := namespace + "\x00" + name + "\x00" + strconv.Itoa(int(port)) + "\x00" + protocol
	return "svc_" + shortHash(seed)
}

// EndpointChainName returns the nft chain for one backend.
func EndpointChainName(backend Backend) string {
	return "ep_" + shortHash(backend.IP+"\x00"+strconv.Itoa(int(backend.Port)))
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:10]
}
