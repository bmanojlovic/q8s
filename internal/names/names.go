// Package names defines the host-side names q8s derives from Kubernetes
// object identities.
//
// The legacy format joins a namespace and an object name with "-". That is
// ambiguous because both parts may contain "-", so team/prod-db and
// team-prod/db both become team-prod-db. The new format joins them with "_",
// which cannot occur in a valid RFC 1123 namespace or object name.
//
// The package is deliberately pure: it performs no I/O, imports only the
// standard library, and stays below internal/cronruns and internal/quadlet so
// those packages can call it without an import cycle. Callers are responsible
// for validating namespace and object names before using a generated name.
package names

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Kind identifies one family of generated host names. A kind selects both the
// shape of the name and where a fixed segment belongs (for example the "__job"
// suffix of a Job or the "-pod.service" suffix Quadlet derives from a .pod
// file).
type Kind string

const (
	// Pod families. KindPod is the single-container container name and the
	// multi-container Podman pod name. KindPodContainer is one member of a
	// multi-container pod. The other kinds are the files and units Quadlet
	// derives from those bases.
	KindPod                 Kind = "pod"
	KindPodContainer        Kind = "pod-container"
	KindPodFile             Kind = "pod-file"
	KindPodService          Kind = "pod-service"
	KindPodContainerFile    Kind = "pod-container-file"
	KindPodContainerService Kind = "pod-container-service"
	KindPodUnit             Kind = "pod-unit"

	// KindPodEphemeralContainer is the Podman container name of one ephemeral
	// container (kubectl debug) of a Pod. The fixed "__debug_" segment cannot
	// occur in a Kubernetes container name, so it can never equal a pod
	// container (KindPodContainer) or a Podman pod member.
	KindPodEphemeralContainer Kind = "pod-ephemeral-container"

	// Job and CronJob families. The base already carries the fixed "__job" or
	// "__cron" segment; the file and unit kinds append only their extension.
	KindJob        Kind = "job"
	KindJobFile    Kind = "job-file"
	KindJobService Kind = "job-service"

	KindCronJob        Kind = "cronjob"
	KindCronJobFile    Kind = "cronjob-file"
	KindCronJobService Kind = "cronjob-service"
	KindCronJobTimer   Kind = "cronjob-timer"

	// Job and CronJob init-container pods. A Job or CronJob with init
	// containers runs as a Podman pod whose base carries a fixed "__jobpod" or
	// "__cronpod" segment, so it can never collide with the host name of a Pod
	// or Deployment instance (whose names cannot contain "_"). The app
	// container keeps the KindJob/KindCronJob names above.
	KindJobPod                 Kind = "job-pod"
	KindJobPodFile             Kind = "job-pod-file"
	KindJobPodUnit             Kind = "job-pod-unit"
	KindJobPodContainer        Kind = "job-pod-container"
	KindJobPodContainerFile    Kind = "job-pod-container-file"
	KindJobPodContainerService Kind = "job-pod-container-service"

	KindCronJobPod                 Kind = "cronjob-pod"
	KindCronJobPodFile             Kind = "cronjob-pod-file"
	KindCronJobPodUnit             Kind = "cronjob-pod-unit"
	KindCronJobPodContainer        Kind = "cronjob-pod-container"
	KindCronJobPodContainerFile    Kind = "cronjob-pod-container-file"
	KindCronJobPodContainerService Kind = "cronjob-pod-container-service"

	// Secret-derived EnvironmentFile basenames. The file lives below a
	// per-namespace _env directory, so the Pod env name carries no namespace.
	KindEnvPod     Kind = "env-pod"
	KindEnvJob     Kind = "env-job"
	KindEnvCronJob Kind = "env-cronjob"

	// PVC names. The volume and the .volume file share the same base.
	KindPVCVolume    Kind = "pvc-volume"
	KindPVCVolumeUID Kind = "pvc-volume-uid"
	KindPVCFile      Kind = "pvc-file"

	// Deployment replica names. The API Pod name stays <deployment>-<index>;
	// only the host prefix gains the namespace separator.
	KindDeploymentPod         Kind = "deployment-pod"
	KindDeploymentHost        Kind = "deployment-host"
	KindDeploymentVolumeOwner Kind = "deployment-volume-owner"

	// Socket activation units.
	KindSocketFile    Kind = "socket-file"
	KindSocketService Kind = "socket-service"

	// Traefik file provider documents and object keys.
	KindIngressFile         Kind = "ingress-file"
	KindMiddlewareFile      Kind = "middleware-file"
	KindTLSOptionFile       Kind = "tlsoption-file"
	KindIngressRouteTCPFile Kind = "ingressroutetcp-file"
	KindIngressRoute        Kind = "ingress-route"
	KindIngressRouteTCP     Kind = "ingressroutetcp-route"
	KindMiddlewareKey       Kind = "middleware-key"
	KindTLSOptionKey        Kind = "tlsoption-key"

	// Families the design deliberately leaves unchanged.
	KindNetwork        Kind = "network"
	KindEmptyDirVolume Kind = "emptydir-volume"
)

const (
	// MaxBaseLen is the byte budget for a generated name before its file or
	// unit extension is appended. It leaves room for ".container", ".service",
	// ".socket", ".timer", ".volume", ".network", ".pod", "-pod.service" and
	// the q8s- network prefix inside the 255-byte systemd and NAME_MAX limit.
	MaxBaseLen = 240

	// maxFirstComponent is the part of the first component (the namespace, or
	// the workload name for an env file) that survives truncation. Keeping it
	// whole in practice lets operators still recognize the namespace.
	maxFirstComponent = 63

	// hashHexLen is the number of SHA-256 hexadecimal characters appended on
	// overflow. 64 bits is far beyond the collision probability this naming
	// scheme needs and keeps the name short.
	hashHexLen = 16
)

// CompactSpec describes the fixed pieces around the components Compact joins.
// Family is the hash domain: artifacts that must share one truncated base,
// such as a Pod container, its .container file and its .service unit, use the
// same Family. Prefix and Suffix include their own separator. Ext is appended
// after the 240-byte base and is therefore outside the cap.
type CompactSpec struct {
	Family Kind
	Prefix string
	Suffix string
	Ext    string
}

// Compact joins parts with "_" and caps the result at MaxBaseLen bytes. When
// the plain join fits it is returned unchanged. Otherwise it keeps the first
// component up to 63 bytes, keeps the fixed prefix and suffix, truncates the
// remaining components, and appends "_" plus 16 hexadecimal characters of
// SHA-256 over the untruncated tuple. The hash makes two different tuples
// collide only if SHA-256 collides.
//
// The extension in spec.Ext is appended after truncation. Every generated
// name therefore stays inside the 255-byte filename and systemd unit limit
// even with the longest extension q8s writes.
func Compact(spec CompactSpec, parts ...string) string {
	if len(parts) == 0 {
		panic("names: Compact needs at least one part")
	}
	base := spec.Prefix + strings.Join(parts, "_") + spec.Suffix
	if len(base) <= MaxBaseLen {
		return base + spec.Ext
	}
	return compactBase(spec, parts) + spec.Ext
}

// compactBase implements the truncating half of Compact. It never returns a
// string longer than MaxBaseLen.
func compactBase(spec CompactSpec, parts []string) string {
	first := parts[0]
	if len(first) > maxFirstComponent {
		first = first[:maxFirstComponent]
	}
	// For an env file the first component is the workload name rather than a
	// namespace, so a truncated trailing separator belongs to the name.
	if len(parts) == 1 {
		first = strings.TrimRight(first, "-_")
	}
	middle := strings.Join(parts[1:], "_")

	// Hash the full untruncated tuple, including the fixed suffix. The
	// family domain keeps derived artifacts on the same hash while keeping
	// unrelated families from sharing a truncated base. Prefix and extension
	// are left out because several artifacts in one family differ only there.
	seed := string(spec.Family) + "\x00" + strings.Join(parts, "_") + "\x00" + spec.Suffix
	sum := sha256.Sum256([]byte(seed))
	hash := "__" + hex.EncodeToString(sum[:])[:hashHexLen]

	// A separator is needed between the first component and the retained
	// middle. The suffix already carries its own separator when present.
	overhead := len(spec.Prefix) + len(first) + len(spec.Suffix) + len(hash)
	if middle != "" {
		overhead++
	}
	room := MaxBaseLen - overhead
	if room < 0 {
		room = 0
	}
	if len(middle) > room {
		middle = middle[:room]
	}
	// A truncated component can end on a separator. Removing it keeps the
	// hash segment visually separate from the name.
	middle = strings.TrimRight(middle, "-_")

	var b strings.Builder
	b.Grow(MaxBaseLen)
	b.WriteString(spec.Prefix)
	b.WriteString(first)
	if middle != "" {
		b.WriteString("_")
		b.WriteString(middle)
	}
	b.WriteString(spec.Suffix)
	b.WriteString(hash)
	return b.String()
}

// nameLayout is the format-independent shape of one kind. The legacy and new
// variants differ only in their separators and in the separator that belongs
// to a fixed segment such as "__job" or "-pod".
type nameLayout struct {
	prefixNew    string
	prefixLegacy string

	separatorNew    string
	separatorLegacy string

	parts []string

	suffixNew    string
	suffixLegacy string

	extension string

	// hashFamily groups artifacts that must share one truncated base.
	hashFamily Kind

	// compact is false for families the design keeps byte-identical.
	compact bool
}

// render builds the name without the overflow fallback. LegacyHost uses it
// directly; Host uses it only for the unchanged families.
func (l nameLayout) render(newFormat bool) string {
	prefix, separator, suffix := l.prefixLegacy, l.separatorLegacy, l.suffixLegacy
	if newFormat {
		prefix, separator, suffix = l.prefixNew, l.separatorNew, l.suffixNew
	}
	return prefix + strings.Join(l.parts, separator) + suffix + l.extension
}

// Host returns the new-format generated name for kind. extra carries the
// variable components of the kind: the container name for KindPodContainer,
// KindPodContainerFile and KindPodContainerService (an empty or missing value
// selects the single-container shape), the socket entry for KindSocketFile, the Deployment
// replica index for KindDeploymentHost and KindDeploymentPod, the volume name
// for KindEmptyDirVolume, and the router index for KindIngressRoute and
// KindIngressRouteTCP.
//
// Names longer than MaxBaseLen are truncated with Compact. The families the
// design leaves unchanged (the namespace network, emptyDir volumes, the
// Middleware object key and the Deployment API Pod name) are returned exactly
// as today.
func Host(kind Kind, namespace, name string, extra ...string) string {
	l, ok := layoutFor(kind, namespace, name, extra)
	if !ok {
		panic("names: Host: invalid arguments for kind " + string(kind))
	}
	if !l.compact {
		return l.render(false)
	}
	return Compact(CompactSpec{
		Family: l.hashFamily,
		Prefix: l.prefixNew,
		Suffix: l.suffixNew,
		Ext:    l.extension,
	}, l.parts...)
}

// LegacyHost returns the name q8s generates today for kind. It is byte-for-byte
// compatible with the existing helpers and is intentionally not truncated:
// PR 2 can diff every call site against it before switching that call site to
// Host.
func LegacyHost(kind Kind, namespace, name string, extra ...string) string {
	l, ok := layoutFor(kind, namespace, name, extra)
	if !ok {
		panic("names: LegacyHost: invalid arguments for kind " + string(kind))
	}
	return l.render(false)
}

// containerComponent returns the container name extra of a Job or CronJob
// init-container pod kind. These kinds always carry the container name, so a
// missing extra panics like the other required extras.
func containerComponent(extra []string) string {
	if len(extra) == 0 || extra[0] == "" {
		panic("names: container kind needs a container name")
	}
	return extra[0]
}

// layoutFor maps a kind and its inputs to the two separators and the fixed
// pieces. Returning false means the caller omitted a required extra component.
func layoutFor(kind Kind, namespace, name string, extra []string) (nameLayout, bool) {
	get := func(i int) (string, bool) {
		if i < len(extra) {
			return extra[i], true
		}
		return "", false
	}

	// dashDash is a family whose names still use "-" for both formats.
	dashDash := func(parts []string) nameLayout {
		return nameLayout{
			separatorNew:    "-",
			separatorLegacy: "-",
			parts:           parts,
			hashFamily:      kind,
		}
	}

	switch kind {
	case KindPod:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			hashFamily:      KindPod,
			compact:         true,
		}, true

	case KindPodContainer:
		parts := []string{namespace, name}
		// An empty container selects the single-container shape, matching
		// the historical podContainerName helper. It must share the Pod hash
		// family so a truncated container name still equals its .container
		// and .service base.
		hashFamily := KindPod
		if container, ok := get(0); ok && container != "" {
			parts = append(parts, container)
			hashFamily = KindPodContainer
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           parts,
			hashFamily:      hashFamily,
			compact:         true,
		}, true

	case KindPodFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".pod",
			hashFamily:      KindPod,
			compact:         true,
		}, true

	case KindPodService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".service",
			hashFamily:      KindPod,
			compact:         true,
		}, true

	case KindPodEphemeralContainer:
		// <ns>_<pod>__debug_<container>. The container name is part of the
		// second component so the fixed "__debug_" segment stays between the
		// pod name and the debug container name. Both names are RFC 1123
		// labels, so neither can contain "_" and the "__" segment can never
		// collide with KindPod or KindPodContainer output.
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "_",
			parts:           []string{namespace, name + "__debug_" + containerComponent(extra)},
			hashFamily:      KindPodEphemeralContainer,
			compact:         true,
		}, true

	case KindPodUnit:
		// Quadlet derives <base>-pod.service from <base>.pod. The suffix is
		// structural and stays a hyphen in both formats, so it belongs to the
		// extension rather than to the truncatable base.
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       "-pod.service",
			hashFamily:      KindPod,
			compact:         true,
		}, true

	case KindPodContainerFile:
		parts := []string{namespace, name}
		hashFamily := KindPod
		if container, ok := get(0); ok && container != "" {
			parts = append(parts, container)
			hashFamily = KindPodContainer
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           parts,
			extension:       ".container",
			hashFamily:      hashFamily,
			compact:         true,
		}, true

	case KindPodContainerService:
		parts := []string{namespace, name}
		hashFamily := KindPod
		if container, ok := get(0); ok && container != "" {
			parts = append(parts, container)
			hashFamily = KindPodContainer
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           parts,
			extension:       ".service",
			hashFamily:      hashFamily,
			compact:         true,
		}, true

	case KindJob:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__job",
			suffixLegacy:    "-job",
			hashFamily:      KindJob,
			compact:         true,
		}, true

	case KindJobFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__job",
			suffixLegacy:    "-job",
			extension:       ".container",
			hashFamily:      KindJob,
			compact:         true,
		}, true

	case KindJobService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__job",
			suffixLegacy:    "-job",
			extension:       ".service",
			hashFamily:      KindJob,
			compact:         true,
		}, true

	case KindCronJob:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cron",
			suffixLegacy:    "-cron",
			hashFamily:      KindCronJob,
			compact:         true,
		}, true

	case KindCronJobFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cron",
			suffixLegacy:    "-cron",
			extension:       ".container",
			hashFamily:      KindCronJob,
			compact:         true,
		}, true

	case KindCronJobService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cron",
			suffixLegacy:    "-cron",
			extension:       ".service",
			hashFamily:      KindCronJob,
			compact:         true,
		}, true

	case KindCronJobTimer:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cron",
			suffixLegacy:    "-cron",
			extension:       ".timer",
			hashFamily:      KindCronJob,
			compact:         true,
		}, true

	case KindJobPod:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__jobpod",
			suffixLegacy:    "-jobpod",
			hashFamily:      KindJobPod,
			compact:         true,
		}, true

	case KindJobPodFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__jobpod",
			suffixLegacy:    "-jobpod",
			extension:       ".pod",
			hashFamily:      KindJobPod,
			compact:         true,
		}, true

	case KindJobPodUnit:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__jobpod",
			suffixLegacy:    "-jobpod",
			extension:       "-pod.service",
			hashFamily:      KindJobPod,
			compact:         true,
		}, true

	case KindJobPodContainer:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__jobpod", containerComponent(extra)},
			hashFamily:      KindJobPodContainer,
			compact:         true,
		}, true

	case KindJobPodContainerFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__jobpod", containerComponent(extra)},
			extension:       ".container",
			hashFamily:      KindJobPodContainer,
			compact:         true,
		}, true

	case KindJobPodContainerService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__jobpod", containerComponent(extra)},
			extension:       ".service",
			hashFamily:      KindJobPodContainer,
			compact:         true,
		}, true

	case KindCronJobPod:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cronpod",
			suffixLegacy:    "-cronpod",
			hashFamily:      KindCronJobPod,
			compact:         true,
		}, true

	case KindCronJobPodFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cronpod",
			suffixLegacy:    "-cronpod",
			extension:       ".pod",
			hashFamily:      KindCronJobPod,
			compact:         true,
		}, true

	case KindCronJobPodUnit:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			suffixNew:       "__cronpod",
			suffixLegacy:    "-cronpod",
			extension:       "-pod.service",
			hashFamily:      KindCronJobPod,
			compact:         true,
		}, true

	case KindCronJobPodContainer:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__cronpod", containerComponent(extra)},
			hashFamily:      KindCronJobPodContainer,
			compact:         true,
		}, true

	case KindCronJobPodContainerFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__cronpod", containerComponent(extra)},
			extension:       ".container",
			hashFamily:      KindCronJobPodContainer,
			compact:         true,
		}, true

	case KindCronJobPodContainerService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "__cronpod", containerComponent(extra)},
			extension:       ".service",
			hashFamily:      KindCronJobPodContainer,
			compact:         true,
		}, true

	case KindEnvPod:
		// The namespace is a directory component, so only the basename is
		// generated. It stays <pod>.env, but a long Pod name is still capped
		// because the result is a filename.
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{name},
			extension:       ".env",
			hashFamily:      KindEnvPod,
			compact:         true,
		}, true

	case KindEnvJob:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{name},
			suffixNew:       "__job",
			suffixLegacy:    "-job",
			extension:       ".env",
			hashFamily:      KindEnvJob,
			compact:         true,
		}, true

	case KindEnvCronJob:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{name},
			suffixNew:       "__cron",
			suffixLegacy:    "-cron",
			extension:       ".env",
			hashFamily:      KindEnvCronJob,
			compact:         true,
		}, true

	case KindPVCVolume:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			hashFamily:      KindPVCVolume,
			compact:         true,
		}, true

	case KindPVCVolumeUID:
		uid, ok := get(0)
		if !ok || uid == "" {
			return nameLayout{}, false
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "_",
			parts:           []string{namespace, name, shortUID(uid)},
			hashFamily:      KindPVCVolume,
			compact:         true,
		}, true

	case KindPVCFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".volume",
			hashFamily:      KindPVCVolume,
			compact:         true,
		}, true

	case KindDeploymentPod:
		index, ok := get(0)
		if !ok || index == "" {
			return nameLayout{}, false
		}
		// The API Pod name is user visible and stays <deployment>-<index>.
		l := dashDash([]string{name + "-" + index})
		l.hashFamily = KindDeploymentPod
		return l, true

	case KindDeploymentHost:
		index, ok := get(0)
		if !ok || index == "" {
			return nameLayout{}, false
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name + "-" + index},
			// The API Pod name is <deployment>-<index>, so the host prefix
			// is exactly the Pod family for that materialized name. Sharing
			// the family keeps a truncated instance name identical to the
			// Pod host name.
			hashFamily: KindPod,
			compact:    true,
		}, true

	case KindDeploymentVolumeOwner:
		index, ok := get(0)
		if !ok || index == "" {
			return nameLayout{}, false
		}
		// The emptyDir owner already uses "_" and is unchanged.
		l := dashDash([]string{name + "_" + index})
		l.separatorNew = "_"
		l.separatorLegacy = "_"
		l.hashFamily = KindDeploymentVolumeOwner
		return l, true

	case KindSocketFile:
		entry, ok := get(0)
		if !ok || entry == "" {
			return nameLayout{}, false
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name, entry},
			extension:       ".socket",
			hashFamily:      KindSocketFile,
			compact:         true,
		}, true

	case KindSocketService:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".service",
			hashFamily:      KindSocketService,
			compact:         true,
		}, true

	case KindIngressFile:
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".yaml",
			hashFamily:      KindIngressFile,
			compact:         true,
		}, true

	case KindMiddlewareFile:
		return nameLayout{
			prefixNew:       "middleware_",
			prefixLegacy:    "middleware-",
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".yaml",
			hashFamily:      KindMiddlewareFile,
			compact:         true,
		}, true

	case KindTLSOptionFile:
		return nameLayout{
			prefixNew:       "tlsoption_",
			prefixLegacy:    "tlsoption-",
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".yaml",
			hashFamily:      KindTLSOptionFile,
			compact:         true,
		}, true

	case KindIngressRouteTCPFile:
		return nameLayout{
			prefixNew:       "tcp_",
			prefixLegacy:    "tcp-",
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name},
			extension:       ".yaml",
			hashFamily:      KindIngressRouteTCPFile,
			compact:         true,
		}, true

	case KindIngressRoute, KindIngressRouteTCP:
		index, ok := get(0)
		if !ok || index == "" {
			return nameLayout{}, false
		}
		return nameLayout{
			separatorNew:    "_",
			separatorLegacy: "-",
			parts:           []string{namespace, name, index},
			hashFamily:      kind,
			compact:         true,
		}, true

	case KindMiddlewareKey, KindTLSOptionKey:
		// Users write <ns>-<name>@kubernetescrd in their Ingresses. The key
		// stays unchanged for manifest compatibility.
		return dashDash([]string{namespace, name}), true

	case KindNetwork:
		l := dashDash([]string{namespace})
		l.prefixNew = "q8s-"
		l.prefixLegacy = "q8s-"
		l.hashFamily = KindNetwork
		return l, true

	case KindEmptyDirVolume:
		volume, ok := get(0)
		if !ok || volume == "" {
			return nameLayout{}, false
		}
		return nameLayout{
			prefixNew:       "q8s_",
			prefixLegacy:    "q8s_",
			separatorNew:    "_",
			separatorLegacy: "_",
			parts:           []string{namespace, name, volume},
			hashFamily:      KindEmptyDirVolume,
			compact:         false,
		}, true
	}
	return nameLayout{}, false
}

// shortUID returns the first 8 hexadecimal characters of a UID without its
// dashes. Kubernetes UIDs are UUIDs, so this drops the 4 dashes and keeps the
// first 8 characters of the remaining 32 hexadecimal digits.
func shortUID(uid string) string {
	compact := strings.ReplaceAll(uid, "-", "")
	if len(compact) > 8 {
		compact = compact[:8]
	}
	return compact
}

// PVCVolumeNameWithUID returns the new PVC volume name, which includes the
// first 8 hexadecimal characters of the claim UID. The extra underscore
// separates the UID from the claim name, so this form can never equal the
// plain <namespace>_<claim> name of another claim.
func PVCVolumeNameWithUID(namespace, name, uid string) string {
	return Host(KindPVCVolumeUID, namespace, name, uid)
}

// IsEmptyDirVolumeName reports whether name has the q8s emptyDir volume shape
// q8s_<namespace>_<owner>_<volume>. EmptyDir owners may themselves contain an
// underscore for a Deployment replica, so three or more underscores mark the
// name as an emptyDir name.
func IsEmptyDirVolumeName(name string) bool {
	return strings.HasPrefix(name, "q8s_") && strings.Count(name, "_") >= 3
}

// isPVCNameComponent reports whether value has the shape of a Kubernetes
// object name component used in a generated PVC volume name. It rejects empty
// strings, extra underscores and path-like values.
func isPVCNameComponent(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
		default:
			return false
		}
	}
	return value[0] != '-' && value[0] != '.' && value[len(value)-1] != '-' && value[len(value)-1] != '.'
}

func isUID8(value string) bool {
	if len(value) != 8 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// StaticPVCVolumeNameAllowed reports whether volumeName is allowed for a
// static binding to claimName in namespace when the volume has no
// q8s.io/claim-namespace label. It accepts the legacy <ns>-<claim> name of
// this claim, and any same-namespace name <ns>_<something> with at most two
// underscores in total. Names starting with q8s_ are reserved for emptyDir
// volumes unless the namespace itself is q8s, where only
// q8s_<claim>[/<uid8>] is accepted.
func StaticPVCVolumeNameAllowed(namespace, claimName, volumeName string) bool {
	if volumeName == "" {
		return false
	}
	if volumeName == LegacyHost(KindPVCVolume, namespace, claimName) {
		return true
	}
	if strings.HasPrefix(volumeName, "q8s_") {
		if namespace != "q8s" {
			return false
		}
		plain := Host(KindPVCVolume, namespace, claimName)
		if volumeName == plain {
			return true
		}
		prefix := plain + "_"
		if strings.HasPrefix(volumeName, prefix) && isUID8(strings.TrimPrefix(volumeName, prefix)) {
			return true
		}
		return false
	}
	if strings.Count(volumeName, "_") > 2 {
		return false
	}
	parts := strings.Split(volumeName, "_")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != namespace {
		return false
	}
	for _, part := range parts[1:] {
		if !isPVCNameComponent(part) {
			return false
		}
	}
	return true
}

// IsNewFormatPVCVolumeName reports whether volumeName is a new-format PVC
// volume name for this claim: either the plain <ns>_<claim> form or the
// UID form <ns>_<claim>_<uid8>.
func IsNewFormatPVCVolumeName(namespace, name, volumeName string) bool {
	if volumeName == Host(KindPVCVolume, namespace, name) {
		return true
	}
	prefix := Host(KindPVCVolume, namespace, name) + "_"
	return strings.HasPrefix(volumeName, prefix) && isUID8(strings.TrimPrefix(volumeName, prefix))
}

// ParsePVCVolumeName parses an unlabeled PVC volume name into its namespace
// and claim name. Only the unambiguous underscore forms are accepted:
// <ns>_<claim>, <ns>_<claim>_<uid8>, and the q8s namespace's
// q8s_<claim>[/<uid8>]. Legacy hyphen names are not parsed because a hyphen
// can occur in both the namespace and the claim name.
func ParsePVCVolumeName(volumeName string) (namespace, claimName string, ok bool) {
	if IsEmptyDirVolumeName(volumeName) {
		return "", "", false
	}
	if strings.HasPrefix(volumeName, "q8s_") {
		parts := strings.Split(volumeName, "_")
		if len(parts) != 2 && len(parts) != 3 {
			return "", "", false
		}
		if !isPVCNameComponent(parts[1]) || (len(parts) == 3 && !isUID8(parts[2])) {
			return "", "", false
		}
		return "q8s", parts[1], true
	}
	parts := strings.Split(volumeName, "_")
	if len(parts) != 2 && len(parts) != 3 {
		return "", "", false
	}
	if !isPVCNameComponent(parts[0]) || !isPVCNameComponent(parts[1]) {
		return "", "", false
	}
	if len(parts) == 3 && !isPVCNameComponent(parts[2]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// EffectivePVCVolumeName returns the Podman volume name a PVC must keep.
//
// persisted is the claim's spec.volumeName. That field is the only generated
// name q8s stores, so it is the authority: a claim with the old <ns>-<claim>
// value keeps that volume forever, and a claim with a new-format value keeps
// that value too. An unbound claim with no value is legacy only when an old
// <ns>-<claim>.volume file already exists on the host; otherwise it is new.
func EffectivePVCVolumeName(namespace, name, persistedVolumeName string, legacyFileExists bool) string {
	return effectivePVCName(namespace, name, "", persistedVolumeName, legacyFileExists)
}

// EffectivePVCVolumeNameWithUID is EffectivePVCVolumeName with the claim UID
// needed to derive the UID form of a new, unbound claim.
func EffectivePVCVolumeNameWithUID(namespace, name, uid, persistedVolumeName string, legacyFileExists bool) string {
	return effectivePVCName(namespace, name, uid, persistedVolumeName, legacyFileExists)
}

// EffectivePVCFileBase returns the basename of the .volume file for a claim.
// The base matches the effective Podman volume name, so the file's
// VolumeName= directive and its filename can never disagree.
func EffectivePVCFileBase(namespace, name, persistedVolumeName string, legacyFileExists bool) string {
	return EffectivePVCVolumeName(namespace, name, persistedVolumeName, legacyFileExists)
}

// EffectivePVCFileBaseWithUID is EffectivePVCFileBase with the claim UID.
func EffectivePVCFileBaseWithUID(namespace, name, uid, persistedVolumeName string, legacyFileExists bool) string {
	return EffectivePVCVolumeNameWithUID(namespace, name, uid, persistedVolumeName, legacyFileExists)
}

func effectivePVCName(namespace, name, uid, persistedVolumeName string, legacyFileExists bool) string {
	// spec.volumeName is stored with the claim and a client can PATCH or PUT
	// it. Only names this claim can own are honoured: its legacy name, its
	// plain new name, its UID form, and a name accepted by the static
	// binding rules. Anything else (for example another namespace's volume
	// or an emptyDir name) is ignored, so a claim can never point at, or
	// overwrite the .volume file of, a volume it does not own.
	legacy := LegacyHost(KindPVCVolume, namespace, name)
	current := Host(KindPVCVolume, namespace, name)
	uidForm := ""
	if uid != "" {
		uidForm = PVCVolumeNameWithUID(namespace, name, uid)
	}
	if persistedVolumeName != "" {
		if persistedVolumeName == legacy || persistedVolumeName == current || persistedVolumeName == uidForm {
			return persistedVolumeName
		}
		if strings.HasPrefix(persistedVolumeName, current+"_") &&
			isUID8(strings.TrimPrefix(persistedVolumeName, current+"_")) {
			return persistedVolumeName
		}
		if StaticPVCVolumeNameAllowed(namespace, name, persistedVolumeName) {
			return persistedVolumeName
		}
	}
	if legacyFileExists {
		return legacy
	}
	if uidForm != "" {
		return uidForm
	}
	return current
}
