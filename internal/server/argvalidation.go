package server

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
)

// validateCommandSecretRefs rejects a container whose command[0] references a
// Secret-derived environment variable, or whose command[0] cannot be written
// as a plain Entrypoint when another command or args word references one.
// Missing or unresolvable non-optional env references are left to the normal
// materialization/wait path, matching how q8s already handles them.
func (s *Server) validateCommandSecretRefs(ns, fieldPath string, spec *corev1.PodSpec, facts downwardEnvFacts) error {
	if spec == nil {
		return nil
	}
	copied := spec.DeepCopy()
	builder := quadlet.NewArgPlanBuilder()
	groups := []struct {
		containers []corev1.Container
		init       bool
		field      string
	}{
		{copied.InitContainers, true, fieldPath + ".initContainers"},
		{copied.Containers, false, fieldPath + ".containers"},
	}
	for _, group := range groups {
		for ci := range group.containers {
			c := &group.containers[ci]
			_, values, secret, err := s.resolveContainerEntries(ns, c, copied, facts)
			if err != nil {
				return nil
			}
			key := quadlet.ArgContainerKey(group.init, c.Name)
			if err := builder.PlanContainer(key, *c, values, secret, fmt.Sprintf("%s[%d]", group.field, ci)); err != nil {
				return err
			}
		}
	}
	return nil
}
