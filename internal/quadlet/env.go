package quadlet

import (
	"fmt"
	"strings"
	"unicode"
)

// envLine renders one systemd Environment= line. Values are left unquoted
// when that is safe, so existing units keep byte-identical output (and their
// template hash stays the same); a value containing whitespace, a double
// quote, a backslash, a percent sign or a dollar sign is emitted as one
// double-quoted word with the characters systemd would otherwise interpret
// escaped. A control character (a newline in a multi-line value, for example)
// is written as a C escape inside the quotes, so it stays on one unit line
// and reaches the container unchanged; only NUL, which no unit value can
// carry, is an error.
func envLine(name, value string) (string, error) {
	return unitAssignmentLine("Environment", name, value)
}

// unitAssignmentLine renders one "Directive=name=value" unit-file line
// shared by Environment= and Annotation=. Unquoted values keep the historic
// Environment= output byte-identical; whitespace, a double quote, a
// backslash, a percent sign, a dollar sign or a control character forces one
// double-quoted word with those characters escaped (see escapeQuotedWord).
// The value is otherwise free-form: a newline becomes \n rather than an
// error, while NUL is rejected because it cannot be represented at all.
func unitAssignmentLine(directive, name, value string) (string, error) {
	if strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("%s %s value must not contain a NUL byte", directive, name)
	}

	needsQuoting := strings.IndexFunc(value, func(r rune) bool {
		if r < 0x20 || r == 0x7f {
			return true
		}
		return unicode.IsSpace(r) || r == '"' || r == '\\' || r == '%' || r == '$'
	}) >= 0
	if !needsQuoting {
		return fmt.Sprintf("%s=%s=%s\n", directive, name, value), nil
	}
	return fmt.Sprintf("%s=\"%s=%s\"\n", directive, name, escapeQuotedWord(value, true)), nil
}

// EnvLine is the exported form of envLine, for other systemd unit-file
// writers such as the installer's q8s-api.service.
func EnvLine(name, value string) (string, error) {
	return envLine(name, value)
}
