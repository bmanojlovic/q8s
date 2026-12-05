package server

import (
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"q8s/internal/quadlet"
)

const (
	hostNetworkAPIGroup = "q8s.io"
	hostNetworkResource = "hostnetworks"
	hostNetworkVerb     = "use"
	// hostNetworkPermission is the RBAC permission that may allow a
	// non-administrator to configure a hostNetwork-only workload. It is
	// spelled the way kubectl auth can-i and the 403 message spell it.
	hostNetworkPermission = hostNetworkVerb + " " + hostNetworkResource + "." + hostNetworkAPIGroup
)

// pvcStorageClass returns the effective storage class for a PVC, defaulting
// to standard when the field is nil or empty. It mirrors the generator's
// resolution so the same PVC is classified the same way on both sides.
func pvcStorageClass(pvc *corev1.PersistentVolumeClaim) string {
	if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
		return *pvc.Spec.StorageClassName
	}
	return quadlet.StorageClassStandard
}

// pvcHostAccessReasons lists the fields that make a PVC a host path mount.
// The generator only bind-mounts a host directory when the resolved storage
// class is hostpath; the q8s.io/host-path annotation alone, on a PVC of any
// other class, has no effect and is therefore not host access.
func pvcHostAccessReasons(pvc *corev1.PersistentVolumeClaim) []string {
	if pvc == nil || pvcStorageClass(pvc) != quadlet.StorageClassHostPath {
		return nil
	}
	reasons := []string{fmt.Sprintf("spec.storageClassName %q", quadlet.StorageClassHostPath)}
	if _, ok := pvc.Annotations[quadlet.AnnotationHostPath]; ok {
		reasons = append(reasons, fmt.Sprintf("metadata.annotations[%q]", quadlet.AnnotationHostPath))
	}
	return reasons
}

// serviceHostAccessReasons lists the fields that make a Service a host
// access object. An ExternalName Service makes Traefik resolve a name outside
// the pod network, and that name can resolve to an address inside another
// namespace's network, so only an administrator may create or keep one.
func serviceHostAccessReasons(svc *corev1.Service) []string {
	if svc == nil || svc.Spec.Type != corev1.ServiceTypeExternalName {
		return nil
	}
	return []string{"spec.type: ExternalName"}
}

// hostNetworkOnly reports whether the host access reasons consist of
// spec.hostNetwork and nothing else. Only such a workload may be delegated to
// a non-administrator through the host network permission.
func hostNetworkOnly(reasons []string) bool {
	return len(reasons) == 1 && reasons[0] == "spec.hostNetwork"
}

// hostNetworkRules returns the rules that may grant the host network
// permission to u in namespace. Only ClusterRoles count, whether bound by a
// RoleBinding in the namespace or by a ClusterRoleBinding. Every RBAC write is
// administrator-only today, so a Role rule is not an escalation path yet; it
// must not grant this permission because Roles and RoleBindings are the
// objects a namespace administrator may later be allowed to write.
// Aggregation is resolved through the same helper the authorizer uses.
func (s *Server) hostNetworkRules(u userInfo, namespace string) []rbacv1.PolicyRule {
	var rules []rbacv1.PolicyRule
	for _, binding := range s.config.Store.RoleBindings(namespace) {
		if binding.RoleRef.Kind != "ClusterRole" || !bindingMatches(binding.Subjects, u) {
			continue
		}
		rules = append(rules, s.effectiveClusterRoleRules(binding.RoleRef.Name, make(map[string]bool))...)
	}
	for _, binding := range s.config.Store.AllClusterRoleBindings() {
		if !bindingMatches(binding.Subjects, u) {
			continue
		}
		rules = append(rules, s.effectiveClusterRoleRules(binding.RoleRef.Name, make(map[string]bool))...)
	}
	return rules
}

// hostNetworkPermitted reports whether u may create or update a
// hostNetwork-only workload in namespace. A rule grants the permission only
// when it names q8s.io, hostnetworks and use explicitly: a "*" in apiGroups,
// resources or verbs does not count, so a wildcard ClusterRole never hands out
// host network access.
func (s *Server) hostNetworkPermitted(u userInfo, namespace string) bool {
	if namespace == "" {
		return false
	}
	for _, rule := range s.hostNetworkRules(u, namespace) {
		if hostNetworkRuleGrantsUse(rule) {
			return true
		}
	}
	return false
}

// hostNetworkRuleGrantsUse reports whether rule grants use on
// hostnetworks.q8s.io. Only the exact strings count; this is deliberately not
// stringListMatches, which also accepts "*".
func hostNetworkRuleGrantsUse(rule rbacv1.PolicyRule) bool {
	if len(rule.NonResourceURLs) > 0 {
		return false
	}
	return exactListContains(rule.APIGroups, hostNetworkAPIGroup) &&
		exactListContains(rule.Resources, hostNetworkResource) &&
		exactListContains(rule.Verbs, hostNetworkVerb)
}

// exactListContains reports whether list contains value without treating "*"
// as a match.
func exactListContains(list []string, value string) bool {
	for _, candidate := range list {
		if candidate == value {
			return true
		}
	}
	return false
}

// rejectHostAccess answers 403 Forbidden and reports true when a non-admin
// caller submits an object that uses host access. A workload whose only host
// access is spec.hostNetwork is allowed when the caller holds the host network
// permission in the object's namespace; every other reason stays
// administrator-only. Authentication being disabled (no CA) means every
// caller is treated as an administrator, as the authorizer does. callerInfo
// already reflects impersonation.
func (s *Server) rejectHostAccess(w http.ResponseWriter, r *http.Request, kind, namespace, name string, reasons []string) bool {
	if len(reasons) == 0 {
		return false
	}
	caller, ok := callerInfo(r)
	if !ok || s.isAdministrator(caller) {
		return false
	}
	if hostNetworkOnly(reasons) {
		if s.hostNetworkPermitted(caller, namespace) {
			return false
		}
		s.respondStatus(w, http.StatusForbidden, "Forbidden",
			"%s %q uses host access (%s), which needs an administrator or the permission %q in namespace %q",
			kind, name, strings.Join(reasons, ", "), hostNetworkPermission, namespace)
		return true
	}
	s.respondStatus(w, http.StatusForbidden, "Forbidden",
		"%s %q uses host access (%s), which only an administrator may configure",
		kind, name, strings.Join(reasons, ", "))
	return true
}
