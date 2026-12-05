package server

import (
	"net/http"
	"strconv"

	corev1 "k8s.io/api/core/v1"
)

// nodeSelectorMatches reports whether a pod spec can be scheduled on the
// synthetic node with the given labels. It implements the Kubernetes rules:
// every spec.nodeSelector entry must match, and when required node affinity is
// set at least one nodeSelectorTerm must match. Within a term every
// matchExpression and matchField must match.
func nodeSelectorMatches(spec *corev1.PodSpec, labels map[string]string) bool {
	if spec == nil {
		return true
	}
	for key, value := range spec.NodeSelector {
		if labels[key] != value {
			return false
		}
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil {
		return true
	}
	required := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil || required.NodeSelectorTerms == nil {
		return true
	}
	if len(required.NodeSelectorTerms) == 0 {
		return false
	}
	name := nodeName()
	for _, term := range required.NodeSelectorTerms {
		if nodeSelectorTermMatches(term, labels, name) {
			return true
		}
	}
	return false
}

// nodeSelectorTermMatches matches one nodeSelectorTerm: all expressions and
// all fields have to match. A term with no requirements matches every node.
func nodeSelectorTermMatches(term corev1.NodeSelectorTerm, labels map[string]string, name string) bool {
	for _, expr := range term.MatchExpressions {
		if !nodeSelectorExpressionMatches(expr, labels) {
			return false
		}
	}
	for _, field := range term.MatchFields {
		if !nodeSelectorFieldMatches(field, name) {
			return false
		}
	}
	return true
}

// nodeSelectorExpressionMatches implements the label operators In, NotIn,
// Exists, DoesNotExist, Gt and Lt.
func nodeSelectorExpressionMatches(expr corev1.NodeSelectorRequirement, labels map[string]string) bool {
	value, exists := labels[expr.Key]
	switch expr.Operator {
	case corev1.NodeSelectorOpIn:
		return exists && nodeSelectorHasValue(expr.Values, value)
	case corev1.NodeSelectorOpNotIn:
		return !exists || !nodeSelectorHasValue(expr.Values, value)
	case corev1.NodeSelectorOpExists:
		return exists
	case corev1.NodeSelectorOpDoesNotExist:
		return !exists
	case corev1.NodeSelectorOpGt, corev1.NodeSelectorOpLt:
		if !exists || len(expr.Values) != 1 {
			return false
		}
		actual, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return false
		}
		limit, err := strconv.ParseInt(expr.Values[0], 10, 64)
		if err != nil {
			return false
		}
		if expr.Operator == corev1.NodeSelectorOpGt {
			return actual > limit
		}
		return actual < limit
	default:
		return false
	}
}

// nodeSelectorFieldMatches implements matchFields. Kubernetes only supports
// metadata.name, and q8s supports it with In and NotIn.
func nodeSelectorFieldMatches(field corev1.NodeSelectorRequirement, name string) bool {
	if field.Key != "metadata.name" {
		return false
	}
	switch field.Operator {
	case corev1.NodeSelectorOpIn:
		return nodeSelectorHasValue(field.Values, name)
	case corev1.NodeSelectorOpNotIn:
		return !nodeSelectorHasValue(field.Values, name)
	default:
		return false
	}
}

func nodeSelectorHasValue(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// warnNodeSelectorNotEnforced adds a Kubernetes API warning (kubectl prints it
// as "Warning: ...") when a Pod or Deployment asks for node labels the node
// does not have. q8s starts such a pod anyway: only DaemonSets follow the
// node labels. The check runs once per API write, never in a loop.
func (s *Server) warnNodeSelectorNotEnforced(w http.ResponseWriter, spec *corev1.PodSpec) {
	if spec == nil || (len(spec.NodeSelector) == 0 && (spec.Affinity == nil || spec.Affinity.NodeAffinity == nil)) {
		return
	}
	if nodeSelectorMatches(spec, s.nodeLabels()) {
		return
	}
	w.Header().Add("Warning", `299 - "spec.nodeSelector/nodeAffinity does not match the node labels; q8s starts the pod anyway (only DaemonSets follow node labels)"`)
}
