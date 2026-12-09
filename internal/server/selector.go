package server

import (
	"strings"

	k8slabels "k8s.io/apimachinery/pkg/labels"
)

// parseLabelSelector parses a labelSelector query value with the Kubernetes
// parser, so every form kubectl and client-go send works: equality (=, ==,
// !=), set-based (in, notin), existence (key) and non-existence (!key). An
// empty value selects everything. A malformed value is an error the caller
// answers with 400, as kube-apiserver does.
func parseLabelSelector(sel string) (k8slabels.Selector, error) {
	if strings.TrimSpace(sel) == "" {
		return k8slabels.Everything(), nil
	}
	return k8slabels.Parse(sel)
}

// matchesEqualitySelector reports whether labels satisfies selector, the
// plain equality-map form used by Service.Spec.Selector (every key must be
// present with an equal value). An empty/nil selector never matches — a
// Service with no selector doesn't automatically own every pod, same as
// real k8s (it's the "manually managed endpoints" case).
func matchesEqualitySelector(labels, selector map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func matchesSelector(labels map[string]string, sel k8slabels.Selector) bool {
	return sel == nil || sel.Matches(k8slabels.Set(labels))
}
