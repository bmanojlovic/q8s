package server

import (
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestEphemeralPodmanRunArgsExpandsVariables(t *testing.T) {
	args := ephemeralPodmanRunArgs(ephemeralRunOptions{
		PodmanName:      "demo-debug",
		TargetContainer: "demo-app",
		Container: corev1.EphemeralContainer{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Image: "example.com/debug:1",
				Env: []corev1.EnvVar{
					{Name: "A", Value: "foo"},
					{Name: "B", Value: "$(A)-bar"},
					{Name: "C", Value: "$(LATER)"},
					{Name: "LATER", Value: "late"},
				},
				Command: []string{"/bin/sh", "-c", "echo $(B) $$(B)"},
				Args:    []string{"$(C)", "$(LATER)", "pre-$(B)-post"},
			},
		},
	})
	var envs []string
	var entrypoint string
	imageIdx := -1
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--env":
			i++
			envs = append(envs, args[i])
		case "--entrypoint":
			i++
			entrypoint = args[i]
		case "example.com/debug:1":
			imageIdx = i
		}
	}
	if imageIdx < 0 {
		t.Fatalf("image missing from args: %q", args)
	}
	tail := args[imageIdx+1:]
	wantEnvs := []string{"A=foo", "B=foo-bar", "C=$(LATER)", "LATER=late"}
	if !reflect.DeepEqual(envs, wantEnvs) {
		t.Errorf("envs = %q, want %q", envs, wantEnvs)
	}
	var command []string
	if err := json.Unmarshal([]byte(entrypoint), &command); err != nil {
		t.Fatalf("entrypoint %q is not JSON: %v", entrypoint, err)
	}
	wantCommand := []string{"/bin/sh", "-c", "echo foo-bar $(B)"}
	if !reflect.DeepEqual(command, wantCommand) {
		t.Errorf("command = %q, want %q", command, wantCommand)
	}
	wantTail := []string{"$(LATER)", "late", "pre-foo-bar-post"}
	if !reflect.DeepEqual(tail, wantTail) {
		t.Errorf("tail args = %q, want %q", tail, wantTail)
	}
}
