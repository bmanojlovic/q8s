package quadlet

import (
	"bytes"
	"fmt"
	"net"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// HostAlias is one /etc/hosts address and the names that resolve to it. It is
// how a hostNetwork pod with dnsPolicy ClusterFirstWithHostNet reaches the
// ClusterIPs (rootful) or loopback addresses (rootless) of its namespace.
type HostAlias struct {
	IP    string
	Names []string
}

// ValidateHostAliasIP checks one host alias address. The value becomes the
// right half of a quadlet AddHost= line, so only a bare IPv4 or IPv6 literal
// is accepted: net.ParseIP rejects whitespace, a zone suffix and any other
// text that could break out of the line.
func ValidateHostAliasIP(value string) error {
	if value == "" {
		return fmt.Errorf("must not be empty")
	}
	if net.ParseIP(value) == nil {
		return fmt.Errorf("must be a valid IPv4 or IPv6 address")
	}
	return nil
}

// ValidateHostAliasHostname checks one /etc/hosts name using the Kubernetes
// DNS-1123 subdomain rule. The name becomes the left half of an AddHost=
// line, so the rule also rules out newlines, '=' and every other character
// that could add a directive.
func ValidateHostAliasHostname(value string) error {
	if msgs := validation.IsDNS1123Subdomain(value); len(msgs) > 0 {
		return fmt.Errorf("%s", strings.Join(msgs, "; "))
	}
	return nil
}

// writeUserHostAliases emits spec.hostAliases in the order Kubernetes keeps
// them: one AddHost=<hostname>:<ip> line per hostname, entries in spec order
// and hostnames in their entry's order. Unlike the q8s-internal aliases below
// it neither sorts nor deduplicates, so two lines for the same hostname stay
// in the file and the first one wins in /etc/hosts.
func writeUserHostAliases(b *strings.Builder, aliases []corev1.HostAlias) error {
	for i, alias := range aliases {
		if err := ValidateHostAliasIP(alias.IP); err != nil {
			return fmt.Errorf("hostAliases[%d].ip %q is invalid: %v", i, alias.IP, err)
		}
		if len(alias.Hostnames) == 0 {
			return fmt.Errorf("hostAliases[%d].hostnames must contain at least one hostname", i)
		}
		for j, hostname := range alias.Hostnames {
			if err := ValidateHostAliasHostname(hostname); err != nil {
				return fmt.Errorf("hostAliases[%d].hostnames[%d] %q is invalid: %v", i, j, hostname, err)
			}
			fmt.Fprintf(b, "AddHost=%s:%s\n", hostname, alias.IP)
		}
	}
	return nil
}

// writeHostAliases emits one AddHost=<name>:<address> line per name, sorted by
// name and then address. Every value is validated again here because the
// renderer also runs on objects that bypassed the API admission path. Podman's
// AddHost syntax is host:ip. The q8s-internal aliases are IPv4 addresses today,
// but a valid IPv6 literal is rendered the same way.
func writeHostAliases(b *strings.Builder, aliases []HostAlias) error {
	type entry struct {
		name string
		ip   string
	}
	seen := make(map[string]bool)
	var entries []entry
	for _, alias := range aliases {
		ip := net.ParseIP(alias.IP)
		if ip == nil {
			return fmt.Errorf("host alias address %q is not a valid IPv4 or IPv6 address", alias.IP)
		}
		address := ip.String()
		for _, name := range alias.Names {
			if err := ValidateHostAliasHostname(name); err != nil {
				return fmt.Errorf("host alias name %q is invalid: %v", name, err)
			}
			key := name + "\x00" + address
			if seen[key] {
				continue
			}
			seen[key] = true
			entries = append(entries, entry{name: name, ip: address})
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

// AddHostEntry is one parsed AddHost=<name>:<ip> line. Name is the hostname
// before the first colon; IP keeps every colon of an IPv6 address.
type AddHostEntry struct {
	IP   string
	Name string
}

// AddHostEntries returns the AddHost=<name>:<ip> entries of one rendered unit,
// in file order. A line without a colon or with an empty name or address is
// ignored. Splitting at the first colon keeps an IPv6 address intact.
func AddHostEntries(content []byte) []AddHostEntry {
	var entries []AddHostEntry
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSuffix(line, "\r")
		rest, ok := strings.CutPrefix(line, "AddHost=")
		if !ok {
			continue
		}
		name, ip, ok := strings.Cut(rest, ":")
		if !ok || name == "" || ip == "" {
			continue
		}
		entries = append(entries, AddHostEntry{IP: ip, Name: name})
	}
	return entries
}

// stripAddHostLines removes every line that starts with AddHost=, keeping all
// other lines and their order. The template-hash label is intentionally kept
// so a changed hash alone does not make a render hosts-only.
func stripAddHostLines(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "AddHost=") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

// HostAliasesOnly reports whether two renditions of the same unit differ only
// in AddHost= lines. Identical content is not a hosts-only change. The
// template-hash label is not stripped: a Deployment template change, including
// a template hostAliases change, changes that hash and must keep restarting.
func HostAliasesOnly(oldContent, newContent []byte) bool {
	if bytes.Equal(oldContent, newContent) {
		return false
	}
	return bytes.Equal(stripAddHostLines(oldContent), stripAddHostLines(newContent))
}

// hostAliasesFingerprint returns the canonical rendered form of the pod's own
// spec.hostAliases, used by the template hash so a template hostAliases change
// still changes the hash even though the hash ignores AddHost= lines added for
// Services.
func hostAliasesFingerprint(aliases []corev1.HostAlias) string {
	if len(aliases) == 0 {
		return ""
	}
	var b strings.Builder
	for _, alias := range aliases {
		for _, hostname := range alias.Hostnames {
			fmt.Fprintf(&b, "AddHost=%s:%s\n", hostname, alias.IP)
		}
	}
	return b.String()
}
