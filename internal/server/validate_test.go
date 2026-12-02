package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"q8s/internal/quadlet"
)

func TestValidateSingleContainer(t *testing.T) {
	container := corev1.Container{Name: "app", Image: "nginx"}

	tests := []struct {
		name    string
		spec    *corev1.PodSpec
		allow   bool
		wantErr string
	}{
		{
			name:  "one container",
			spec:  &corev1.PodSpec{Containers: []corev1.Container{container}},
			allow: true,
		},
		{
			name:    "no containers",
			spec:    &corev1.PodSpec{},
			allow:   true,
			wantErr: "pod spec has no containers",
		},
		{
			name:    "two containers in a Job",
			spec:    &corev1.PodSpec{Containers: []corev1.Container{container, {Name: "sidecar", Image: "busybox"}}},
			allow:   false,
			wantErr: "pod spec has 2 containers: sidecars in Jobs/CronJobs must be native sidecars (initContainers with restartPolicy: Always)",
		},
		{
			name:  "two containers in a Pod or Deployment",
			spec:  &corev1.PodSpec{Containers: []corev1.Container{container, {Name: "sidecar", Image: "busybox"}}},
			allow: true,
		},
		{
			name: "one container plus init container",
			spec: &corev1.PodSpec{
				Containers:     []corev1.Container{container},
				InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
			},
			allow: true,
		},
		{
			name: "one container plus init container in a Job",
			spec: &corev1.PodSpec{
				Containers:     []corev1.Container{container},
				InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
			},
			allow: false,
		},
		{
			name: "one container plus ephemeral container",
			spec: &corev1.PodSpec{
				Containers:          []corev1.Container{container},
				EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox"}}},
			},
			allow:   true,
			wantErr: "pod spec has 1 ephemeralContainers: ephemeralContainers are not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSingleContainer("pod spec", tt.spec, tt.allow)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error %q, got nil", tt.wantErr)
			}
			if err.Error() != tt.wantErr {
				t.Fatalf("expected error %q, got %q", tt.wantErr, err.Error())
			}
		})
	}
}

func TestValidateUserNSSizeAnnotation(t *testing.T) {
	for _, value := range []string{"1024", "65536", "16777216"} {
		if err := validateUserNSSizeAnnotation("pod", map[string]string{quadlet.AnnotationUserNSSize: value}); err != nil {
			t.Errorf("valid value %q was rejected: %v", value, err)
		}
	}
	for _, value := range []string{"", "abc", "0", "1023", "16777217", "1024\n"} {
		if err := validateUserNSSizeAnnotation("pod", map[string]string{quadlet.AnnotationUserNSSize: value}); err == nil {
			t.Errorf("invalid value %q was accepted", value)
		}
	}
	if err := validateUserNSSizeAnnotation("pod", nil); err != nil {
		t.Errorf("missing annotation was rejected: %v", err)
	}
}

func TestValidateInitContainerRestartPolicy(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	onFailure := corev1.ContainerRestartPolicy("OnFailure")
	spec := func(policy *corev1.ContainerRestartPolicy) *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{{
				Name:          "demo-sidecar",
				Image:         "envoy:1.31",
				RestartPolicy: policy,
			}},
		}
	}
	if err := validatePodSpecShape("pod spec", spec(nil)); err != nil {
		t.Errorf("no init restartPolicy: unexpected error %v", err)
	}
	if err := validatePodSpecShape("pod spec", spec(&always)); err != nil {
		t.Errorf("restartPolicy Always: unexpected error %v", err)
	}
	for _, policy := range []*corev1.ContainerRestartPolicy{&onFailure} {
		err := validatePodSpecShape("pod spec", spec(policy))
		if err == nil || !strings.Contains(err.Error(), "the only supported container restartPolicy is Always") {
			t.Errorf("restartPolicy %q: got %v, want the Always-only error", *policy, err)
		}
	}

	// A regular container must not carry a container-level restartPolicy.
	app := &corev1.PodSpec{Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest", RestartPolicy: &always}}}
	if err := validatePodSpecShape("pod spec", app); err == nil {
		t.Error("app container restartPolicy was accepted")
	}
}

func TestValidateProbesOnInitContainers(t *testing.T) {
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
	plain := &corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		InitContainers: []corev1.Container{{Name: "demo-init", Image: "busybox:1.36", ReadinessProbe: probe}},
	}
	if err := validatePodProbes("pod spec", plain); err == nil {
		t.Fatal("a probe on a plain init container was accepted")
	}

	always := corev1.ContainerRestartPolicyAlways
	sidecar := &corev1.PodSpec{
		Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		InitContainers: []corev1.Container{{
			Name:           "demo-sidecar",
			Image:          "envoy:1.31",
			RestartPolicy:  &always,
			ReadinessProbe: probe,
		}},
	}
	if err := validatePodProbes("pod spec", sidecar); err != nil {
		t.Fatalf("a probe on a native sidecar was rejected: %v", err)
	}
}

func TestValidateInitContainerNameClash(t *testing.T) {
	spec := &corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		InitContainers: []corev1.Container{{Name: "demo-app", Image: "busybox:1.36"}},
	}
	err := validatePodSpecShape("pod spec", spec)
	if err == nil || !strings.Contains(err.Error(), `duplicate container name "demo-app"`) {
		t.Fatalf("got %v, want the duplicate container name error", err)
	}
}

func TestValidateEphemeralContainersRejectedInPodTemplates(t *testing.T) {
	spec := &corev1.PodSpec{
		Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		EphemeralContainers: []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox:1.36"},
		}},
	}
	// A Pod create or patch passes allowEphemeral; a Deployment, Job or
	// CronJob template does not, because it has no ephemeral container
	// subresource.
	if err := validateSingleContainer("deployment spec.template.spec", spec, true); err == nil {
		t.Fatal("ephemeralContainers were accepted in a pod template")
	}
	if err := validateSingleContainer("pod spec", spec, true, true); err != nil {
		t.Fatalf("a Pod with stored ephemeral containers was rejected: %v", err)
	}
}
