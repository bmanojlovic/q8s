package main

import (
	"strings"
	"testing"
)

func TestQuadletDryRunEnvPointsAtOnlyTheSampleDir(t *testing.T) {
	t.Setenv("QUADLET_UNIT_DIRS", "/var/lib/old-units")
	env := quadletDryRunEnv("/tmp/q8s-doctor-sample")

	var got []string
	for _, entry := range env {
		if strings.HasPrefix(entry, "QUADLET_UNIT_DIRS=") {
			got = append(got, entry)
		}
	}
	if len(got) != 1 || got[0] != "QUADLET_UNIT_DIRS=/tmp/q8s-doctor-sample" {
		t.Fatalf("QUADLET_UNIT_DIRS entries = %v, want exactly the sample dir", got)
	}
}
