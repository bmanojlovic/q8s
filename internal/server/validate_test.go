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

// TestValidateVolumesHostPath covers the path and type rules of a hostPath
// volume. The type is intent only, but an unknown value is rejected instead
// of being passed to podman.
func TestValidateVolumesHostPath(t *testing.T) {
	hostPathType := func(value corev1.HostPathType) *corev1.HostPathType {
		return &value
	}
	tests := []struct {
		name    string
		path    string
		typ     *corev1.HostPathType
		wantErr string
	}{
		{"root", "/", hostPathType(corev1.HostPathDirectory), ""},
		{"unset type", "/srv/data", nil, ""},
		{"empty type", "/srv/data", hostPathType(""), ""},
		{"DirectoryOrCreate", "/srv/data", hostPathType(corev1.HostPathDirectoryOrCreate), ""},
		{"File", "/srv/data/file", hostPathType(corev1.HostPathFile), ""},
		{"FileOrCreate", "/srv/data/file", hostPathType(corev1.HostPathFileOrCreate), ""},
		{"Socket", "/run/demo.sock", hostPathType(corev1.HostPathSocket), ""},
		{"CharDevice", "/dev/null", hostPathType(corev1.HostPathCharDev), ""},
		{"BlockDevice", "/dev/sda", hostPathType(corev1.HostPathBlockDev), ""},
		{"relative path", "srv/data", nil, "must be an absolute, clean path"},
		{"dot dot", "/srv/../data", nil, "must be an absolute, clean path"},
		{"trailing slash", "/srv/data/", nil, "must be an absolute, clean path"},
		{"colon", "/srv/da:ta", nil, "must not contain ':' or ','"},
		{"comma", "/srv/da,ta", nil, "must not contain ':' or ','"},
		{"newline", "/srv/da\nta", nil, "must be an absolute path with no control characters"},
		{"unknown type", "/srv/data", hostPathType("Bogus"), `Unsupported value: "Bogus"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := &corev1.PodSpec{
				Containers: []corev1.Container{{Name: "demo-app", Image: "busybox:1.36"}},
				Volumes: []corev1.Volume{{
					Name: "host-root",
					VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
						Path: tc.path,
						Type: tc.typ,
					}},
				}},
			}
			err := validateVolumes(spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestValidateVolumesHostPathSubPath: the renderer has no subPath support for
// any volume, so a hostPath mount must reject it instead of silently mounting
// the whole host directory.
func TestValidateVolumesHostPathSubPath(t *testing.T) {
	tests := []struct {
		name    string
		init    bool
		mount   corev1.VolumeMount
		wantErr string
	}{
		{
			name:    "subPath on a container",
			mount:   corev1.VolumeMount{Name: "host-root", MountPath: "/host", SubPath: "etc"},
			wantErr: "spec.containers[0].volumeMounts[0].subPath",
		},
		{
			name:    "subPathExpr on an init container",
			init:    true,
			mount:   corev1.VolumeMount{Name: "host-root", MountPath: "/host", SubPathExpr: "$(POD_NAME)"},
			wantErr: "spec.initContainers[0].volumeMounts[0].subPathExpr",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			container := corev1.Container{Name: "demo-app", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{tc.mount}}
			spec := &corev1.PodSpec{
				Containers: []corev1.Container{{Name: "demo-app", Image: "busybox:1.36"}},
				Volumes: []corev1.Volume{{
					Name:         "host-root",
					VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
				}},
			}
			if tc.init {
				spec.InitContainers = []corev1.Container{container}
			} else {
				spec.Containers = []corev1.Container{container}
			}
			err := validateVolumes(spec)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}
