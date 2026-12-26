package quadlet

import (
	"fmt"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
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

// DefaultTerminationGracePeriodSeconds is Kubernetes' default for
// spec.terminationGracePeriodSeconds. It bounds a preStop hook and is the base
// of the stop budget the generated unit gets.
const DefaultTerminationGracePeriodSeconds int64 = 30

// TerminationGracePeriodSeconds returns the pod's termination grace period,
// applying the Kubernetes default when the field is unset. An explicit zero is
// kept: it is a real desired state, not a missing value.
func TerminationGracePeriodSeconds(spec *corev1.PodSpec) int64 {
	if spec != nil && spec.TerminationGracePeriodSeconds != nil {
		return *spec.TerminationGracePeriodSeconds
	}
	return DefaultTerminationGracePeriodSeconds
}

// HasPreStop reports whether a container sets lifecycle.preStop.
func HasPreStop(c corev1.Container) bool {
	return c.Lifecycle != nil && c.Lifecycle.PreStop != nil
}

// HasPostStart reports whether a container sets lifecycle.postStart.
func HasPostStart(c corev1.Container) bool {
	return c.Lifecycle != nil && c.Lifecycle.PostStart != nil
}

// ValidateLifecycle rejects lifecycle hooks q8s cannot translate faithfully.
// The API (through internal/server) and the generator both call it, so a
// manifest is never accepted and then silently ignored at render time.
func ValidateLifecycle(c corev1.Container, grace int64) error {
	for _, item := range []struct {
		name    string
		handler *corev1.LifecycleHandler
	}{
		{"postStart", lifecyclePostStart(c)},
		{"preStop", lifecyclePreStop(c)},
	} {
		if item.handler == nil {
			continue
		}
		if err := validateLifecycleHandler(c, item.name, item.handler, grace); err != nil {
			return err
		}
	}
	return nil
}

func lifecyclePostStart(c corev1.Container) *corev1.LifecycleHandler {
	if c.Lifecycle == nil {
		return nil
	}
	return c.Lifecycle.PostStart
}

func lifecyclePreStop(c corev1.Container) *corev1.LifecycleHandler {
	if c.Lifecycle == nil {
		return nil
	}
	return c.Lifecycle.PreStop
}

// validateLifecycleHandler checks one handler. Kubernetes allows exactly one
// action; tcpSocket is deprecated for hooks and rejected instead of being
// passed to podman. httpGet reuses the probe builder, so port resolution, host
// and header rules are identical to a probe.
func validateLifecycleHandler(c corev1.Container, name string, h *corev1.LifecycleHandler, grace int64) error {
	if h.TCPSocket != nil {
		return fmt.Errorf("%s: tcpSocket lifecycle hooks are not supported by q8s; use exec, httpGet or sleep", name)
	}
	actions := 0
	if h.Exec != nil {
		actions++
	}
	if h.HTTPGet != nil {
		actions++
	}
	if h.Sleep != nil {
		actions++
	}
	switch {
	case actions == 0:
		return fmt.Errorf("%s: lifecycle hook has no action (exec, httpGet or sleep)", name)
	case actions > 1:
		return fmt.Errorf("%s: lifecycle hook sets more than one action", name)
	}
	switch {
	case h.Exec != nil:
		if len(h.Exec.Command) == 0 {
			return fmt.Errorf("%s: exec hook has an empty command", name)
		}
		for _, part := range h.Exec.Command {
			if err := noNULBytes(name+" command", part); err != nil {
				return err
			}
		}
	case h.HTTPGet != nil:
		if _, err := HTTPGetArgv(c, name, h.HTTPGet); err != nil {
			return err
		}
	case h.Sleep != nil:
		if h.Sleep.Seconds < 0 {
			return fmt.Errorf("%s: sleep.seconds must not be negative", name)
		}
		if h.Sleep.Seconds > grace {
			return fmt.Errorf("%s: sleep.seconds %d exceeds terminationGracePeriodSeconds %d", name, h.Sleep.Seconds, grace)
		}
	}
	return nil
}

// writeLifecycleHookLines adds the optional preStop and postStart hook lines
// to a container unit's [Service] section. It must be called after
// writeHookLines so the postStart line follows the fixed post hook. Quadlet
// appends its generated ExecStop=podman rm line after the [Service] section
// q8s writes, so the preStop ExecStop line runs while the container is still
// running. Only the presence of the hook decides whether a line is written;
// no manifest value reaches the line.
func writeLifecycleHookLines(b *strings.Builder, c corev1.Container, grace int64) {
	if hookBinary == "" {
		return
	}
	if HasPreStop(c) {
		b.WriteString(fmt.Sprintf("ExecStop=-%s hook prestop\n", hookBinary))
	}
	if HasPostStart(c) {
		b.WriteString(fmt.Sprintf("ExecStartPost=%s hook poststart\n", hookBinary))
	}
}

// writeContainerStopTimeout adds the podman run stop timeout to a container
// unit. PodmanArgs is used instead of the native StopTimeout= key because
// older quadlet generators reject unknown keys and then emit no unit at all.
func writeContainerStopTimeout(b *strings.Builder, grace int64) {
	b.WriteString(fmt.Sprintf("PodmanArgs=--stop-timeout=%d\n", grace))
}

// writeServiceStopTimeout gives systemd enough time to let podman finish its
// own stop timeout. The extra 15 seconds cover podman's stop and remove work.
func writeServiceStopTimeout(b *strings.Builder, grace int64) {
	b.WriteString(fmt.Sprintf("TimeoutStopSec=%d\n", grace+15))
}
