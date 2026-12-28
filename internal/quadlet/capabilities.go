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
// .drop and securityContext.seLinuxOptions on one container. fieldPrefix, when
// set, is the path of the container (for example "spec.containers[0]") and
// makes the error name the full field. The API calls it from
// validatePodSpecShape, so a Pod, Deployment, Job or CronJob with an unknown or
// malformed capability or SELinux option is rejected with 422 instead of being
// stored. The generator calls it again for objects loaded from a store, which
// never pass through admission.
func ValidateContainerCapabilities(fieldPrefix string, c corev1.Container) error {
	if err := validateAllowPrivilegeEscalation(fieldPrefix, c); err != nil {
		return err
	}
	if c.SecurityContext != nil {
		if err := ValidateSELinuxOptions(selinuxFieldPrefix(fieldPrefix), c.SecurityContext.SELinuxOptions); err != nil {
			return err
		}
		seccompField := "securityContext.seccompProfile"
		cgroupField := "securityContext.cgroupOptions"
		if fieldPrefix != "" {
			seccompField = fieldPrefix + "." + seccompField
			cgroupField = fieldPrefix + "." + cgroupField
		}
		if err := ValidateSeccompProfile(seccompField, c.SecurityContext.SeccompProfile); err != nil {
			return err
		}
		if c.SecurityContext.CgroupOptions != nil {
			return fmt.Errorf("%s: Unsupported value: cgroupOptions is not supported by q8s", cgroupField)
		}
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

const selinuxMaxValueLength = 256

// selinuxNameRE matches a SELinux user, role or type value. The allowed
// characters cannot start a new quadlet line or add a directive.
var selinuxNameRE = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// selinuxLevelRE matches a SELinux MLS/MCS level such as s0, s0:c1,c2 or
// s0-s0:c0.c1023.
var selinuxLevelRE = regexp.MustCompile(`^[A-Za-z0-9_.:,-]+$`)

// selinuxFieldPrefix returns the field path of a container's seLinuxOptions.
func selinuxFieldPrefix(fieldPrefix string) string {
	field := "securityContext.seLinuxOptions"
	if fieldPrefix != "" {
		field = fieldPrefix + "." + field
	}
	return field
}

// ValidateSELinuxOptions checks one SELinuxOptions value. fieldPrefix is the
// full field path of the seLinuxOptions object, for example
// "spec.containers[0].securityContext.seLinuxOptions". Empty fields are unset
// and accepted. The generator and the API share this rule so a stored object
// cannot put an unsafe value into a quadlet line or a podman argv.
func ValidateSELinuxOptions(fieldPrefix string, opts *corev1.SELinuxOptions) error {
	if opts == nil {
		return nil
	}
	fields := []struct {
		name  string
		value string
		re    *regexp.Regexp
	}{
		{"user", opts.User, selinuxNameRE},
		{"role", opts.Role, selinuxNameRE},
		{"type", opts.Type, selinuxNameRE},
		{"level", opts.Level, selinuxLevelRE},
	}
	for _, f := range fields {
		if f.value == "" {
			continue
		}
		field := f.name
		if fieldPrefix != "" {
			field = fieldPrefix + "." + field
		}
		if len(f.value) > selinuxMaxValueLength || !f.re.MatchString(f.value) {
			return fmt.Errorf("%s: Invalid value: %q: must be at most %d characters and use only the allowed SELinux characters", field, f.value, selinuxMaxValueLength)
		}
	}
	return nil
}

// MergeSELinuxOptions combines the pod-level and container-level options.
// Each non-empty container field overrides the pod-level field of the same
// name. It returns nil when no field is set.
func MergeSELinuxOptions(podOpts, containerOpts *corev1.SELinuxOptions) *corev1.SELinuxOptions {
	if podOpts == nil && containerOpts == nil {
		return nil
	}
	var out corev1.SELinuxOptions
	if podOpts != nil {
		out = *podOpts
	}
	if containerOpts != nil {
		if containerOpts.User != "" {
			out.User = containerOpts.User
		}
		if containerOpts.Role != "" {
			out.Role = containerOpts.Role
		}
		if containerOpts.Type != "" {
			out.Type = containerOpts.Type
		}
		if containerOpts.Level != "" {
			out.Level = containerOpts.Level
		}
	}
	if out.User == "" && out.Role == "" && out.Type == "" && out.Level == "" {
		return nil
	}
	return &out
}

// writeSELinuxOptions translates the effective securityContext.seLinuxOptions
// into the quadlet SecurityLabelType= and SecurityLabelLevel= keys, and
// PodmanArgs= security-opt flags for user and role. A container without
// options writes nothing, keeping its rendered unit and template hash
// unchanged.
func writeSELinuxOptions(b *strings.Builder, spec corev1.PodSpec, c corev1.Container) error {
	if c.HostCgroupNamespace != nil && *c.HostCgroupNamespace && spec.HostUsers != nil && !*spec.HostUsers {
		return fmt.Errorf("hostCgroupNamespace: must not be true when spec.hostUsers is false")
	}
	var podOpts *corev1.SELinuxOptions
	if spec.SecurityContext != nil {
		podOpts = spec.SecurityContext.SELinuxOptions
		if err := ValidateSELinuxOptions("spec.securityContext.seLinuxOptions", podOpts); err != nil {
			return err
		}
		if err := ValidateSeccompProfile("spec.securityContext.seccompProfile", spec.SecurityContext.SeccompProfile); err != nil {
			return err
		}
	}
	var containerOpts *corev1.SELinuxOptions
	if c.SecurityContext != nil {
		containerOpts = c.SecurityContext.SELinuxOptions
		if err := ValidateSELinuxOptions("securityContext.seLinuxOptions", containerOpts); err != nil {
			return err
		}
	}
	opts := MergeSELinuxOptions(podOpts, containerOpts)
	if opts == nil {
		return nil
	}
	if opts.Type != "" {
		b.WriteString(fmt.Sprintf("SecurityLabelType=%s\n", opts.Type))
	}
	if opts.Level != "" {
		b.WriteString(fmt.Sprintf("SecurityLabelLevel=%s\n", opts.Level))
	}
	if opts.User != "" {
		b.WriteString(fmt.Sprintf("PodmanArgs=--security-opt label=user:%s\n", opts.User))
	}
	if opts.Role != "" {
		b.WriteString(fmt.Sprintf("PodmanArgs=--security-opt label=role:%s\n", opts.Role))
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
