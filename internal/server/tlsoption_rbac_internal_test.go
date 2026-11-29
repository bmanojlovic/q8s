package server

import "testing"

func TestBuiltinRolesCoverTLSOptions(t *testing.T) {
	cases := []struct {
		role  string
		verbs []string
	}{
		{"edit", writeVerbs},
		{"view", readVerbs},
	}
	for _, tc := range cases {
		t.Run(tc.role, func(t *testing.T) {
			role, ok := builtinClusterRole(tc.role)
			if !ok {
				t.Fatalf("built-in role %q not found", tc.role)
			}
			for _, rule := range role.Rules {
				if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "traefik.io" {
					continue
				}
				hasResource := false
				for _, resource := range rule.Resources {
					if resource == "tlsoptions" {
						hasResource = true
					}
				}
				if !hasResource {
					continue
				}
				for _, want := range tc.verbs {
					found := false
					for _, verb := range rule.Verbs {
						if verb == want {
							found = true
						}
					}
					if !found {
						t.Fatalf("role %q is missing verb %q on tlsoptions: %v", tc.role, want, rule.Verbs)
					}
				}
				return
			}
			t.Fatalf("role %q has no tlsoptions rule", tc.role)
		})
	}
}
