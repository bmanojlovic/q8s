package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
)

func TestEphemeralContainerSecurityIdentity(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "web", Image: "nginx"}},
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:          ptr64(1000),
			RunAsGroup:         ptr64(2000),
			FSGroup:            ptr64(3000),
			SupplementalGroups: []int64{4000, 3000},
		},
	}}
	debug := corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name:  "debugger",
		Image: "busybox:1.36",
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:  ptr64(1001),
			RunAsGroup: ptr64(2001),
		},
	}}
	identity, err := quadlet.ResolveContainerIdentity(&pod.Spec, debug.SecurityContext)
	if err != nil {
		t.Fatalf("ResolveContainerIdentity: %v", err)
	}
	args := ephemeralPodmanRunArgs(ephemeralRunOptions{
		PodmanName:      "default_web__debug_debugger",
		Container:       debug,
		TargetContainer: "default_web",
		Identity:        identity,
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{"--user 1001:2001", "--group-add 3000", "--group-add 4000"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ephemeral argv lacks %q: %v", want, args)
		}
	}
}

func TestEphemeralRunAsGroupWithoutRunAsUserRejected(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx"}}}
	c := corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name:            "debugger",
		Image:           "busybox:1.36",
		SecurityContext: &corev1.SecurityContext{RunAsGroup: ptr64(2000)},
	}}
	err := validateNewEphemeralContainer(spec, nil, 0, c)
	if err == nil || !strings.Contains(err.Error(), "Unsupported value: runAsGroup requires runAsUser on q8s") {
		t.Fatalf("error = %v, want runAsGroup requires runAsUser", err)
	}
	spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr64(1000)}
	if err := validateNewEphemeralContainer(spec, nil, 0, c); err != nil {
		t.Fatalf("pod runAsUser should allow ephemeral runAsGroup: %v", err)
	}
}

func ptr64(v int64) *int64 { return &v }
