package quadlet

import (
	"bytes"
	"strings"
)

// stripNetworkLines removes every Network= line, keeping all other lines and
// their order.
func stripNetworkLines(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "Network=") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

// NetworkLinesOnly reports whether two renditions of the same unit differ only
// in Network= lines (added, removed, or with a changed :ip= suffix) and the
// template-hash label. Identical content is not a network-lines-only change.
func NetworkLinesOnly(oldContent, newContent []byte) bool {
	if bytes.Equal(oldContent, newContent) {
		return false
	}
	oldStripped := stripTemplateHashLabel(stripNetworkLines(oldContent))
	newStripped := stripTemplateHashLabel(stripNetworkLines(newContent))
	return bytes.Equal(oldStripped, newStripped)
}

// NetworkLinesAndStopTimeoutOnly reports whether two renditions of the same
// unit differ only in Network= lines, stop timeout lines and the template-hash
// label. Identical content is not such a change.
func NetworkLinesAndStopTimeoutOnly(oldContent, newContent []byte) bool {
	if bytes.Equal(oldContent, newContent) {
		return false
	}
	oldStripped := stripTemplateHashLabel(stripStopTimeoutLines(stripNetworkLines(oldContent)))
	newStripped := stripTemplateHashLabel(stripStopTimeoutLines(stripNetworkLines(newContent)))
	return bytes.Equal(oldStripped, newStripped)
}
