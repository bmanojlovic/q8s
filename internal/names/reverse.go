package names

import (
	"strings"
)

// UnitRef identifies the Kubernetes object a generated container service unit
// belongs to. Object is KindPod, KindJob or KindCronJob. Container is set for a
// member unit of a Podman pod and empty for the single-container shapes.
type UnitRef struct {
	Object    Kind
	Namespace string
	Name      string
	Container string
}

// ReverseUnit maps a generated container .service unit name back to the stored
// object it runs. It handles every container service kind q8s renders: the
// single-container Pod service, a Pod container service, the single-container
// Job and CronJob services, and the Job and CronJob pod-container services.
//
// A unit name is accepted only when rendering the parsed identity reproduces it
// exactly, so a name from an unrelated family or a hand-written unit is
// refused. The .pod units themselves, timer units and the socket services are
// not container units and are refused as well.
func ReverseUnit(unit string) (UnitRef, bool) {
	if !strings.HasSuffix(unit, ".service") || strings.ContainsAny(unit, "/\x00\n\r") {
		return UnitRef{}, false
	}
	base := strings.TrimSuffix(unit, ".service")
	if base == "" || strings.HasSuffix(base, "-pod") {
		return UnitRef{}, false
	}

	// A Job or CronJob pod member: <ns>_<name>__jobpod_<container>. The fixed
	// "__jobpod"/"__cronpod" segment cannot occur in a Kubernetes name.
	for _, member := range []struct {
		marker Kind
		object Kind
		value  string
	}{
		{KindJobPodContainerService, KindJob, "__jobpod"},
		{KindCronJobPodContainerService, KindCronJob, "__cronpod"},
	} {
		index := strings.LastIndex(base, member.value)
		if index < 0 {
			continue
		}
		left, rest := base[:index], base[index+len(member.value):]
		if !strings.HasPrefix(rest, "_") || len(rest) == 1 {
			continue
		}
		namespace, name, ok := splitUnitNamespace(left)
		if !ok || !validUnitPart(name) || !validUnitPart(rest[1:]) {
			continue
		}
		ref := UnitRef{
			Object:    member.object,
			Namespace: namespace,
			Name:      name,
			Container: rest[1:],
		}
		if Host(member.marker, namespace, name, ref.Container) == unit {
			return ref, true
		}
	}

	// The single-container Job and CronJob services end in their fixed suffix.
	for _, single := range []struct {
		kind   Kind
		object Kind
		suffix string
	}{
		{KindJobService, KindJob, "__job"},
		{KindCronJobService, KindCronJob, "__cron"},
	} {
		if !strings.HasSuffix(base, single.suffix) {
			continue
		}
		namespace, name, ok := splitUnitNamespace(strings.TrimSuffix(base, single.suffix))
		if !ok || !validUnitPart(name) {
			continue
		}
		if Host(single.kind, namespace, name) == unit {
			return UnitRef{Object: single.object, Namespace: namespace, Name: name}, true
		}
	}

	// A Pod service: either the single-container <ns>_<pod>.service or a pod
	// member <ns>_<pod>_<container>.service. Kubernetes names cannot contain
	// "_", so the first separator is the namespace and the next one starts the
	// container component.
	namespace, rest, ok := splitUnitNamespace(base)
	if !ok {
		return UnitRef{}, false
	}
	if validUnitPart(rest) && Host(KindPodService, namespace, rest) == unit {
		return UnitRef{Object: KindPod, Namespace: namespace, Name: rest}, true
	}
	if index := strings.IndexByte(rest, '_'); index > 0 && index < len(rest)-1 {
		name, container := rest[:index], rest[index+1:]
		if validUnitPart(name) && validUnitPart(container) && Host(KindPodContainerService, namespace, name, container) == unit {
			return UnitRef{Object: KindPod, Namespace: namespace, Name: name, Container: container}, true
		}
	}
	return UnitRef{}, false
}

// splitUnitNamespace splits a generated base at its first namespace separator.
func splitUnitNamespace(base string) (string, string, bool) {
	index := strings.IndexByte(base, '_')
	if index <= 0 || index == len(base)-1 {
		return "", "", false
	}
	namespace, rest := base[:index], base[index+1:]
	if !validUnitPart(namespace) {
		return "", "", false
	}
	return namespace, rest, true
}

// validUnitPart reports whether a component of a generated unit name has the
// shape of a Kubernetes object or container name. Generated names join
// components with "_", so an underscore inside a component means the name was
// not produced by q8s for that shape.
func validUnitPart(value string) bool {
	if value == "" || strings.HasPrefix(value, "-") || strings.HasSuffix(value, "-") ||
		strings.HasPrefix(value, ".") || strings.HasSuffix(value, ".") {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}
