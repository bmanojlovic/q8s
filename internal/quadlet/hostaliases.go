package quadlet

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// HostAlias is one /etc/hosts address and the names that resolve to it. It is
// how a hostNetwork pod with dnsPolicy ClusterFirstWithHostNet reaches the
// ClusterIPs (rootful) or loopback addresses (rootless) of its namespace.
type HostAlias struct {
	IP    string
	Names []string
}

// writeHostAliases emits one AddHost=<name>:<address> line per name, sorted by
// name and then address. Every value is validated again here because the
// renderer also runs on objects that bypassed the API admission path. Podman's
// AddHost syntax is host:ip, and only IPv4 is supported.
func writeHostAliases(b *strings.Builder, aliases []HostAlias) error {
	type entry struct {
		name string
		ip   string
	}
	seen := make(map[string]bool)
	var entries []entry
	for _, alias := range aliases {
		ip := net.ParseIP(alias.IP)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("host alias address %q is not a valid IPv4 address", alias.IP)
		}
		ip4 := ip.To4().String()
		for _, name := range alias.Names {
			if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
				return fmt.Errorf("host alias name %q is invalid: %s", name, strings.Join(errs, ", "))
			}
			key := name + "\x00" + ip4
			if seen[key] {
				continue
			}
			seen[key] = true
			entries = append(entries, entry{name: name, ip: ip4})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].name != entries[j].name {
			return entries[i].name < entries[j].name
		}
		return entries[i].ip < entries[j].ip
	})
	for _, e := range entries {
		fmt.Fprintf(b, "AddHost=%s:%s\n", e.name, e.ip)
	}
	return nil
}
