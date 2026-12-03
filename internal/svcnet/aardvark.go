package svcnet

import (
	"fmt"
	"sort"
	"strings"
)

// DNSRecord is one q8s-owned line in an aardvark-dns config file.
type DNSRecord struct {
	ID    string
	IPv4  string
	Names []string
}

// Line returns the record in aardvark's "<id> <ipv4> <ipv6> <names>" format.
// q8s writes no IPv6 address, so the ipv6 field is empty and the line contains
// two spaces between the IPv4 address and the comma-separated names.
func (r DNSRecord) Line() string {
	return fmt.Sprintf("%s %s  %s", r.ID, r.IPv4, strings.Join(r.Names, ","))
}

// RewriteAardvark rewrites the q8s lines of one aardvark-dns config file. The
// first line (the network gateway) and every non-q8s line are kept byte for
// byte and in their original order. Old q8s lines are removed, so a deleted
// Service disappears, and the current records are appended in sorted order.
func RewriteAardvark(existing []byte, records []DNSRecord) []byte {
	lines := splitLines(existing)
	records = append([]DNSRecord(nil), records...)
	sort.Slice(records, func(i, j int) bool {
		left := strings.Join(records[i].Names, ",")
		right := strings.Join(records[j].Names, ",")
		if left != right {
			return left < right
		}
		return records[i].ID < records[j].ID
	})

	out := make([]string, 0, len(lines)+len(records))
	if len(lines) > 0 {
		// The first line is the gateway. q8s never owns or changes it.
		out = append(out, lines[0])
		lines = lines[1:]
	}
	for _, line := range lines {
		if isQ8SLine(line) {
			continue
		}
		out = append(out, line)
	}
	for _, record := range records {
		out = append(out, record.Line())
	}
	if len(out) == 0 {
		return nil
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// splitLines splits file content into lines without keeping the newline. A
// trailing newline does not create an empty last line.
func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := string(data)
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return []string{""}
	}
	return strings.Split(text, "\n")
}

// isQ8SLine reports whether an aardvark line is owned by q8s. The id is the
// first whitespace-separated field and always starts with the q8s marker.
func isQ8SLine(line string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	return strings.HasPrefix(fields[0], "q8ssvc")
}

// hasContainerLines reports whether aardvark file content still has a line
// for a container (any line after the gateway that q8s does not own).
func hasContainerLines(content []byte) bool {
	lines := splitLines(content)
	if len(lines) < 2 {
		return false
	}
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) != "" && !isQ8SLine(line) {
			return true
		}
	}
	return false
}
