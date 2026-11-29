package quadlet

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// This file pins the "pass it to the container verbatim" contract: command,
// args, env values and exec probe commands may contain newlines and the
// characters systemd interprets, and must still come back byte for byte after
// the unit file has been parsed the way quadlet and systemd parse it.

// unescapeUnitWord undoes escapeQuotedWord for one double-quoted unit word:
// the C escapes quadlet decodes (\\, \", \n, \r, \t, \xHH) and the doubled
// '$' and '%' that collapse to one character. It fails on an escape q8s never
// writes, so the test cannot silently accept a malformed unit line.
func unescapeUnitWord(t *testing.T, word string) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		c := word[i]
		if c == '$' || c == '%' {
			if i+1 >= len(word) || word[i+1] != c {
				t.Fatalf("single %q in quoted word %q (systemd would expand it)", c, word)
			}
			b.WriteByte(c)
			i++
			continue
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(word) {
			t.Fatalf("dangling backslash in quoted word %q", word)
		}
		switch word[i] {
		case '\\':
			b.WriteByte('\\')
		case '"':
			b.WriteByte('"')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'x':
			if i+2 >= len(word) {
				t.Fatalf("short \\x escape in quoted word %q", word)
			}
			v, err := strconv.ParseUint(word[i+1:i+3], 16, 8)
			if err != nil {
				t.Fatalf("bad \\x escape in quoted word %q: %v", word, err)
			}
			b.WriteByte(byte(v))
			i += 2
		default:
			t.Fatalf("unexpected escape \\%c in quoted word %q", word[i], word)
		}
	}
	return b.String()
}

// decodeExecWords splits a rendered Exec= value into words the way systemd
// does: spaces separate, a double-quoted word is one word with its escapes
// decoded.
func decodeExecWords(t *testing.T, value string) []string {
	t.Helper()
	var words []string
	for i := 0; i < len(value); {
		if value[i] == ' ' {
			i++
			continue
		}
		if value[i] != '"' {
			start := i
			for i < len(value) && value[i] != ' ' {
				i++
			}
			words = append(words, value[start:i])
			continue
		}
		i++
		var raw strings.Builder
		for {
			if i >= len(value) {
				t.Fatalf("unterminated quoted word in Exec value %q", value)
			}
			if value[i] == '"' {
				i++
				break
			}
			if value[i] == '\\' && i+1 < len(value) {
				raw.WriteByte(value[i])
				i++
			}
			raw.WriteByte(value[i])
			i++
		}
		words = append(words, unescapeUnitWord(t, raw.String()))
	}
	return words
}

// decodeEntrypointValue undoes escapeUnitSpecifiers on the Entrypoint= value
// and JSON-decodes it, the way quadlet turns the JSON back into argv.
func decodeEntrypointValue(t *testing.T, value string) []string {
	t.Helper()
	raw := strings.ReplaceAll(value, "$$", "$")
	raw = strings.ReplaceAll(raw, "%%", "%")
	var argv []string
	if err := json.Unmarshal([]byte(raw), &argv); err != nil {
		t.Fatalf("Entrypoint value is not valid JSON: %v (value %q)", err, raw)
	}
	return argv
}

// assertNoLineBreak fails when a rendered directive value contains a raw
// character that would split or end the unit-file line. JSON values may keep
// other control characters (DEL is legal in JSON text), so this only checks
// the end-of-line characters.
func assertNoLineBreak(t *testing.T, directive, value string) {
	t.Helper()
	if i := strings.IndexAny(value, "\n\r\x00"); i >= 0 {
		t.Fatalf("%s value contains raw control character %q: %q", directive, value[i], value)
	}
}

// assertAllControlsEscaped is the stricter check for Exec= words, where every
// control character must be a C escape.
func assertAllControlsEscaped(t *testing.T, directive, value string) {
	t.Helper()
	if i := strings.IndexFunc(value, unicode.IsControl); i >= 0 {
		t.Fatalf("%s value contains raw control character %q: %q", directive, value[i], value)
	}
}

// unitLineValue returns the value of the first "Directive=" line.
func unitLineValue(t *testing.T, out, directive string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, directive+"=") {
			return strings.TrimPrefix(line, directive+"=")
		}
	}
	t.Fatalf("no %s= line in output:\n%s", directive, out)
	return ""
}

func verbatimRuntimePod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "app", Image: "img"},
		}},
	}
}

func renderRuntimePod(t *testing.T, pod *corev1.Pod) string {
	t.Helper()
	b, err := Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	return string(b)
}

// trickyExecParts is the table of values that used to be rejected or mangled:
// backslashes, dollar and percent expansion, quotes, a shell script with
// newlines and raw control characters.
func trickyExecParts() []string {
	return []string{
		`\.txt`,
		`$HOME`,
		`${X}`,
		`$(VAR)`,
		`50%`,
		`%s %d %%`,
		`"q"`,
		`a b`,
		`it's`,
		"line1\nline2",
		"crlf\r\n\ttab",
		`back\slash`,
		"!bang`tick`",
		"a\x01b\x7fc",
	}
}

func TestExecArgsVerbatinRoundTripTricky(t *testing.T) {
	for _, arg := range trickyExecParts() {
		t.Run(strconv.Quote(arg), func(t *testing.T) {
			pod := verbatimRuntimePod()
			args := []string{"grep", arg, "--", "x"}
			pod.Spec.Containers[0].Args = args
			out := renderRuntimePod(t, pod)

			value := unitLineValue(t, out, "Exec")
			assertAllControlsEscaped(t, "Exec", value)
			if got := decodeExecWords(t, value); !reflect.DeepEqual(got, args) {
				t.Errorf("Exec decoded to %q, want %q (raw value %q)", got, args, value)
			}
		})
	}
}

func TestExecArgsMultiLineShellScript(t *testing.T) {
	script := "set -eu\necho one\necho \"two words\"\n"
	pod := verbatimRuntimePod()
	pod.Spec.Containers[0].Args = []string{"sh", "-c", script}
	out := renderRuntimePod(t, pod)

	value := unitLineValue(t, out, "Exec")
	assertAllControlsEscaped(t, "Exec", value)
	want := []string{"sh", "-c", script}
	if got := decodeExecWords(t, value); !reflect.DeepEqual(got, want) {
		t.Errorf("Exec decoded to %q, want %q (raw value %q)", got, want, value)
	}
}

func TestCommandEntrypointRoundTripTricky(t *testing.T) {
	for _, part := range trickyExecParts() {
		t.Run(strconv.Quote(part), func(t *testing.T) {
			pod := verbatimRuntimePod()
			command := []string{"/bin/sh", "-c", part}
			pod.Spec.Containers[0].Command = command
			out := renderRuntimePod(t, pod)

			value := unitLineValue(t, out, "Entrypoint")
			assertNoLineBreak(t, "Entrypoint", value)
			if got := decodeEntrypointValue(t, value); !reflect.DeepEqual(got, command) {
				t.Errorf("Entrypoint decoded to %q, want %q (raw value %q)", got, command, value)
			}
		})
	}
}

func TestCommandMultiLineShellScript(t *testing.T) {
	script := "set -eu\necho one\necho \"two words\"\n"
	pod := verbatimRuntimePod()
	pod.Spec.Containers[0].Command = []string{"/bin/sh", "-c", script}
	out := renderRuntimePod(t, pod)

	value := unitLineValue(t, out, "Entrypoint")
	assertNoLineBreak(t, "Entrypoint", value)
	want := []string{"/bin/sh", "-c", script}
	if got := decodeEntrypointValue(t, value); !reflect.DeepEqual(got, want) {
		t.Errorf("Entrypoint decoded to %q, want %q (raw value %q)", got, want, value)
	}
}

func TestEnvValuesVerbatinRoundTrip(t *testing.T) {
	env := []corev1.EnvVar{
		{Name: "DOLLAR", Value: "$HOME"},
		{Name: "BRACED", Value: "${X}"},
		{Name: "MULTI", Value: "line one\nline two"},
		{Name: "PEM", Value: "-----BEGIN KEY-----\nMIIB\n-----END KEY-----"},
		{Name: "MIXED", Value: "a b\\c\"d%e$f\r\n\t"},
	}
	pod := verbatimRuntimePod()
	pod.Spec.Containers[0].Env = env

	// Render a unit per variable so each Environment= line can be parsed on
	// its own with the same helper the env tests use.
	for _, ev := range env {
		t.Run(ev.Name, func(t *testing.T) {
			pod := verbatimRuntimePod()
			pod.Spec.Containers[0].Env = []corev1.EnvVar{ev}
			out := renderRuntimePod(t, pod)

			var line string
			for _, candidate := range strings.Split(out, "\n") {
				if strings.HasPrefix(candidate, "Environment=") {
					line = candidate + "\n"
				}
			}
			if line == "" {
				t.Fatalf("no Environment= line in output:\n%s", out)
			}
			name, got := parseSystemdEnvLine(t, line)
			if name != ev.Name {
				t.Errorf("parsed name = %q, want %q (line %q)", name, ev.Name, line)
			}
			if got != ev.Value {
				t.Errorf("parsed value = %q, want %q (line %q)", got, ev.Value, line)
			}
		})
	}
}

func TestExecProbeDollarAndNewlineVerbatim(t *testing.T) {
	command := []string{"sh", "-c", "echo $HOME ${X} 50%\nnext line"}
	pod := verbatimRuntimePod()
	pod.Spec.Containers[0].LivenessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: command},
		},
	}
	out := renderRuntimePod(t, pod)

	value := unitLineValue(t, out, "HealthCmd")
	assertNoLineBreak(t, "HealthCmd", value)
	if got := probeCmdArgv(t, value); !reflect.DeepEqual(got, command) {
		t.Errorf("HealthCmd decoded to %q, want %q (raw value %q)", got, command, value)
	}
}

func TestExecStringsNULRejected(t *testing.T) {
	cases := []struct {
		name string
		set  func(*corev1.Container)
	}{
		{"command", func(c *corev1.Container) { c.Command = []string{"a\x00b"} }},
		{"args", func(c *corev1.Container) { c.Args = []string{"a\x00b"} }},
		{"env", func(c *corev1.Container) { c.Env = []corev1.EnvVar{{Name: "FOO", Value: "a\x00b"}} }},
		{"exec probe", func(c *corev1.Container) {
			c.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"a\x00b"}},
			}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := verbatimRuntimePod()
			tc.set(&pod.Spec.Containers[0])
			if _, err := Container(pod.Name, pod, "", nil, nil, "", nil); err == nil {
				t.Fatalf("expected an error for a NUL in %s", tc.name)
			}
			if err := ValidateCommandArgsEnv(pod.Spec.Containers[0]); err == nil {
				t.Fatalf("ValidateCommandArgsEnv accepted a NUL in %s", tc.name)
			}
		})
	}
}

func TestValidateCommandArgsEnvAllowsNewlines(t *testing.T) {
	c := corev1.Container{
		Command: []string{"sh", "-c", "echo one\necho two"},
		Args:    []string{"a\nb"},
		Env:     []corev1.EnvVar{{Name: "PEM", Value: "a\nb"}},
		LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"sh", "-c", "a\nb"}},
		}},
	}
	if err := ValidateCommandArgsEnv(c); err != nil {
		t.Fatalf("ValidateCommandArgsEnv rejected newlines: %v", err)
	}
}

// TestShellJoinPlainPartsUnchanged pins the historic rendering for parts with
// nothing systemd interprets: those containers must keep their unit bytes.
func TestShellJoinPlainPartsUnchanged(t *testing.T) {
	cases := []struct {
		parts []string
		want  string
	}{
		{[]string{"echo", "hello"}, "echo hello"},
		{[]string{"/bin/sh", "-c", "ls -la"}, `/bin/sh -c "ls -la"`},
		{[]string{"simple"}, "simple"},
		{[]string{"--flag=true", "/data"}, "--flag=true /data"},
	}
	for _, tc := range cases {
		if got := shellJoin(tc.parts); got != tc.want {
			t.Errorf("shellJoin(%q) = %q, want %q", tc.parts, got, tc.want)
		}
	}
}

func TestExecArgsCombinedSpecials(t *testing.T) {
	args := []string{"grep", `\.txt`, "$HOME", "${X}", "50%", `"q"`, "a b"}
	pod := verbatimRuntimePod()
	pod.Spec.Containers[0].Args = args
	out := renderRuntimePod(t, pod)

	value := unitLineValue(t, out, "Exec")
	assertAllControlsEscaped(t, "Exec", value)
	if got := decodeExecWords(t, value); !reflect.DeepEqual(got, args) {
		t.Errorf("Exec decoded to %q, want %q (raw value %q)", got, args, value)
	}
	// systemd must not see a lone $ or % (it would expand them) and the
	// backslash must be double-escaped for quadlet's C unescaping.
	if strings.Contains(value, `\.txt`) && !strings.Contains(value, `\\.txt`) {
		t.Errorf("backslash was not escaped for quadlet: %q", value)
	}
}
