package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"q8s/internal/quadlet"
)

func podNetworkPtr(v corev1.PodNetwork) *corev1.PodNetwork { return &v }
func int32Value(v int32) *int32                            { return &v }

func TestContainerPodNetworkIsolated(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.PodNetwork = podNetworkPtr(corev1.PodNetworkIsolated)
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Network=none\n")
	assertNotContains(t, out, "Network=q8s-default.network")
	assertNotContains(t, out, "NetworkAlias=")
}

func TestContainerPodNetworkDefault(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.PodNetwork = podNetworkPtr(corev1.PodNetworkDefault)
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Network=q8s-default.network\n")
	assertNotContains(t, out, "Network=none")
}

func TestPodUnitsPodNetworkIsolated(t *testing.T) {
	pod := multiPod()
	pod.Spec.PodNetwork = podNetworkPtr(corev1.PodNetworkIsolated)
	pod.Spec.Containers[0].Ports = nil
	files, err := quadlet.PodUnits(pod.Name, pod, "", []string{"myservice"}, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	podOut := string(files["default_multi.pod"])
	assertContains(t, podOut, "Network=none\n")
	assertNotContains(t, podOut, "Network=q8s-default.network")
	assertNotContains(t, podOut, "NetworkAlias=")
}

func TestJobAndCronPodNetworkIsolated(t *testing.T) {
	job := projectionTestJob(corev1.Volume{Name: "unused", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	job.Spec.Template.Spec.Volumes = nil
	job.Spec.Template.Spec.Containers[0].VolumeMounts = nil
	job.Spec.Template.Spec.PodNetwork = podNetworkPtr(corev1.PodNetworkIsolated)
	out, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "Network=none\n")
	assertNotContains(t, string(out), "Network=q8s-default.network")

	cj := projectionTestCronJob(corev1.Volume{Name: "unused", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	cj.Spec.JobTemplate.Spec.Template.Spec.Volumes = nil
	cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = nil
	cj.Spec.JobTemplate.Spec.Template.Spec.PodNetwork = podNetworkPtr(corev1.PodNetworkIsolated)
	out, err = quadlet.CronContainer("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "Network=none\n")
	assertNotContains(t, string(out), "Network=q8s-default.network")
}

func TestHostCgroupNamespaceGeneration(t *testing.T) {
	trueValue := true
	falseValue := false
	tests := []struct {
		name     string
		value    *bool
		want     string
		unwanted string
	}{
		{"host", &trueValue, "PodmanArgs=--cgroupns=host\n", "--cgroupns=private"},
		{"private", &falseValue, "PodmanArgs=--cgroupns=private\n", "--cgroupns=host"},
		{"unset", nil, "", "--cgroupns="},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "myimage")
			pod.Spec.Containers[0].HostCgroupNamespace = tc.value
			out := mustContainer(t, pod, "")
			if tc.want != "" {
				assertContains(t, out, tc.want)
			}
			assertNotContains(t, out, tc.unwanted)
		})
	}
}

func TestHostCgroupNamespaceGenerationInitAndJob(t *testing.T) {
	trueValue := true
	falseValue := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "busybox:1.36", HostCgroupNamespace: &trueValue}},
			Containers:     []corev1.Container{{Name: "app", Image: "nginx:latest", HostCgroupNamespace: &falseValue}},
		},
	}
	files, err := quadlet.PodUnits("multi", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	assertContains(t, string(files["default_multi_init.container"]), "PodmanArgs=--cgroupns=host\n")
	assertContains(t, string(files["default_multi_app.container"]), "PodmanArgs=--cgroupns=private\n")

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "busybox:1.36", HostCgroupNamespace: &trueValue}},
		}}},
	}
	out, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "PodmanArgs=--cgroupns=host\n")
}

func TestBindMountOptionsGeneration(t *testing.T) {
	t.Run("configMap", func(t *testing.T) {
		pod := simplePod("default", "app", "myimage")
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "options",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"},
			}},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "options", MountPath: "/data", ReadOnly: true,
			BindMountOptions: []string{"noexec", "nodev", "nosuid"},
		}}
		out := mustContainer(t, pod, "/run/q8s/configmaps")
		assertContains(t, out, "Volume=/run/q8s/configmaps/default/demo-options:/data:ro,z,noexec,nodev,nosuid\n")
	})
	t.Run("emptyDir", func(t *testing.T) {
		pod := simplePod("default", "app", "myimage")
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "scratch", MountPath: "/scratch", BindMountOptions: []string{"noexec", "nodev"},
		}}
		out := mustContainer(t, pod, "")
		assertContains(t, out, "Volume=q8s_default_app_scratch:/scratch:noexec,nodev\n")
	})
	t.Run("hostPath", func(t *testing.T) {
		pod := simplePod("default", "app", "myimage")
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "host", MountPath: "/host", ReadOnly: true, BindMountOptions: []string{"nosuid"},
		}}
		out := mustContainer(t, pod, "")
		assertContains(t, out, "Volume=/:/host:ro,nosuid\n")
	})
	t.Run("named volume subPath", func(t *testing.T) {
		pod := simplePod("default", "app", "myimage")
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "data", MountPath: "/data", SubPath: "logs", ReadOnly: true,
			BindMountOptions: []string{"noexec"},
		}}
		out := mustContainer(t, pod, "")
		assertContains(t, out, "Mount=type=volume,source=q8s_default_app_data,destination=/data,subpath=logs,ro,noexec\n")
	})
	t.Run("init container", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name: "options",
					VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"},
					}},
				}},
				InitContainers: []corev1.Container{{
					Name: "init", Image: "busybox:1.36",
					VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data", BindMountOptions: []string{"noexec"}}},
				}},
				Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
			},
		}
		files, err := quadlet.PodUnits("multi", pod, "/run/q8s/configmaps", nil, nil, "", nil)
		if err != nil {
			t.Fatalf("PodUnits: %v", err)
		}
		assertContains(t, string(files["default_multi_init.container"]), "Volume=/run/q8s/configmaps/default/demo-options:/data:ro,z,noexec\n")
		assertNotContains(t, string(files["default_multi_app.container"]), "noexec")
	})
	t.Run("job and cron", func(t *testing.T) {
		vol := corev1.Volume{Name: "options", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}}}}
		job := projectionTestJob(vol)
		job.Spec.Template.Spec.Containers[0].VolumeMounts[0].BindMountOptions = []string{"noexec"}
		out, err := quadlet.JobContainer("batch", job, "/run/q8s/configmaps", nil, "")
		if err != nil {
			t.Fatalf("JobContainer: %v", err)
		}
		assertContains(t, string(out), ":/etc/data:ro,z,noexec\n")
		cj := projectionTestCronJob(vol)
		cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts[0].BindMountOptions = []string{"nosuid"}
		out, err = quadlet.CronContainer("nightly", cj, "/run/q8s/configmaps", nil, "")
		if err != nil {
			t.Fatalf("CronContainer: %v", err)
		}
		assertContains(t, string(out), ":/etc/data:ro,z,nosuid\n")
	})
}

func TestValidateBindMountOptions(t *testing.T) {
	if err := quadlet.ValidateBindMountOptions("bindMountOptions", []string{"noexec", "nodev", "nosuid"}); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	for _, tc := range []struct {
		name    string
		options []string
		want    string
	}{
		{"unknown", []string{"exec"}, "Unsupported value"},
		{"duplicate", []string{"noexec", "noexec"}, "Duplicate value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := quadlet.ValidateBindMountOptions("bindMountOptions", tc.options)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestEmptyDirMode(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Mode: int32Value(0750)}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Volume=q8s_default_app_scratch:/scratch\n")
	modes, err := quadlet.EmptyDirVolumeModes(pod, "app")
	if err != nil {
		t.Fatalf("EmptyDirVolumeModes: %v", err)
	}
	if len(modes) != 1 || modes[0].Volume != "q8s_default_app_scratch" || modes[0].Mode != 0750 {
		t.Fatalf("EmptyDirVolumeModes = %+v", modes)
	}

	for _, tc := range []struct {
		name    string
		mode    int32
		shm     bool
		wantErr string
	}{
		{"too high", 02000, false, "must be between 0 and 01777"},
		{"negative", -1, false, "must be between 0 and 01777"},
		{"dev shm", 0755, true, "memory-backed emptyDir mounted at /dev/shm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "myimage")
			medium := corev1.StorageMediumDefault
			mountPath := "/scratch"
			if tc.shm {
				medium = corev1.StorageMediumMemory
				mountPath = "/dev/shm"
			}
			pod.Spec.Volumes = []corev1.Volume{{
				Name: "scratch",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: medium, Mode: int32Value(tc.mode),
				}},
			}}
			pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: mountPath}}
			_, err := quadlet.Container("app", pod, "", nil, nil, "", nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestHTTPGetProtocolValidation(t *testing.T) {
	probe := func(protocol *corev1.HTTPProtocol) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Port: intstr.FromInt32(8080), Protocol: protocol,
		}}}
	}
	http1 := corev1.HTTPProtocolHTTP1
	http2 := corev1.HTTPProtocolHTTP2
	other := corev1.HTTPProtocol("HTTP3")

	for _, tc := range []struct {
		name     string
		protocol *corev1.HTTPProtocol
		wantErr  string
	}{
		{"unset", nil, ""},
		{"HTTP1", &http1, ""},
		{"HTTP2", &http2, "HTTP2"},
		{"other", &other, "only HTTP1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := corev1.Container{Name: "app", Image: "myimage", LivenessProbe: probe(tc.protocol)}
			err := quadlet.ValidateProbes(c)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "not supported by q8s") {
				t.Fatalf("got %v, want error containing %q and not supported by q8s", err, tc.wantErr)
			}
		})
	}

	lifecycle := corev1.Container{Name: "app", Image: "myimage", Lifecycle: &corev1.Lifecycle{
		PostStart: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{
			Port: intstr.FromInt32(8080), Protocol: &http2,
		}},
	}}
	if err := quadlet.ValidateLifecycle(lifecycle, 30); err == nil || !strings.Contains(err.Error(), "HTTP2") {
		t.Fatalf("lifecycle HTTP2 error = %v", err)
	}
}

func TestHostAccessReasonsHostCgroupNamespace(t *testing.T) {
	trueValue := true
	falseValue := false
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Containers[0].HostCgroupNamespace = &trueValue
	got := quadlet.HostAccessReasons(pod.Spec, nil)
	if len(got) != 1 || got[0] != "spec.containers[0].hostCgroupNamespace" {
		t.Fatalf("reasons = %v", got)
	}
	pod.Spec.Containers[0].HostCgroupNamespace = &falseValue
	if got := quadlet.HostAccessReasons(pod.Spec, nil); len(got) != 0 {
		t.Fatalf("false hostCgroupNamespace produced reasons %v", got)
	}
	initPod := simplePod("default", "app", "myimage")
	initPod.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox", HostCgroupNamespace: &trueValue}}
	if got := quadlet.HostAccessReasons(initPod.Spec, nil); len(got) != 1 || got[0] != "spec.initContainers[0].hostCgroupNamespace" {
		t.Fatalf("init reasons = %v", got)
	}
}

func TestContainerRejectsNewUnsupportedSecurityFields(t *testing.T) {
	mode := corev1.CgroupMountModeReadOnly
	cases := []struct {
		name string
		sc   *corev1.SecurityContext
		want string
	}{
		{
			name: "cgroupOptions",
			sc:   &corev1.SecurityContext{CgroupOptions: &corev1.CgroupOptions{MountMode: &mode}},
			want: "cgroupOptions is not supported by q8s",
		},
		{
			name: "seccomp OCI type",
			sc:   &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeOCI}},
			want: "OCI seccomp profiles are not supported by q8s",
		},
		{
			name: "seccomp OCI ref",
			sc: &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
				OCI:  &corev1.SecurityProfileOCI{Ref: "registry.example.com/profile@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			}},
			want: "OCI seccomp profiles are not supported by q8s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "myimage")
			pod.Spec.Containers[0].SecurityContext = tc.sc
			_, err := quadlet.Container("app", pod, "", nil, nil, "", nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
	// Other seccomp profile values remain accepted as before.
	for _, profile := range []*corev1.SeccompProfile{
		{Type: corev1.SeccompProfileTypeRuntimeDefault},
		{Type: corev1.SeccompProfileTypeUnconfined},
	} {
		pod := simplePod("default", "app", "myimage")
		pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{SeccompProfile: profile}
		if _, err := quadlet.Container("app", pod, "", nil, nil, "", nil); err != nil {
			t.Fatalf("seccomp profile %q rejected: %v", profile.Type, err)
		}
	}
}
