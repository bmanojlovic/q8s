package quadlet

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// ContainerIdentity is the effective process identity of one container after
// applying the Kubernetes pod-level securityContext inheritance rules.
type ContainerIdentity struct {
	RunAsUser  *int64
	RunAsGroup *int64
	// GroupAdds is fsGroup plus supplementalGroups, sorted and deduplicated.
	GroupAdds []int64
}

// ResolveContainerIdentity computes the effective uid, gid and additional
// groups of one container. Container securityContext fields override the pod
// securityContext fields. supplementalGroupsPolicy Strict is rejected by API
// validation; Merge is Podman's behaviour, so pod-level groups are always
// merged into every container.
func ResolveContainerIdentity(spec *corev1.PodSpec, sc *corev1.SecurityContext) (ContainerIdentity, error) {
	var identity ContainerIdentity
	if spec != nil && spec.SecurityContext != nil {
		identity.RunAsUser = spec.SecurityContext.RunAsUser
		identity.RunAsGroup = spec.SecurityContext.RunAsGroup
		identity.GroupAdds = append(identity.GroupAdds, podGroupAdds(spec.SecurityContext)...)
	}
	if sc != nil {
		if sc.RunAsUser != nil {
			identity.RunAsUser = sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			identity.RunAsGroup = sc.RunAsGroup
		}
	}
	if identity.RunAsUser != nil && *identity.RunAsUser < 0 {
		return ContainerIdentity{}, fmt.Errorf("securityContext.runAsUser: Invalid value: %d: must be greater than or equal to 0", *identity.RunAsUser)
	}
	if identity.RunAsGroup != nil && *identity.RunAsGroup < 0 {
		return ContainerIdentity{}, fmt.Errorf("securityContext.runAsGroup: Invalid value: %d: must be greater than or equal to 0", *identity.RunAsGroup)
	}
	if identity.RunAsGroup != nil && identity.RunAsUser == nil {
		// Quadlet's Group= is the group half of podman --user user:group and
		// is an error without User=. Kubernetes allows runAsGroup alone; API
		// validation rejects it with 422 (a named q8s deviation). An object
		// stored before that validation existed keeps rendering as it did,
		// without Group=, instead of failing its unit after an upgrade.
		identity.RunAsGroup = nil
	}
	for _, gid := range identity.GroupAdds {
		if gid < 0 {
			return ContainerIdentity{}, fmt.Errorf("securityContext.fsGroup/supplementalGroups: Invalid value: %d: must be greater than or equal to 0", gid)
		}
	}
	sort.Slice(identity.GroupAdds, func(i, j int) bool { return identity.GroupAdds[i] < identity.GroupAdds[j] })
	return identity, nil
}

func podGroupAdds(sc *corev1.PodSecurityContext) []int64 {
	if sc == nil {
		return nil
	}
	seen := make(map[int64]bool)
	out := make([]int64, 0, len(sc.SupplementalGroups)+1)
	add := func(gid int64) {
		if seen[gid] {
			return
		}
		seen[gid] = true
		out = append(out, gid)
	}
	if sc.FSGroup != nil {
		add(*sc.FSGroup)
	}
	for _, gid := range sc.SupplementalGroups {
		add(gid)
	}
	return out
}

// writeContainerSecurityIdentity emits User=, Group= and GroupAdd= lines for
// one container. Every container rendering path (standalone, pod member, init,
// native sidecar, Job and CronJob) calls this helper.
func writeContainerSecurityIdentity(b *strings.Builder, spec corev1.PodSpec, sc *corev1.SecurityContext) error {
	identity, err := ResolveContainerIdentity(&spec, sc)
	if err != nil {
		return err
	}
	if identity.RunAsUser != nil {
		fmt.Fprintf(b, "User=%d\n", *identity.RunAsUser)
	}
	if identity.RunAsGroup != nil {
		fmt.Fprintf(b, "Group=%d\n", *identity.RunAsGroup)
	}
	for _, gid := range identity.GroupAdds {
		fmt.Fprintf(b, "GroupAdd=%d\n", gid)
	}
	return nil
}
