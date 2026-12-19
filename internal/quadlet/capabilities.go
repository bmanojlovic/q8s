package quadlet

import (
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// linuxCapabilities is the set of Linux capability names Kubernetes accepts
// in securityContext.capabilities, without the CAP_ prefix. The list is the
// same set the Kubernetes API validates against, so a manifest that is valid
// on Kubernetes is valid here too.
var linuxCapabilities = map[string]bool{
	"AUDIT_CONTROL":      true,
	"AUDIT_READ":         true,
	"AUDIT_WRITE":        true,
	"BLOCK_SUSPEND":      true,
	"BPF":                true,
	"CHECKPOINT_RESTORE": true,
	"CHOWN":              true,
	"DAC_OVERRIDE":       true,
	"DAC_READ_SEARCH":    true,
	"FOWNER":             true,
	"FSETID":             true,
	"IPC_LOCK":           true,
	"IPC_OWNER":          true,
	"KILL":               true,
	"LEASE":              true,
	"LINUX_IMMUTABLE":    true,
	"MAC_ADMIN":          true,
	"MAC_OVERRIDE":       true,
	"MKNOD":              true,
	"NET_ADMIN":          true,
	"NET_BIND_SERVICE":   true,
	"NET_BROADCAST":      true,
	"NET_RAW":            true,
	"PERFMON":            true,
	"SETFCAP":            true,
	"SETGID":             true,
	"SETPCAP":            true,
	"SETUID":             true,
	"SYSLOG":             true,
	"SYS_ADMIN":          true,
	"SYS_BOOT":           true,
	"SYS_CHROOT":         true,
	"SYS_MODULE":         true,
	"SYS_NICE":           true,
	"SYS_PACCT":          true,
	"SYS_PTRACE":         true,
	"SYS_RAWIO":          true,
	"SYS_RESOURCE":       true,
	"SYS_TIME":           true,
	"SYS_TTY_CONFIG":     true,
	"WAKE_ALARM":         true,
}

// podSecurityBaselineCapabilities is the exact capability set the Kubernetes
// Pod Security Standards baseline policy permits. Adding anything else is
// host access: it grants a capability that can affect the host or another
// container beyond what a baseline pod may do.
var podSecurityBaselineCapabilities = map[string]bool{
	"AUDIT_WRITE":      true,
	"CHOWN":            true,
	"DAC_OVERRIDE":     true,
	"FOWNER":           true,
	"FSETID":           true,
	"KILL":             true,
	"MKNOD":            true,
	"NET_BIND_SERVICE": true,
	"SETFCAP":          true,
	"SETGID":           true,
	"SETPCAP":          true,
	"SETUID":           true,
	"SYS_CHROOT":       true,
}

// capabilityNameRE matches the only characters a capability name may contain
// once the optional CAP_ prefix is removed. Whitespace, '=' and control
// characters can never match, so a value that could add or break a quadlet
// line is rejected before it reaches the renderer.
var capabilityNameRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// normalizeCapability returns the Kubernetes spelling of a capability name.
// Podman (and q8s) accepts the name with or without the CAP_ prefix, while
// Kubernetes itself uses the bare upper-case name. ALL is returned as-is and
// only as-is: CAP_ALL is not a capability.
func normalizeCapability(value string) (string, bool) {
	if value == "ALL" {
		return "ALL", true
	}
	name := value
	if strings.HasPrefix(value, "CAP_") {
		name = strings.TrimPrefix(value, "CAP_")
	}
	if !capabilityNameRE.MatchString(name) || !linuxCapabilities[name] {
		return "", false
	}
	return name, true
}

// validateCapabilityValue checks one entry of capabilities.add or
// capabilities.drop. The messages are Kubernetes style and name the field.
func validateCapabilityValue(field string, index int, value corev1.Capability) error {
	raw := string(value)
	if raw == "ALL" {
		return nil
	}
	name := raw
	if strings.HasPrefix(raw, "CAP_") {
		name = strings.TrimPrefix(raw, "CAP_")
	}
	if !capabilityNameRE.MatchString(name) {
		return fmt.Errorf("%s[%d]: Invalid value: %q: must be ALL or an upper-case Linux capability name, with or without the CAP_ prefix, and must not contain whitespace, '=' or control characters",
			field, index, raw)
	}
	if !linuxCapabilities[name] {
		return fmt.Errorf("%s[%d]: Unsupported value: %q: must be ALL or a known Linux capability name, with or without the CAP_ prefix",
			field, index, raw)
	}
	return nil
}

// ValidateContainerCapabilities checks securityContext.capabilities.add and
// .drop on one container. fieldPrefix, when set, is the path of the container
// (for example "spec.containers[0]") and makes the error name the full field.
// The API calls it from validatePodSpecShape, so a Pod, Deployment, Job or
// CronJob with an unknown or malformed capability is rejected with 422
// instead of being stored. The generator calls it again for objects loaded
// from a store, which never pass through admission.
func ValidateContainerCapabilities(fieldPrefix string, c corev1.Container) error {
	if err := validateAllowPrivilegeEscalation(fieldPrefix, c); err != nil {
		return err
	}
	if c.SecurityContext == nil || c.SecurityContext.Capabilities == nil {
		return nil
	}
	caps := c.SecurityContext.Capabilities
	addField := "securityContext.capabilities.add"
	dropField := "securityContext.capabilities.drop"
	if fieldPrefix != "" {
		addField = fieldPrefix + "." + addField
		dropField = fieldPrefix + "." + dropField
	}
	for i, capability := range caps.Add {
		if err := validateCapabilityValue(addField, i, capability); err != nil {
			return err
		}
	}
	for i, capability := range caps.Drop {
		if err := validateCapabilityValue(dropField, i, capability); err != nil {
			return err
		}
	}
	return nil
}

// writeCapabilities translates securityContext.capabilities into the quadlet
// DropCapability= and AddCapability= keys, and allowPrivilegeEscalation: false
// into NoNewPrivileges=true. Drop lines come first because
// podman applies --cap-drop before --cap-add, so drop: [ALL] with add:
// [NET_BIND_SERVICE] leaves that one capability. A container without
// capabilities writes nothing, keeping its rendered unit and template hash
// unchanged.
func writeCapabilities(b *strings.Builder, c corev1.Container) error {
	if err := ValidateContainerCapabilities("", c); err != nil {
		return err
	}
	if c.SecurityContext == nil {
		return nil
	}
	// allowPrivilegeEscalation: false is the no_new_privs flag, which podman
	// sets with --security-opt no-new-privileges. Unset or true writes
	// nothing: podman's default already allows escalation, as Kubernetes does.
	if ape := c.SecurityContext.AllowPrivilegeEscalation; ape != nil && !*ape {
		b.WriteString("NoNewPrivileges=true\n")
	}
	if c.SecurityContext.Capabilities == nil {
		return nil
	}
	caps := c.SecurityContext.Capabilities
	for _, capability := range caps.Drop {
		b.WriteString(fmt.Sprintf("DropCapability=%s\n", capability))
	}
	for _, capability := range caps.Add {
		b.WriteString(fmt.Sprintf("AddCapability=%s\n", capability))
	}
	return nil
}

// addedCapabilityReasons returns the host access reasons for the capabilities
// a container adds. A capability outside the Pod Security Standards baseline
// set grants more host access than a baseline pod has, and ALL grants every
// capability. Dropped capabilities never add host access.
func addedCapabilityReasons(c corev1.Container, containerField string) []string {
	if c.SecurityContext == nil || c.SecurityContext.Capabilities == nil {
		return nil
	}
	var reasons []string
	for _, capability := range c.SecurityContext.Capabilities.Add {
		name, ok := normalizeCapability(string(capability))
		if ok && podSecurityBaselineCapabilities[name] {
			continue
		}
		// ALL and every name outside the baseline set (including a
		// malformed stored value) are host access.
		reasons = append(reasons, fmt.Sprintf("%s.securityContext.capabilities.add[%s]",
			containerField, capability))
	}
	return reasons
}

// validateAllowPrivilegeEscalation rejects the combinations Kubernetes
// rejects: allowPrivilegeEscalation: false together with privileged: true or
// with capabilities.add CAP_SYS_ADMIN, which both imply escalation.
func validateAllowPrivilegeEscalation(fieldPrefix string, c corev1.Container) error {
	sc := c.SecurityContext
	if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		return nil
	}
	field := "securityContext"
	if fieldPrefix != "" {
		field = fieldPrefix + "." + field
	}
	if sc.Privileged != nil && *sc.Privileged {
		return fmt.Errorf("%s: Invalid value: cannot set `allowPrivilegeEscalation` to false and `privileged` to true", field)
	}
	if sc.Capabilities != nil {
		for _, capability := range sc.Capabilities.Add {
			if name, ok := normalizeCapability(string(capability)); ok && name == "SYS_ADMIN" {
				return fmt.Errorf("%s: Invalid value: cannot set `allowPrivilegeEscalation` to false and `capabilities.Add` CAP_SYS_ADMIN", field)
			}
		}
	}
	return nil
}
