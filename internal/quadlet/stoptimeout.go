package quadlet

import (
	"bytes"
	"strings"
)

// stripStopTimeoutLines removes the rendered stop timeout lines and an
// otherwise empty [Service] section left behind when a .pod unit carried only
// that section. Other lines keep their order.
func stripStopTimeoutLines(content []byte) []byte {
	raw := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		line := raw[i]
		if strings.HasPrefix(line, "PodmanArgs=--stop-timeout=") {
			continue
		}
		if line == "[Service]" {
			j := i + 1
			for j < len(raw) {
				trimmed := strings.TrimSpace(raw[j])
				if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
					break
				}
				j++
			}
			sectionHasTimeout := false
			filtered := make([]string, 0, j-i-1)
			for _, sectionLine := range raw[i+1 : j] {
				if strings.HasPrefix(sectionLine, "TimeoutStopSec=") {
					sectionHasTimeout = true
					continue
				}
				filtered = append(filtered, sectionLine)
			}
			empty := true
			for _, sectionLine := range filtered {
				if strings.TrimSpace(sectionLine) != "" {
					empty = false
					break
				}
			}
			if !(empty && sectionHasTimeout) {
				kept = append(kept, line)
				kept = append(kept, filtered...)
			}
			i = j - 1
			continue
		}
		if strings.HasPrefix(line, "TimeoutStopSec=") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

func stripTemplateHashLabel(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "Label="+TemplateHashLabel+"=") || strings.HasPrefix(line, podLabelArgPrefix+TemplateHashLabel+"=") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

// StopTimeoutOnly reports whether two renditions of the same unit differ only
// in the stop timeout lines and the template-hash label. Identical content is
// not a stop-timeout-only change.
func StopTimeoutOnly(oldContent, newContent []byte) bool {
	if bytes.Equal(oldContent, newContent) {
		return false
	}
	oldStripped := stripTemplateHashLabel(stripStopTimeoutLines(oldContent))
	newStripped := stripTemplateHashLabel(stripStopTimeoutLines(newContent))
	return bytes.Equal(oldStripped, newStripped)
}
