package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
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
			err := validateVolumes(spec, nil)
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

// TestValidateVolumesSubPath covers the API rules for volumeMounts[].subPath
// across every volume type q8s renders. subPath is accepted only as a relative,
// clean path; subPathExpr and a subPath on the memory-backed /dev/shm emptyDir
// stay rejected with 422.
func TestValidateVolumesSubPath(t *testing.T) {
	configMapVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}},
	}}
	secretVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: "demo-secret"},
	}}
	hostPathVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		HostPath: &corev1.HostPathVolumeSource{Path: "/srv/demo"},
	}}
	emptyDirVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}}
	shmVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
	}}
	pvcVolume := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "demo-data"},
	}}

	tests := []struct {
		name    string
		init    bool
		vol     corev1.Volume
		mount   corev1.VolumeMount
		wantErr string
	}{
		{name: "configMap file", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/options.json", SubPath: "options.json"}},
		{name: "configMap nested item", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/options.json", SubPath: "nested/options.json"}},
		{name: "secret file", vol: secretVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/etc/creds", SubPath: "user"}},
		{name: "hostPath entry", vol: hostPathVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/host/etc", SubPath: "etc"}},
		{name: "hostPath entry on an init container", init: true, vol: hostPathVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/host/etc", SubPath: "etc"}},
		{name: "emptyDir entry", vol: emptyDirVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/cache/logs", SubPath: "logs"}},
		{name: "PVC entry", vol: pvcVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/logs", SubPath: "logs"}},
		// A configMap or hostPath subPath is not turned into an
		// ExecStartPre= shell command, so a space stays valid there.
		{name: "configMap entry with a space", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/options file.json", SubPath: "options file.json"}},
		{name: "hostPath entry with a space", vol: hostPathVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/host/dir with space", SubPath: "dir with space"}},
		{name: "emptyDir space", vol: emptyDirVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/cache/logs", SubPath: "logs dir"}, wantErr: `spec.containers[0].volumeMounts[0].subPath: Invalid value: "logs dir": must contain only letters, digits, '.', '_' and '-' in each path element`},
		{name: "PVC shell metacharacter", vol: pvcVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/logs", SubPath: "logs;id"}, wantErr: `spec.containers[0].volumeMounts[0].subPath: Invalid value: "logs;id": must contain only letters, digits, '.', '_' and '-' in each path element`},
		{name: "PVC dollar", vol: pvcVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/logs", SubPath: "logs$(id)"}, wantErr: `spec.containers[0].volumeMounts[0].subPath: Invalid value: "logs$(id)": must contain only letters, digits, '.', '_' and '-' in each path element`},
		{name: "PVC double quote", vol: pvcVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data/logs", SubPath: `a"b`}, wantErr: "must not contain control characters or double quotes"},
		{name: "absolute path", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "/etc/passwd"}, wantErr: `spec.containers[0].volumeMounts[0].subPath: Invalid value: "/etc/passwd": must be a relative path`},
		{name: "parent element", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a/../../secret"}, wantErr: "must not contain '..'"},
		{name: "empty element", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a//b"}, wantErr: "must not contain an empty path element"},
		{name: "trailing slash", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a/"}, wantErr: "must not contain an empty path element"},
		{name: "dot element", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a/./b"}, wantErr: "must not contain a '.' path element"},
		{name: "colon", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a:b"}, wantErr: "must not contain ':' or ','"},
		{name: "comma", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a,b"}, wantErr: "must not contain ':' or ','"},
		{name: "double quote", vol: configMapVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: `a"b`}, wantErr: "must not contain control characters or double quotes"},
		{name: "subPathExpr", vol: secretVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/etc/creds", SubPathExpr: "$(POD_NAME)"}, wantErr: `spec.containers[0].volumeMounts[0].subPathExpr: Unsupported value: "$(POD_NAME)": subPathExpr is not supported`},
		{name: "subPathExpr on an init container", init: true, vol: secretVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/etc/creds", SubPathExpr: "$(POD_NAME)"}, wantErr: "spec.initContainers[0].volumeMounts[0].subPathExpr"},
		{name: "memory emptyDir at /dev/shm", vol: shmVolume, mount: corev1.VolumeMount{Name: "data", MountPath: "/dev/shm", SubPath: "shm"}, wantErr: "a memory-backed emptyDir mounted at /dev/shm cannot have a subPath"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			container := corev1.Container{Name: "demo-app", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{tc.mount}}
			spec := &corev1.PodSpec{
				Containers: []corev1.Container{{Name: "demo-app", Image: "busybox:1.36"}},
				Volumes:    []corev1.Volume{tc.vol},
			}
			if tc.init {
				spec.InitContainers = []corev1.Container{container}
			} else {
				spec.Containers = []corev1.Container{container}
			}
			err := validateVolumes(spec, nil)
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

// TestValidatePodSpecShapeRejectsSubPathOnDeploymentJobAndCronJob checks that
// the shared template entry point applies the same rule to every workload kind.
func TestValidatePodSpecShapeRejectsSubPathOnDeploymentJobAndCronJob(t *testing.T) {
	spec := &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "demo-app", Image: "busybox:1.36",
			VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data", SubPath: "../escape"}},
		}},
		Volumes: []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}},
			},
		}},
	}
	for _, kind := range []string{"deployment spec.template", "job spec.template.spec", "cronjob spec.jobTemplate.spec.template.spec"} {
		// validatePodSpecShape does not include the kind prefix for validateVolumes
		// errors; the subPath field is the part that matters.
		if err := validatePodSpecShape(kind, spec); err == nil || !strings.Contains(err.Error(), "volumeMounts[0].subPath") {
			t.Fatalf("%s: got %v, want a subPath error", kind, err)
		}
	}
}

func TestValidatePodSpecShapeChecksSysctls(t *testing.T) {
	base := func(sysctls ...corev1.Sysctl) *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{Name: "demo-app", Image: "busybox:1.36"}},
			SecurityContext: &corev1.PodSecurityContext{
				Sysctls: sysctls,
			},
		}
	}

	if err := validatePodSpecShape("pod", base(corev1.Sysctl{Name: "net.ipv4.tcp_syncookies", Value: "1"})); err != nil {
		t.Fatalf("safe sysctl was rejected: %v", err)
	}
	if err := validatePodSpecShape("pod", base(corev1.Sysctl{Name: "net.ipv4.tcp_rmem", Value: "4096 87380 6291456"})); err != nil {
		t.Fatalf("administrator-only sysctl was rejected before the host access check: %v", err)
	}

	nonNamespaced := base(corev1.Sysctl{Name: "vm.swappiness", Value: "10"})
	if err := validatePodSpecShape("pod", nonNamespaced); err == nil || !strings.Contains(err.Error(), "not a namespaced sysctl") {
		t.Fatalf("non-namespaced sysctl: got %v", err)
	}

	hostNetwork := base(corev1.Sysctl{Name: "net.ipv4.tcp_syncookies", Value: "1"})
	hostNetwork.HostNetwork = true
	if err := validatePodSpecShape("pod", hostNetwork); err == nil || !strings.Contains(err.Error(), "hostNetwork") {
		t.Fatalf("net sysctl with hostNetwork: got %v", err)
	}
}

func TestValidatePodLifecycle(t *testing.T) {
	execHandler := func(command ...string) *corev1.LifecycleHandler {
		return &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: command}}
	}
	httpHandler := func(get *corev1.HTTPGetAction) *corev1.LifecycleHandler {
		return &corev1.LifecycleHandler{HTTPGet: get}
	}
	sleepHandler := func(seconds int64) *corev1.LifecycleHandler {
		return &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: seconds}}
	}
	spec := func(handler *corev1.LifecycleHandler) *corev1.PodSpec {
		return &corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "demo-app",
			Image:     "nginx:latest",
			Lifecycle: &corev1.Lifecycle{PostStart: handler},
		}}}
	}
	tests := []struct {
		name    string
		handler *corev1.LifecycleHandler
		wantErr string
	}{
		{"exec", execHandler("sh", "-c", "touch /tmp/ready"), ""},
		{"sleep zero", sleepHandler(0), ""},
		{"sleep at the grace period", sleepHandler(30), ""},
		{"no action", &corev1.LifecycleHandler{}, "has no action"},
		{"two actions", &corev1.LifecycleHandler{
			Exec:  &corev1.ExecAction{Command: []string{"true"}},
			Sleep: &corev1.SleepAction{Seconds: 0},
		}, "more than one action"},
		{"empty exec", execHandler(), "empty command"},
		{"NUL in exec", execHandler("sh", "-c", "a\x00b"), "NUL"},
		{"tcpSocket", &corev1.LifecycleHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}, "tcpSocket lifecycle hooks are not supported"},
		{"sleep negative", sleepHandler(-1), "must not be negative"},
		{"sleep beyond grace", sleepHandler(31), "exceeds terminationGracePeriodSeconds 30"},
		{"httpGet bad host", httpHandler(&corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Host: "example.com"}), "not an IP literal"},
		{"httpGet bad port", httpHandler(&corev1.HTTPGetAction{Port: intstr.FromInt32(0)}), "port 0 is invalid"},
		{"httpGet control header", httpHandler(&corev1.HTTPGetAction{
			Port:        intstr.FromInt32(8080),
			HTTPHeaders: []corev1.HTTPHeader{{Name: "X-Demo", Value: "a\nb"}},
		}), "control characters"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePodLifecycle("pod spec", spec(tc.handler))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}

	// A named httpGet port resolves against the container's own port list.
	named := spec(httpHandler(&corev1.HTTPGetAction{Port: intstr.FromString("web")}))
	named.Containers[0].Ports = []corev1.ContainerPort{{Name: "web", ContainerPort: 8080}}
	if err := validatePodLifecycle("pod spec", named); err != nil {
		t.Fatalf("named httpGet port: %v", err)
	}
	unknown := spec(httpHandler(&corev1.HTTPGetAction{Port: intstr.FromString("missing")}))
	if err := validatePodLifecycle("pod spec", unknown); err == nil || !strings.Contains(err.Error(), "does not match any named container port") {
		t.Fatalf("unknown named port error = %v", err)
	}

	// preStop is validated on the same path as postStart.
	preStop := spec(execHandler("true"))
	preStop.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{TCPSocket: &corev1.TCPSocketAction{}}}
	if err := validatePodLifecycle("pod spec", preStop); err == nil || !strings.Contains(err.Error(), "preStop") {
		t.Fatalf("preStop tcpSocket error = %v", err)
	}

	// The check is wired into the shape validation every kind runs.
	if err := validatePodSpecShape("pod spec", spec(sleepHandler(31))); err == nil {
		t.Fatal("validatePodSpecShape accepted a sleep longer than the grace period")
	}
}

func TestValidatePodLifecycleOnInitContainers(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	lifecycle := &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
	plain := &corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		InitContainers: []corev1.Container{{Name: "demo-init", Image: "busybox:1.36", Lifecycle: lifecycle}},
	}
	if err := validatePodLifecycle("pod spec", plain); err == nil || !strings.Contains(err.Error(), "lifecycle is not supported on init containers") {
		t.Fatalf("plain init container lifecycle error = %v", err)
	}

	sidecar := &corev1.PodSpec{
		Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		InitContainers: []corev1.Container{{
			Name:          "demo-sidecar",
			Image:         "envoy:1.31",
			RestartPolicy: &always,
			Lifecycle:     lifecycle,
		}},
	}
	if err := validatePodLifecycle("pod spec", sidecar); err != nil {
		t.Fatalf("native sidecar lifecycle was rejected: %v", err)
	}
}
