package quadlet

import (
	"fmt"
	"path/filepath"
	"strings"
)

// hookBinary is the q8s binary path written into the ExecStartPre/Post lines of
// every container unit. q8s serve sets it from its own executable; render-only
// callers and tests leave it empty, which keeps hook lines out of the output.
var hookBinary string

// SetHookBinary sets the q8s binary path rendered into unit hooks. An empty
// path disables hooks again. The path is validated here because it becomes
// part of a unit file line: it must be absolute and must not contain
// whitespace, control characters, '%' or quotes. Invalid paths are refused and
// leave the previous setting untouched.
func SetHookBinary(path string) error {
	if path == "" {
		hookBinary = ""
		return nil
	}
	if err := validateHookBinary(path); err != nil {
		return err
	}
	hookBinary = path
	return nil
}

// HookBinary returns the path currently rendered into unit hooks, or "".
func HookBinary() string {
	return hookBinary
}

// validateHookBinary rejects a value that could split or extend the generated
// ExecStartPre=/ExecStartPost= line. systemd expands '%' specifiers and treats
// quotes specially, and whitespace separates the executable from its argument.
func validateHookBinary(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("hook binary path %q is not absolute", path)
	}
	for _, r := range path {
		switch {
		case r == '%' || r == '"' || r == '\'':
			return fmt.Errorf("hook binary path %q contains a quote or '%%'", path)
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			return fmt.Errorf("hook binary path %q contains whitespace", path)
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("hook binary path %q contains control characters", path)
		}
	}
	return nil
}

// writeHookLines adds the two fixed hook lines to a container unit's
// [Service] section. The lines carry no value from the manifest: the helper
// identifies the unit through the socket and the kernel, as the design
// requires.
func writeHookLines(b *strings.Builder) {
	if hookBinary == "" {
		return
	}
	b.WriteString(fmt.Sprintf("ExecStartPre=%s hook pre\n", hookBinary))
	b.WriteString(fmt.Sprintf("ExecStartPost=%s hook post\n", hookBinary))
}
