package quadlet

import (
	"fmt"
	"strings"
	"unicode"

	corev1 "k8s.io/api/core/v1"
)

// ArgPart is one part of an Exec= word. A part with Var set is a systemd
// variable reference to a synthetic Q8S_ARG_<n> variable; otherwise Text is
// literal argv text and is escaped like any other Exec= word text.
type ArgPart struct {
	Text string
	Var  string
}

// ArgWord is one argv element of Exec= made of literal and synthetic-variable
// parts.
type ArgWord struct {
	Parts []ArgPart
}

// ContainerArgPlan is the command/args rendering plan for one container that
// references a Secret-derived environment variable.
type ContainerArgPlan struct {
	UsesSecret bool
	// SplitCommand is true when a command element references a Secret-derived
	// variable (command[0] is rejected earlier), so Entrypoint is written as a
	// plain string and Exec carries command[1:] followed by args.
	SplitCommand  bool
	HasEntrypoint bool
	Entrypoint    string
	Exec          []ArgWord
}

// SecretArgsRender carries the precomputed command/args plans of one workload
// and the path of its .args.env file, which is added to the [Service] section
// of every unit whose plan uses a Secret-derived variable.
type SecretArgsRender struct {
	File       string
	Containers map[string]*ContainerArgPlan
}

// ArgEnvEntry is one synthetic variable written to the .args.env file. Name is
// Q8S_ARG_<n>, Source is the original container environment variable name and
// Value is its Secret-derived value.
type ArgEnvEntry struct {
	Name   string
	Source string
	Value  string
}

// ArgContainerKey is the key used to associate a command/args plan with one
// container of a workload. initContainer selects initContainers versus
// containers.
func ArgContainerKey(initContainer bool, name string) string {
	if initContainer {
		return "init:" + name
	}
	return "container:" + name
}

func planFor(renders *SecretArgsRender, initContainer bool, name string) *ContainerArgPlan {
	if renders == nil {
		return nil
	}
	return renders.Containers[ArgContainerKey(initContainer, name)]
}

// ArgPlanBuilder allocates synthetic Q8S_ARG_<n> variables in order of first
// use across all containers of one workload, so every container can share one
// .args.env file without name collisions.
type ArgPlanBuilder struct {
	synthetic map[string]string
	entries   []ArgEnvEntry
	plans     map[string]*ContainerArgPlan
	next      int
}

// NewArgPlanBuilder starts an empty builder for one workload.
func NewArgPlanBuilder() *ArgPlanBuilder {
	return &ArgPlanBuilder{
		synthetic: make(map[string]string),
		plans:     make(map[string]*ContainerArgPlan),
	}
}

// Entries returns the synthetic environment entries in allocation order.
func (b *ArgPlanBuilder) Entries() []ArgEnvEntry {
	return append([]ArgEnvEntry(nil), b.entries...)
}

// HasRefs reports whether any container referenced a Secret-derived variable.
func (b *ArgPlanBuilder) HasRefs() bool {
	return len(b.entries) > 0
}

// Render returns the render metadata, or nil when no container referenced a
// Secret-derived variable. File is left for the caller to set after writing
// the .args.env file.
func (b *ArgPlanBuilder) Render() *SecretArgsRender {
	if len(b.entries) == 0 {
		return nil
	}
	containers := make(map[string]*ContainerArgPlan, len(b.plans))
	for key, plan := range b.plans {
		containers[key] = plan
	}
	return &SecretArgsRender{Containers: containers}
}

type rawArgPart struct {
	text      string
	secretVar string
}

type rawArgWord struct {
	parts []rawArgPart
}

func (w rawArgWord) hasSecret() bool {
	for _, part := range w.parts {
		if part.secretVar != "" {
			return true
		}
	}
	return false
}

func (w rawArgWord) plainText() string {
	var b strings.Builder
	for _, part := range w.parts {
		b.WriteString(part.text)
	}
	return b.String()
}

// PlanContainer expands one container's command and args using its final
// environment. If no element references a Secret-derived variable it leaves
// the original command and args for the generator to expand at render time.
// Otherwise it records a split Entrypoint/Exec plan and returns an error for
// an executable that cannot be represented safely.
func (b *ArgPlanBuilder) PlanContainer(key string, c corev1.Container, values map[string]string, secret map[string]bool, fieldPath string) error {
	expandWord := func(input string) rawArgWord {
		tokens := scanExpansion(input, func(name string) (string, bool) {
			value, ok := values[name]
			return value, ok
		})
		var parts []rawArgPart
		appendText := func(text string) {
			if text == "" {
				return
			}
			if n := len(parts); n > 0 && parts[n-1].secretVar == "" {
				parts[n-1].text += text
				return
			}
			parts = append(parts, rawArgPart{text: text})
		}
		for _, token := range tokens {
			if !token.isRef {
				appendText(token.literal)
				continue
			}
			if secret[token.name] {
				parts = append(parts, rawArgPart{secretVar: token.name})
				continue
			}
			appendText(token.value)
		}
		return rawArgWord{parts: parts}
	}

	commandWords := make([]rawArgWord, len(c.Command))
	for i, part := range c.Command {
		commandWords[i] = expandWord(part)
	}
	argWords := make([]rawArgWord, len(c.Args))
	for i, part := range c.Args {
		argWords[i] = expandWord(part)
	}

	commandUsesSecret := false
	for _, word := range commandWords {
		if word.hasSecret() {
			commandUsesSecret = true
			break
		}
	}
	argsUseSecret := false
	for _, word := range argWords {
		if word.hasSecret() {
			argsUseSecret = true
			break
		}
	}
	if !commandUsesSecret && !argsUseSecret {
		return nil
	}

	if len(commandWords) > 0 && commandWords[0].hasSecret() {
		return fmt.Errorf("%s.command[0]: Unsupported value: the executable must not reference a Secret-derived variable on q8s", fieldPath)
	}
	entrypoint := ""
	if commandUsesSecret {
		entrypoint = commandWords[0].plainText()
		if !plainEntrypointAllowed(entrypoint) {
			return fmt.Errorf("%s.command[0]: Unsupported value: the executable cannot be represented as a plain Entrypoint when the command references a Secret-derived variable on q8s", fieldPath)
		}
	}

	convertWord := func(word rawArgWord) ArgWord {
		out := ArgWord{}
		for _, part := range word.parts {
			if part.secretVar == "" {
				if part.text != "" {
					out.Parts = append(out.Parts, ArgPart{Text: part.text})
				}
				continue
			}
			synthKey := key + "\x00" + part.secretVar
			synthetic, ok := b.synthetic[synthKey]
			if !ok {
				synthetic = fmt.Sprintf("Q8S_ARG_%d", b.next)
				b.next++
				b.synthetic[synthKey] = synthetic
				b.entries = append(b.entries, ArgEnvEntry{
					Name:   synthetic,
					Source: part.secretVar,
					Value:  values[part.secretVar],
				})
			}
			out.Parts = append(out.Parts, ArgPart{Var: synthetic})
		}
		return out
	}

	var exec []ArgWord
	if commandUsesSecret {
		for i := 1; i < len(commandWords); i++ {
			exec = append(exec, convertWord(commandWords[i]))
		}
	}
	for _, word := range argWords {
		exec = append(exec, convertWord(word))
	}
	b.plans[key] = &ContainerArgPlan{
		UsesSecret:    true,
		SplitCommand:  commandUsesSecret,
		HasEntrypoint: commandUsesSecret && len(commandWords) > 0,
		Entrypoint:    entrypoint,
		Exec:          exec,
	}
	return nil
}

// plainEntrypointAllowed reports whether value can be written as a plain
// quadlet Entrypoint= string. Spaces, quotes, control characters and '[' are
// not allowed because quadlet's plain form cannot carry them safely.
func plainEntrypointAllowed(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
		if strings.ContainsRune("\"'[", r) {
			return false
		}
	}
	return true
}

func secretArgsFile(renders *SecretArgsRender) string {
	if renders == nil {
		return ""
	}
	return renders.File
}

// writeServiceArgEnvFile adds the .args.env EnvironmentFile= line to a
// [Service] section when plan references a Secret-derived variable.
func writeServiceArgEnvFile(b *strings.Builder, renders *SecretArgsRender, plan *ContainerArgPlan) error {
	if plan == nil || !plan.UsesSecret {
		return nil
	}
	file := secretArgsFile(renders)
	if file == "" {
		return fmt.Errorf("container arguments reference a Secret-derived variable but no args env file is configured")
	}
	if err := validatePath("argsEnvFile", file); err != nil {
		return err
	}
	b.WriteString("EnvironmentFile=" + file + "\n")
	return nil
}
