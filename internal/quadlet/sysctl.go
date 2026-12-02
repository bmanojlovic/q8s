package quadlet

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	corev1 "k8s.io/api/core/v1"
)

// safeSysctls is the Kubernetes safe set: these are namespaced and are
// allowed for every pod without host access. Everything else that is
// namespaced is an administrator-only field (see HostAccessReasons).
var safeSysctls = map[string]bool{
	"kernel.shm_rmid_forced":              true,
	"net.ipv4.ip_local_port_range":        true,
	"net.ipv4.tcp_syncookies":             true,
	"net.ipv4.ping_group_range":           true,
	"net.ipv4.ip_unprivileged_port_start": true,
	"net.ipv4.ip_local_reserved_ports":    true,
	"net.ipv4.tcp_keepalive_time":         true,
	"net.ipv4.tcp_fin_timeout":            true,
	"net.ipv4.tcp_keepalive_intvl":        true,
	"net.ipv4.tcp_keepalive_probes":       true,
}

// sysctlNameRE is the Kubernetes sysctl name shape. Names may use dots or
// slashes as separators; q8s normalises '/' to '.' so the value written to the
// unit file is always the kernel's dotted name.
var sysctlNameRE = regexp.MustCompile(`^[a-z0-9]([-_a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-_a-z0-9]*[a-z0-9])?)*$`)

// NormalizeSysctlName converts the slash form Kubernetes also accepts to the
// dotted kernel name q8s renders.
func NormalizeSysctlName(name string) string {
	return strings.ReplaceAll(name, "/", ".")
}

func validateSysctlName(name string) error {
	if name == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(name) > 253 {
		return fmt.Errorf("must be no more than 253 characters")
	}
	if !sysctlNameRE.MatchString(name) {
		return fmt.Errorf("must match %s", sysctlNameRE)
	}
	return nil
}

// validateSysctlValue accepts the values Kubernetes accepts for a sysctl with
// the extra render-safety rule from q8s: single spaces only between fields
// (so a range such as "1024 65535" is valid), no control characters and no
// quotes. The unit line is written from this value, so anything that could
// break out of it is refused here and again at render time.
func validateSysctlValue(value string) error {
	if value == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(value) > 256 {
		return fmt.Errorf("must be no more than 256 characters")
	}
	previousSpace := true
	for _, r := range value {
		switch {
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("must not contain control characters")
		case r == '"' || r == '\'':
			return fmt.Errorf("must not contain quotes")
		case r == ' ':
			if previousSpace {
				return fmt.Errorf("must use single spaces between fields")
			}
			previousSpace = true
		case unicode.IsSpace(r):
			return fmt.Errorf("must use single spaces between fields")
		default:
			previousSpace = false
		}
	}
	if previousSpace {
		return fmt.Errorf("must use single spaces between fields")
	}
	return nil
}

// sysctlIsNamespaced reports whether the sysctl is namespaced. Kubernetes
// permits exactly these families on a pod; every other sysctl can only be
// changed on the host.
func sysctlIsNamespaced(name string) bool {
	return strings.HasPrefix(name, "net.") ||
		name == "kernel.sem" ||
		strings.HasPrefix(name, "kernel.shm") ||
		strings.HasPrefix(name, "kernel.msg") ||
		strings.HasPrefix(name, "fs.mqueue.")
}

// sysctlIsIPC reports whether the sysctl belongs to the IPC namespace.
func sysctlIsIPC(name string) bool {
	return name == "kernel.sem" ||
		strings.HasPrefix(name, "kernel.shm") ||
		strings.HasPrefix(name, "kernel.msg") ||
		strings.HasPrefix(name, "fs.mqueue.")
}

// sysctlIsHostAccess reports whether a sysctl is namespaced but outside the
// Kubernetes safe set, so configuring it is host access and administrator
// only.
func sysctlIsHostAccess(name string) bool {
	return !safeSysctls[name] && sysctlIsNamespaced(name)
}

// ValidateSysctls applies Kubernetes sysctl rules to a pod spec: name and
// value shape, the safe set, and the hostNetwork/hostIPC conflicts. Namespaced
// sysctls outside the safe set are accepted here; the server's host-access
// check makes them administrator-only. The API calls this from
// validatePodSpecShape and every render path calls it again for objects that
// did not go through the API.
func ValidateSysctls(spec corev1.PodSpec) error {
	if spec.SecurityContext == nil {
		return nil
	}
	for i, sysctl := range spec.SecurityContext.Sysctls {
		name := NormalizeSysctlName(sysctl.Name)
		if err := validateSysctlName(name); err != nil {
			return fmt.Errorf("spec.securityContext.sysctls[%d].name: %w", i, err)
		}
		if err := validateSysctlValue(sysctl.Value); err != nil {
			return fmt.Errorf("spec.securityContext.sysctls[%d].value: %w", i, err)
		}
		// A net.* sysctl with hostNetwork would change the host's network
		// settings. Kubernetes refuses this, including the safe net.* names.
		if spec.HostNetwork && strings.HasPrefix(name, "net.") {
			return fmt.Errorf("spec.securityContext.sysctls[%d]: %s may not be set with hostNetwork", i, name)
		}
		// Likewise, IPC sysctls with hostIPC would change the host's IPC
		// namespace.
		if spec.HostIPC && sysctlIsIPC(name) {
			return fmt.Errorf("spec.securityContext.sysctls[%d]: %s may not be set with hostIPC", i, name)
		}
		if !sysctlIsNamespaced(name) {
			return fmt.Errorf("spec.securityContext.sysctls[%d]: %s is not a namespaced sysctl", i, name)
		}
	}
	return nil
}

// writeContainerSysctls emits Sysctl= lines for the single-container shape.
// It writes nothing when the pod has no sysctls, keeping existing rendered
// bytes (and therefore every running unit) unchanged.
func writeContainerSysctls(b *strings.Builder, spec corev1.PodSpec) error {
	if err := ValidateSysctls(spec); err != nil {
		return err
	}
	if spec.SecurityContext == nil {
		return nil
	}
	for _, sysctl := range spec.SecurityContext.Sysctls {
		b.WriteString(fmt.Sprintf("Sysctl=%s=%s\n", NormalizeSysctlName(sysctl.Name), sysctl.Value))
	}
	return nil
}

// writePodSysctls emits the sysctls of the pod shape. Sysctls belong to the
// pod's shared network and IPC namespaces, so they go on the .pod unit.
// Quadlet's [Pod] section has no portable Sysctl= key, so the values are
// passed through PodmanArgs. podmanArgsWord quotes an argument that contains
// the spaces of a range value, which keeps it one podman argument.
func writePodSysctls(b *strings.Builder, spec corev1.PodSpec) error {
	if err := ValidateSysctls(spec); err != nil {
		return err
	}
	if spec.SecurityContext == nil {
		return nil
	}
	for _, sysctl := range spec.SecurityContext.Sysctls {
		arg := fmt.Sprintf("--sysctl=%s=%s", NormalizeSysctlName(sysctl.Name), sysctl.Value)
		b.WriteString(fmt.Sprintf("PodmanArgs=%s\n", podmanArgsWord(arg)))
	}
	return nil
}

// podmanArgsWord quotes one PodmanArgs word. Quadlet splits PodmanArgs with
// systemd's exec-like splitter, which handles quotes and C escapes: a range
// value such as "1024 65535" has to stay one word, and a backslash has to be
// escaped so the splitter passes it through. Sysctl values contain no quotes
// or control characters (ValidateSysctls rejects them first).
func podmanArgsWord(arg string) string {
	if !strings.ContainsAny(arg, " \t\\") {
		return arg
	}
	return `"` + strings.ReplaceAll(strings.ReplaceAll(arg, `\`, `\\`), `"`, `\"`) + `"`
}
