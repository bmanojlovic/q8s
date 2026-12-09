package server

import (
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	"q8s/internal/quadlet"
)

// workloadServiceAccount returns the ServiceAccount name whose credential q8s
// would issue for spec, and false when it would issue none. The conditions are
// exactly the ones credentialForLabels uses: serviceAccountName must be set and
// the pod must opt in to credentials through token automount or a projected
// serviceAccountToken source. q8s reads only serviceAccountName, never the
// deprecated serviceAccount field, so a spec that sets only the deprecated
// field gets no credential and needs no check.
func workloadServiceAccount(spec *corev1.PodSpec) (string, bool) {
	if spec == nil || spec.ServiceAccountName == "" {
		return "", false
	}
	if !quadlet.WantsServiceAccountCredentials(spec) {
		return "", false
	}
	return spec.ServiceAccountName, true
}

// serviceAccountUser returns the identity a credential for the ServiceAccount
// namespace/name carries: the certificate user name and the groups every
// ServiceAccount shares, including system:authenticated, which certificate
// handling adds like for any other user.
func serviceAccountUser(namespace, name string) userInfo {
	return userInfo{
		Name: serviceAccountUserPrefix + namespace + ":" + name,
		Groups: []string{
			"system:serviceaccounts",
			"system:serviceaccounts:" + namespace,
			"system:authenticated",
		},
	}
}

// atomicPolicyRule is one permission item of a PolicyRule: either a resource
// permission (apiGroup, resource, optional resourceName, verb) or a
// non-resource permission (nonResourceURL, verb).
type atomicPolicyRule struct {
	nonResource    bool
	verb           string
	apiGroup       string
	resource       string
	resourceName   string
	nonResourceURL string
}

// atomicPolicyRules splits rule into the permission items Kubernetes rule
// coverage compares. A rule without resources has no resource items, an empty
// apiGroups list means the core group for a resource item, and an empty
// resourceNames list means one item that is not restricted to a name.
func atomicPolicyRules(rule rbacv1.PolicyRule) []atomicPolicyRule {
	var items []atomicPolicyRule
	for _, verb := range rule.Verbs {
		for _, url := range rule.NonResourceURLs {
			items = append(items, atomicPolicyRule{nonResource: true, verb: verb, nonResourceURL: url})
		}
		if len(rule.Resources) == 0 {
			continue
		}
		groups := rule.APIGroups
		if len(groups) == 0 {
			groups = []string{""}
		}
		names := rule.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, group := range groups {
			for _, resource := range rule.Resources {
				for _, name := range names {
					items = append(items, atomicPolicyRule{
						verb:         verb,
						apiGroup:     group,
						resource:     resource,
						resourceName: name,
					})
				}
			}
		}
	}
	return items
}

// policyRulesCover reports whether ownerRules together grant every permission
// servantRules grant, using the Kubernetes RBAC rule coverage semantics that
// prevent privilege escalation: rule lists are broken into atomic items and
// each servant item must be allowed by one owner rule, with "*" covering every
// value in its list. Resource matching reuses resourceRuleMatches and
// non-resource matching reuses nonResourceRuleMatches, so subresources,
// resourceNames and nonResourceURL prefixes behave exactly as they do for
// normal authorization.
func policyRulesCover(ownerRules, servantRules []rbacv1.PolicyRule) bool {
	for _, servantRule := range servantRules {
		for _, item := range atomicPolicyRules(servantRule) {
			if !atomicRuleCovered(ownerRules, item) {
				return false
			}
		}
	}
	return true
}

// atomicRuleCovered reports whether one owner rule grants item.
func atomicRuleCovered(ownerRules []rbacv1.PolicyRule, item atomicPolicyRule) bool {
	if item.nonResource {
		a := requestAttributes{Verb: item.verb, Path: item.nonResourceURL}
		for _, rule := range ownerRules {
			if nonResourceRuleMatches(rule, a) {
				return true
			}
		}
		return false
	}
	resource, subresource := item.resource, ""
	if i := strings.IndexByte(resource, '/'); i >= 0 {
		resource, subresource = resource[:i], resource[i+1:]
	}
	a := requestAttributes{
		IsResourceRequest: true,
		Verb:              item.verb,
		APIGroup:          item.apiGroup,
		Resource:          resource,
		Subresource:       subresource,
		Name:              item.resourceName,
	}
	for _, rule := range ownerRules {
		if resourceRuleMatches(rule, a) {
			return true
		}
	}
	return false
}

// describeAtomicRule renders one missing permission for a 403 message.
// clusterWide marks an item that comes from a ClusterRoleBinding, which is the
// only way a ServiceAccount can hold a rule in every namespace.
func describeAtomicRule(item atomicPolicyRule, clusterWide bool) string {
	if item.nonResource {
		return item.verb + " " + item.nonResourceURL
	}
	resource := item.resource
	if item.apiGroup != "" && item.apiGroup != "*" && item.resource != "*" {
		resource += "." + item.apiGroup
	}
	description := item.verb + " " + resource
	switch {
	case item.resourceName != "":
		description += fmt.Sprintf(" %q", item.resourceName)
	case clusterWide:
		description += " (cluster-wide)"
	}
	return description
}

// missingServiceAccountPermissions returns descriptions of the rules of
// serviceAccount in namespace that caller does not cover, at most a few. The
// ServiceAccount's rules come from the RoleBindings in the namespace and from
// every ClusterRoleBinding, including bindings to the groups
// system:serviceaccounts, system:serviceaccounts:<namespace> and
// system:authenticated, resolved through the same helpers the authorizer uses.
func (s *Server) missingServiceAccountPermissions(caller userInfo, namespace, serviceAccount string) []string {
	servantNamespaced, servantCluster := s.boundPolicyRules(serviceAccountUser(namespace, serviceAccount), namespace)
	ownerNamespaced, ownerCluster := s.boundPolicyRules(caller, namespace)
	// A namespaced rule of the ServiceAccount is covered by any rule the
	// caller holds in this namespace or cluster-wide. A cluster-wide rule is
	// covered only by the caller's cluster-wide rules: "list secrets" in one
	// namespace does not cover "list secrets" in every namespace.
	owner := make([]rbacv1.PolicyRule, 0, len(ownerNamespaced)+len(ownerCluster))
	owner = append(owner, ownerNamespaced...)
	owner = append(owner, ownerCluster...)

	const maxMissing = 3
	var missing []string
	seen := make(map[string]bool)
	collect := func(rules []rbacv1.PolicyRule, clusterWide bool) {
		covering := owner
		if clusterWide {
			covering = ownerCluster
		}
		for _, rule := range rules {
			for _, item := range atomicPolicyRules(rule) {
				if atomicRuleCovered(covering, item) {
					continue
				}
				description := describeAtomicRule(item, clusterWide)
				if seen[description] {
					continue
				}
				seen[description] = true
				missing = append(missing, description)
			}
		}
	}
	collect(servantNamespaced, false)
	collect(servantCluster, true)
	if len(missing) > maxMissing {
		missing = append(missing[:maxMissing], "...")
	}
	return missing
}

// rejectServiceAccountEscalation answers 403 Forbidden and reports true when a
// non-administrator names a ServiceAccount in a workload pod template, or uses
// exec, attach or ephemeral containers on a pod, whose permissions the caller
// does not cover. A caller that is the ServiceAccount itself is always
// allowed, as are administrators and requests without an authenticated
// identity (development mode), matching rejectHostAccess. callerInfo already
// reflects impersonation. resource is the resource name used in the message,
// and action describes what the caller tried to do with the ServiceAccount.
func (s *Server) rejectServiceAccountEscalation(w http.ResponseWriter, r *http.Request, resource, namespace, name string, spec *corev1.PodSpec, action string) bool {
	serviceAccount, ok := workloadServiceAccount(spec)
	if !ok {
		return false
	}
	caller, ok := callerInfo(r)
	if !ok || s.isAdministrator(caller) {
		return false
	}
	if caller.Name == serviceAccountUser(namespace, serviceAccount).Name {
		return false
	}
	missing := s.missingServiceAccountPermissions(caller, namespace, serviceAccount)
	if len(missing) == 0 {
		return false
	}
	s.respondStatus(w, http.StatusForbidden, "Forbidden",
		"%s %q is forbidden: user %q cannot %s %q: it lacks [%s]",
		resource, name, caller.Name, action, serviceAccount, strings.Join(missing, ", "))
	return true
}
