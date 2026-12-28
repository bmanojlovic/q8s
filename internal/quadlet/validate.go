package quadlet

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
)

// This file validates every client-supplied string field before it's
// interpolated into a generated quadlet/systemd unit file. These files are
// plain "Key=Value" INI-style text — an unvalidated value containing a
// newline doesn't just corrupt a line, it opens a brand new line (and, with
// a blank line plus "[Section]", a brand new section) in a file that systemd
// will load and execute directives from. Rejecting bad input here, at the
// one place all four generator functions funnel through, closes that off
// regardless of which handler (Pod, Job, CronJob, Deployment instance,
// startup reconciliation) constructed the spec.

// The ids podman allocates for a rootful pod's user namespace
// (UserNS=auto:size=N). The default is large enough for any uid or gid an
// image or workload is likely to use, and small compared to the 2^31 ids q8s
// provides through the containers subordinate range. The bounds keep a
// mistyped annotation from exhausting that range or asking podman for an
// unusable namespace.
const (
	UserNSSizeDefault = 65536
	UserNSSizeMin     = 1024
	UserNSSizeMax     = 16777216
)

// userNSSizeRE matches a plain decimal integer. Anything else (sign,
// whitespace, newline) is rejected before Atoi, so a value can never add a
// line to the generated unit file.
var userNSSizeRE = regexp.MustCompile(`^[0-9]+$`)

// parseUserNSSize parses and bounds-checks a q8s.io/userns-size value.
func parseUserNSSize(value string) (int, error) {
	if len(value) == 0 || len(value) > 10 || !userNSSizeRE.MatchString(value) {
		return 0, invalidUserNSSize(value)
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < UserNSSizeMin || n > UserNSSizeMax {
		return 0, invalidUserNSSize(value)
	}
	return n, nil
}

func invalidUserNSSize(value string) error {
	return fmt.Errorf("annotation %s: value %q is invalid: must be a decimal integer between %d and %d",
		AnnotationUserNSSize, value, UserNSSizeMin, UserNSSizeMax)
}

// ValidateUserNSSize reports whether a q8s.io/userns-size annotation value is
// a decimal integer in the range podman can size a user namespace from. The
// API calls it so a bad value is rejected with 422 instead of being stored
// and silently replaced by the default at render time.
func ValidateUserNSSize(value string) error {
	_, err := parseUserNSSize(value)
	return err
}

// imageRE is a conservative superset of valid OCI/Docker image references
// (registry/repo:tag@digest) — permissive enough for real image names,
// strict enough to exclude whitespace, quotes, and control characters.
var imageRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-/:@]*$`)

func validateImage(image string) error {
	if image == "" || len(image) > 512 || !imageRE.MatchString(image) {
		return fmt.Errorf("image %q is not a valid image reference", image)
	}
	return nil
}

// ValidateImage is the image reference check every rendered container uses.
// The API calls it for ephemeral containers, whose image reaches a podman
// argv instead of a quadlet file, so the same rule applies.
func ValidateImage(image string) error { return validateImage(image) }

// envNameRE matches POSIX environment variable name rules (same as real k8s).
var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateEnvName(name string) error {
	if !envNameRE.MatchString(name) {
		return fmt.Errorf("environment variable name %q is invalid", name)
	}
	return nil
}

// ValidateEnvName is the environment variable name check every rendered
// container uses. Ephemeral container env values reach a podman argv, so the
// same rule applies there.
func ValidateEnvName(name string) error { return validateEnvName(name) }

// ValidateWorkingDir is the absolute path check every rendered container's
// workingDir uses. Ephemeral container workingDir reaches a podman argv.
func ValidateWorkingDir(value string) error { return validatePath("workingDir", value) }

// nameRE matches the RFC 1123 label rules q8s enforces on Namespace/Name at
// the API boundary (see internal/server/validate.go). Used here for values
// that reference other q8s-managed objects by name — PVC claims, ConfigMap/
// Secret names in a volume mount — so a malformed reference can't smuggle
// extra directives into the generated unit file either.
var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func validateRefName(kind, value string) error {
	if value == "" || len(value) > 253 || !nameRE.MatchString(value) {
		return fmt.Errorf("%s %q is invalid", kind, value)
	}
	return nil
}

// objectNameRE matches the DNS subdomain form Kubernetes gives ConfigMap and
// Secret names. Unlike nameRE it allows dots, which the virtual
// kube-root-ca.crt ConfigMap needs. Every element stays a lowercase RFC 1123
// label, so the value is still a single safe path element.
var objectNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func validateObjectRefName(kind, value string) error {
	if value == "" || len(value) > 253 || !objectNameRE.MatchString(value) {
		return fmt.Errorf("%s %q is invalid", kind, value)
	}
	return nil
}

// pathRE allows normal absolute path characters, excluding control
// characters and double quotes (which could break out of quoted values).
var pathRE = regexp.MustCompile(`^/[^\x00-\x1f"]*$`)

func validatePath(kind, value string) error {
	if !pathRE.MatchString(value) {
		return fmt.Errorf("%s %q must be an absolute path with no control characters", kind, value)
	}
	return nil
}

// ValidateHostPath checks the path of a Kubernetes hostPath volume before it
// becomes the source of a Volume=<src>:<dst> quadlet line. The path must be
// absolute and clean, so ".." and a trailing slash cannot name one host
// directory while displaying another. It must pass the same field validation
// as every other path q8s writes into a unit file, and it must not contain
// ':' or ',' because those separate the source, destination and options of
// the Volume= line.
func ValidateHostPath(value string) error {
	if value == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value {
		return fmt.Errorf("host path %q must be an absolute, clean path", value)
	}
	if err := validatePath("host path", value); err != nil {
		return err
	}
	if strings.ContainsAny(value, ":,") {
		return fmt.Errorf("host path %q must not contain ':' or ','", value)
	}
	return nil
}

// ValidateSubPath checks a volumeMounts[].subPath before it becomes part of a
// bind mount source or the subpath option of a Mount= line. Kubernetes accepts
// only a relative path inside the volume. q8s additionally requires the path to
// be clean and to consist of non-empty elements, and refuses anything that
// would break out of the generated line or name another host path than it
// displays.
func ValidateSubPath(value string) error {
	if value == "" {
		return fmt.Errorf("must not be empty")
	}
	if filepath.IsAbs(value) || strings.HasPrefix(value, "/") {
		return fmt.Errorf("must be a relative path")
	}
	for _, elem := range strings.Split(value, "/") {
		switch elem {
		case "":
			return fmt.Errorf("must not contain an empty path element")
		case ".":
			return fmt.Errorf("must not contain a '.' path element")
		case "..":
			return fmt.Errorf("must not contain '..'")
		}
	}
	if cleaned := filepath.Clean(value); cleaned != value {
		return fmt.Errorf("must be a clean relative path")
	}
	for _, r := range value {
		if r < 0x20 || r == '"' {
			return fmt.Errorf("must not contain control characters or double quotes")
		}
	}
	if strings.ContainsAny(value, ":,") {
		return fmt.Errorf("must not contain ':' or ','")
	}
	return nil
}

// ValidateBindMountOptions checks one volumeMounts[].bindMountOptions list.
// Only noexec, nodev and nosuid are supported; any other option or duplicate
// is rejected so the generated mount line stays a fixed, safe option list.
func ValidateBindMountOptions(field string, options []string) error {
	seen := make(map[string]bool, len(options))
	for i, option := range options {
		switch option {
		case "noexec", "nodev", "nosuid":
			if seen[option] {
				return fmt.Errorf("%s[%d]: Duplicate value: %q: bindMountOptions must not contain duplicate options", field, i, option)
			}
			seen[option] = true
		default:
			return fmt.Errorf("%s[%d]: Unsupported value: %q: bindMountOptions must be one of noexec, nodev, nosuid", field, i, option)
		}
	}
	return nil
}

// ValidateSeccompProfile rejects the OCI seccomp profile source, which q8s
// cannot fetch or apply. Other seccomp profile types are left untouched as
// before. field is the full path of the seccompProfile object.
func ValidateSeccompProfile(field string, profile *corev1.SeccompProfile) error {
	if profile == nil {
		return nil
	}
	if profile.Type == corev1.SeccompProfileTypeOCI {
		return fmt.Errorf("%s.type: Unsupported value: %q: OCI seccomp profiles are not supported by q8s", field, profile.Type)
	}
	if profile.OCI != nil {
		return fmt.Errorf("%s.oci: Unsupported value: OCI seccomp profiles are not supported by q8s", field)
	}
	return nil
}

// namedVolumeSubPathRE matches the subPath values q8s accepts for a directory
// it creates inside a named Podman volume. It is deliberately narrower than
// ValidateSubPath: the path is still a host path built by the pre hook, and
// the kubelet's own subPath values in practice use only these characters.
var namedVolumeSubPathRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// ValidateNamedVolumeSubPath applies the extra rule for a subPath on a named
// Podman volume (a standard or standard-shared PVC, or an emptyDir). The pre
// hook mkdirs this directory, so the value must stay a simple path. The API
// calls it so the value is rejected with 422 before it is stored; the generator
// calls it again for objects that bypassed admission, and the hook action
// validates it once more before touching the host.
func ValidateNamedVolumeSubPath(value string) error {
	if err := ValidateSubPath(value); err != nil {
		return err
	}
	if !namedVolumeSubPathRE.MatchString(value) {
		return fmt.Errorf("must contain only letters, digits, '.', '_' and '-' in each path element")
	}
	return nil
}

// namedVolumeNameRE matches the names q8s generates for a named Podman
// volume: namespace and object names joined with '_', with an optional
// truncation hash. The leading alphanumeric keeps a generated name from
// looking like an option when it is passed to podman.
var namedVolumeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validateNamedVolumeName checks a Podman volume name before the renderer
// puts it into a Mount= line or the hook action passes it to podman.
func validateNamedVolumeName(value string) error {
	if value == "" || len(value) > 255 || !namedVolumeNameRE.MatchString(value) {
		return fmt.Errorf("volume name %q is invalid", value)
	}
	return nil
}

// noControlChars rejects newlines, carriage returns, and NUL bytes - the
// characters that let a value break out of a single "Key=Value" line. It is
// for fields that must stay on one line and are not free-form argv or env
// values: paths, header values, labels and generated health check commands.
// Free-form argv and env values use noNULBytes and are escaped instead.
func noControlChars(kind, value string) error {
	for _, r := range value {
		if r == '\n' || r == '\r' || r == 0 {
			return fmt.Errorf("%s must not contain control characters", kind)
		}
	}
	return nil
}

// noNULBytes rejects a NUL byte, the one byte q8s cannot pass to a container
// at all: an argv string, a systemd unit value and an EnvironmentFile value
// all end at it, and JSON would encode it as a value podman cannot carry.
// Every other character, newlines included, is legal in command, args, env
// values and exec probe commands and is escaped by the renderer, so it
// reaches the container verbatim.
func noNULBytes(kind, value string) error {
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("%s must not contain a NUL byte", kind)
	}
	return nil
}

// ValidateCommandArgsEnv rejects a NUL byte in any free-form exec string of a
// container: command and args elements, literal env values and exec probe
// commands. The API calls it from validatePodSpecShape (through
// internal/server), the same way validatePodProbes reuses ValidateProbes, so
// a Pod, Deployment, Job or CronJob with a NUL is refused with 422 instead of
// being stored and then failing to render. Everything else in these fields is
// passed through to the container verbatim, newlines included.
func ValidateCommandArgsEnv(c corev1.Container) error {
	for _, part := range c.Command {
		if err := noNULBytes("command", part); err != nil {
			return err
		}
	}
	for _, part := range c.Args {
		if err := noNULBytes("args", part); err != nil {
			return err
		}
	}
	for _, env := range c.Env {
		if err := noNULBytes("env "+env.Name, env.Value); err != nil {
			return err
		}
	}
	for _, item := range []struct {
		kind  string
		probe *corev1.Probe
	}{
		{"livenessProbe", c.LivenessProbe},
		{"readinessProbe", c.ReadinessProbe},
		{"startupProbe", c.StartupProbe},
	} {
		if item.probe == nil || item.probe.Exec == nil {
			continue
		}
		for _, part := range item.probe.Exec.Command {
			if err := noNULBytes(item.kind+" command", part); err != nil {
				return err
			}
		}
	}
	return nil
}

// ulimitItemRE matches one item of the q8s.io/ulimits annotation:
// "name=soft" or "name=soft:hard" with a lowercase resource name (memlock,
// nofile, stack, ...) and integer limits, where -1 means unlimited. The
// whole string is anchored and contains no free-form characters, so a value
// with a newline (or a second quadlet directive) can never match.
var ulimitItemRE = regexp.MustCompile(`^[a-z]+=-?[0-9]+(:-?[0-9]+)?$`)

func validateUlimitItem(item string) error {
	if !ulimitItemRE.MatchString(item) {
		return fmt.Errorf("ulimit %q must look like name=soft or name=soft:hard", item)
	}
	return nil
}

// labelKeyRE matches a k8s label key: an optional DNS-subdomain prefix
// ("example.com/") followed by a name segment of alphanumerics, '-', '_' or
// '.'. Loose compared to the full k8s spec (doesn't bound segment lengths),
// but excludes '=', whitespace and control characters — the shapes that
// would corrupt or redefine the "Label=key=value" line it's written into.
var labelKeyRE = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[a-zA-Z0-9]([-a-zA-Z0-9._]*[a-zA-Z0-9])?$`)

func validateLabelPair(key, value string) error {
	if key == "" || len(key) > 253 || !labelKeyRE.MatchString(key) {
		return fmt.Errorf("label key %q is invalid", key)
	}
	if reservedContainerLabel(key) {
		return fmt.Errorf("label key %q is reserved for q8s and podman", key)
	}
	if err := noControlChars("label value", value); err != nil {
		return err
	}
	// Label= is a whitespace-separated key=value list, so a whitespace in a
	// value starts another label item. Quotes and a backslash can escape or
	// terminate the value in the list syntax. The API applies the full
	// Kubernetes label rule, but this is the render-time guard for objects
	// that are already in a store.
	if strings.ContainsAny(value, " \t\n\r\v\f\"'\\") {
		return fmt.Errorf("label value %q contains a character that cannot be rendered safely", value)
	}
	return nil
}

// validateAnnotationKey applies Kubernetes' own annotation-key rule, so q8s
// accepts exactly the keys the API server accepts. Anything the rule rejects
// could corrupt the Annotation= line it is written into (a newline opens a
// new directive, an '=' splits key and value), so it is an error.
func validateAnnotationKey(key string) error {
	if msgs := content.IsLabelKey(key); len(msgs) > 0 {
		return fmt.Errorf("annotation key %q is invalid: %s", key, strings.Join(msgs, "; "))
	}
	return nil
}

// cronFieldRE allows the standard cron field syntax: digits, '*', ranges,
// lists, and steps.
var cronFieldRE = regexp.MustCompile(`^[0-9*/,-]+$`)

// cronFieldBounds holds the min/max value of each of the five cron fields
// (minute, hour, day-of-month, month, day-of-week). Day-of-week allows both
// 0 and 7 for Sunday, as cron does.
var cronFieldBounds = [5][2]int{
	{0, 59}, // minute
	{0, 23}, // hour
	{1, 31}, // day of month
	{1, 12}, // month
	{0, 7},  // day of week (0 and 7 = Sunday)
}

// cronTimeZoneRE restricts a CronJob time zone to the characters IANA zone
// names use. It rules out whitespace, control characters and ".." so a zone
// can never add a directive or a line to the generated timer unit.
var cronTimeZoneRE = regexp.MustCompile(`^[A-Za-z0-9_+\-/]+$`)

// ValidateCronTimeZone checks a CronJob spec.timeZone value. The API calls it
// on every create, update and patch (server-side apply funnels into patch) so
// an invalid zone is rejected with 422 instead of being stored. CronTimer
// calls it again because it also renders objects loaded from disk.
//
// An absent zone means the controller's local zone and is valid. A zone that
// is present but empty, "Local", or not loadable is rejected.
func ValidateCronTimeZone(value string) error {
	if value == "" {
		return fmt.Errorf("timeZone must not be empty")
	}
	if value == "Local" {
		return fmt.Errorf("timeZone %q is invalid: Local is not allowed", value)
	}
	if !cronTimeZoneRE.MatchString(value) {
		return fmt.Errorf("timeZone %q is invalid: must match %s", value, cronTimeZoneRE)
	}
	if _, err := time.LoadLocation(value); err != nil {
		return fmt.Errorf("timeZone %q is invalid: %v", value, err)
	}
	return nil
}

func validateCronSchedule(schedule string) error {
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return fmt.Errorf("schedule %q must have exactly 5 fields", schedule)
	}
	for i, f := range fields {
		if !cronFieldRE.MatchString(f) {
			return fmt.Errorf("schedule %q has an invalid field %q", schedule, f)
		}
		// Reject out-of-range values up front ("99 25 * * *" is not a valid
		// cron schedule) instead of letting them surface later as an opaque
		// systemd timer load error at daemon-reload time — after the
		// CronJob has already been accepted and stored.
		min, max := cronFieldBounds[i][0], cronFieldBounds[i][1]
		if _, err := expandCronField(f, min, max); err != nil {
			return fmt.Errorf("schedule %q: field %d: %v", schedule, i+1, err)
		}
	}
	return nil
}

// expandCronField returns the set of integers a cron field matches, bounded
// by min and max. Supports "*", single values ("5"), ranges ("1-5"), steps
// ("*/2", "3/5" meaning 3,8,13…, "1-15/2"), and comma-separated lists of
// those. Sortedness is not guaranteed, but every value is within [min,max]
// and unique within its list element.
func expandCronField(f string, min, max int) ([]int, error) {
	if f == "" {
		return nil, fmt.Errorf("empty field")
	}
	var out []int
	for _, part := range strings.Split(f, ",") {
		step := 1
		hasStep := false
		if i := strings.IndexByte(part, '/'); i >= 0 {
			s, err := strconv.Atoi(part[i+1:])
			if err != nil || s < 1 {
				return nil, fmt.Errorf("invalid step %q", part)
			}
			step, hasStep = s, true
			part = part[:i]
		}
		lo, hi := min, max
		if part == "*" {
			// full range as-is
		} else if bounds := strings.SplitN(part, "-", 2); len(bounds) == 2 {
			var err error
			if lo, err = strconv.Atoi(bounds[0]); err != nil {
				return nil, fmt.Errorf("invalid range %q", part)
			}
			if hi, err = strconv.Atoi(bounds[1]); err != nil {
				return nil, fmt.Errorf("invalid range %q", part)
			}
		} else {
			v, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("invalid value %q", part)
			}
			lo, hi = v, v
			// A bare value with a step ("3/5") runs from that value to the
			// end of the field's range in cron — not just the one value.
			if hasStep {
				hi = max
			}
		}
		if lo < min || hi > max {
			return nil, fmt.Errorf("value %q outside range %d-%d", part, min, max)
		}
		if lo > hi {
			return nil, fmt.Errorf("descending range %q", part)
		}
		for v := lo; v <= hi; v += step {
			out = append(out, v)
		}
	}
	return out, nil
}

// reservedContainerLabel reports whether a pod label key would collide with
// the labels q8s and podman put on the container itself. Pod labels are
// copied onto the container after q8s's own, and podman keeps the last value
// of a repeated key, so a pod labelled io.kubernetes.pod.name=<other pod>
// would otherwise be identified as that other pod: by status sync and by the
// ServiceAccount credential socket, which issues a credential for the pod the
// container labels name.
func reservedContainerLabel(key string) bool {
	for _, prefix := range []string{"io.kubernetes.", "io.podman.", "io.containers.", "PODMAN_", "q8s.io/"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case "app.kubernetes.io/managed-by", TemplateHashLabel:
		return true
	}
	return false
}
