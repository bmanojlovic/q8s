package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/quadlet"
)

func TestValidateSubPath(t *testing.T) {
	for _, value := range []string{"options.json", "nested/options.json", "a-b_c.d", "..foo", ".hidden", "a/..b"} {
		if err := quadlet.ValidateSubPath(value); err != nil {
			t.Errorf("ValidateSubPath(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"", "/abs", "..", "a/../b", "a//b", "a/", "./a", "a/./b", "a:b", "a,b", `a"b`, "a\nb"} {
		if err := quadlet.ValidateSubPath(value); err == nil {
			t.Errorf("ValidateSubPath(%q) = nil, want an error", value)
		}
	}
}

func subPathConfigMapPod(subPath string) *corev1.Pod {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "options",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}},
		},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "options",
		MountPath: "/data/options.json",
		SubPath:   subPath,
	}}
	return pod
}

func TestContainerSubPathConfigMapFile(t *testing.T) {
	out := mustContainer(t, subPathConfigMapPod("options.json"), "/run/q8s/configmaps")
	assertContains(t, out, "Volume=/run/q8s/configmaps/default/demo-options/options.json:/data/options.json:ro,z\n")
}

func TestContainerSubPathConfigMapItems(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "options",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"},
				Items: []corev1.KeyToPath{
					{Key: "options.json", Path: "nested/options.json"},
				},
			},
		},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "options",
		MountPath: "/data/options.json",
		SubPath:   "nested/options.json",
	}}
	out := mustContainer(t, pod, "/run/q8s/configmaps")
	assertContains(t, out, "Volume=/run/q8s/configmaps/default/_vol/app/options/nested/options.json:/data/options.json:ro,z\n")
}

func TestContainerSubPathSecret(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: "demo-secret"},
		},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "creds",
		MountPath: "/etc/password",
		SubPath:   "password",
	}}
	out := mustContainer(t, pod, "/run/q8s/configmaps")
	assertContains(t, out, "Volume=/run/q8s/secrets/default/demo-secret/password:/etc/password:ro,z\n")
}

func TestContainerSubPathHostPath(t *testing.T) {
	pod := simplePod("default", "debug", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "host-root",
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv/demo"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "host-root",
		MountPath: "/hosts",
		SubPath:   "etc/hosts",
		ReadOnly:  true,
	}}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Volume=/srv/demo/etc/hosts:/hosts:ro\n")
	assertNotContains(t, out, "/srv/demo/etc/hosts:/hosts:ro,z")
	assertNotContains(t, out, "/srv/demo/etc/hosts:/hosts:ro,Z")
}

func TestContainerSubPathHostPathPVC(t *testing.T) {
	class := quadlet.StorageClassHostPath
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "models",
			Namespace: "default",
			Annotations: map[string]string{
				quadlet.AnnotationHostPath: "/srv/models",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "models",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "models"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "models",
		MountPath: "/models",
		SubPath:   "llama",
		ReadOnly:  true,
	}}
	out := string(mustContainerBytes(t, pod, "", map[string]*corev1.PersistentVolumeClaim{"models": pvc}))
	assertContains(t, out, "Volume=/srv/models/llama:/models:ro,Z\n")
}

func TestContainerSubPathStandardPVC(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly bool
		want     string
	}{
		{"read-only", true, "Mount=type=volume,source=default_my-pvc,destination=/data,subpath=logs,ro,z\n"},
		{"read-write", false, "Mount=type=volume,source=default_my-pvc,destination=/data,subpath=logs,z\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := quadlet.StorageClassStandard
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
			}
			pod := simplePod("default", "app", "busybox:1.36")
			pod.Spec.Volumes = []corev1.Volume{{
				Name:         "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
			}}
			pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
				Name:      "data",
				MountPath: "/data",
				SubPath:   "logs",
				ReadOnly:  tc.readOnly,
			}}
			out := string(mustContainerBytes(t, pod, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}))
			assertContains(t, out, tc.want)
		})
	}
}

func TestContainerSubPathPVCFallback(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "data",
		MountPath: "/data",
		SubPath:   "logs",
	}}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Mount=type=volume,source=default_my-pvc,destination=/data,subpath=logs,z\n")
}

func TestContainerSubPathEmptyDir(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "scratch",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "scratch",
		MountPath: "/scratch",
		SubPath:   "logs",
	}}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Mount=type=volume,source=q8s_default_app_scratch,destination=/scratch,subpath=logs\n")
}

// TestPodUnitsSubPathInitAndNativeSidecar: the app container, the init
// container and the native sidecar each resolve their own subPath below the
// shared ConfigMap directory.
func TestPodUnitsSubPathInitAndNativeSidecar(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{
				Name: "options",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}},
				},
			}},
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/init.json", SubPath: "init.json"}}},
				{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always, VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/sidecar.json", SubPath: "sidecar.json"}}},
			},
			Containers: []corev1.Container{
				{Name: "app", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/options.json", SubPath: "options.json"}}},
			},
		},
	}
	files, err := quadlet.PodUnits("multi", pod, "/run/q8s/configmaps", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	for _, tc := range []struct {
		file string
		want string
	}{
		{"default_multi_init.container", "Volume=/run/q8s/configmaps/default/demo-options/init.json:/data/init.json:ro,z\n"},
		{"default_multi_sidecar.container", "Volume=/run/q8s/configmaps/default/demo-options/sidecar.json:/data/sidecar.json:ro,z\n"},
		{"default_multi_app.container", "Volume=/run/q8s/configmaps/default/demo-options/options.json:/data/options.json:ro,z\n"},
	} {
		if out := string(files[tc.file]); !strings.Contains(out, tc.want) {
			t.Errorf("%s: expected %q\ngot:\n%s", tc.file, tc.want, out)
		}
	}
}

func TestJobAndCronContainerSubPath(t *testing.T) {
	mount := corev1.VolumeMount{Name: "options", MountPath: "/data/options.json", SubPath: "options.json"}
	volume := corev1.Volume{
		Name: "options",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}},
		},
	}
	container := corev1.Container{Name: "worker", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{mount}}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{container},
			Volumes:       []corev1.Volume{volume},
		}}},
	}
	out, err := quadlet.JobContainer("batch", job, "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "Volume=/run/q8s/configmaps/default/demo-options/options.json:/data/options.json:ro,z\n")

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{container},
				Volumes:       []corev1.Volume{volume},
			}}}},
		},
	}
	out, err = quadlet.CronContainer("nightly", cj, "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "Volume=/run/q8s/configmaps/default/demo-options/options.json:/data/options.json:ro,z\n")
}

// TestJobUnitsSubPathInitAndNativeSidecar covers the job pod shape, which uses
// its own projected-volume workload base for ConfigMap items.
func TestJobUnitsSubPathInitAndNativeSidecar(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	volume := corev1.Volume{
		Name: "options",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"},
				Items:                []corev1.KeyToPath{{Key: "options.json", Path: "options.json"}},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Volumes:       []corev1.Volume{volume},
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/init.json", SubPath: "options.json"}}},
				{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always, VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/sidecar.json", SubPath: "options.json"}}},
			},
			Containers: []corev1.Container{
				{Name: "worker", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/options.json", SubPath: "options.json"}}},
			},
		}}},
	}
	files, err := quadlet.JobUnits("batch", job, "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	base := "/run/q8s/configmaps/default/_vol/" + quadlet.JobEnvBaseName("batch") + "/options/options.json"
	for _, want := range []string{
		"Volume=" + base + ":/data/init.json:ro,z",
		"Volume=" + base + ":/data/sidecar.json:ro,z",
		"Volume=" + base + ":/data/options.json:ro,z",
	} {
		found := false
		for _, content := range files {
			if strings.Contains(string(content), want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no unit rendered %q\nfiles: %v", want, keys(files))
		}
	}
}

// TestCronJobUnitsSubPathInit covers the CronJob pod shape with an init
// container and a native sidecar, which use the CronJob projected-volume base.
func TestCronJobUnitsSubPathInit(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	volume := corev1.Volume{
		Name: "options",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"},
				Items:                []corev1.KeyToPath{{Key: "options.json", Path: "options.json"}},
			},
		},
	}
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Volumes:       []corev1.Volume{volume},
				InitContainers: []corev1.Container{
					{Name: "init", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/init.json", SubPath: "options.json"}}},
					{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always, VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/sidecar.json", SubPath: "options.json"}}},
				},
				Containers: []corev1.Container{
					{Name: "task", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "options", MountPath: "/data/options.json", SubPath: "options.json"}}},
				},
			}}}},
		},
	}
	files, err := quadlet.CronJobUnits("nightly", cj, "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	base := "/run/q8s/configmaps/default/_vol/" + quadlet.CronJobEnvBaseName("nightly") + "/options/options.json"
	for _, want := range []string{
		"Volume=" + base + ":/data/init.json:ro,z",
		"Volume=" + base + ":/data/sidecar.json:ro,z",
		"Volume=" + base + ":/data/options.json:ro,z",
	} {
		found := false
		for _, content := range files {
			if strings.Contains(string(content), want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no unit rendered %q\nfiles: %v", want, keys(files))
		}
	}
}

func TestContainerSubPathRejectsInvalidMount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vol   corev1.Volume
		mount corev1.VolumeMount
	}{
		{
			name:  "parent element",
			vol:   corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "../escape"},
		},
		{
			name:  "subPathExpr",
			vol:   corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPathExpr: "$(POD_NAME)"},
		},
		{
			name:  "memory emptyDir at /dev/shm",
			vol:   corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
			mount: corev1.VolumeMount{Name: "data", MountPath: "/dev/shm", SubPath: "shm"},
		},
		{
			name:  "hostPath colon",
			vol:   corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv/demo"}}},
			mount: corev1.VolumeMount{Name: "data", MountPath: "/data", SubPath: "a:b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "busybox:1.36")
			pod.Spec.Volumes = []corev1.Volume{tc.vol}
			pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{tc.mount}
			if _, err := quadlet.Container(pod.Name, pod, "/run/q8s/configmaps", nil, nil, "", nil); err == nil {
				t.Fatal("expected the renderer to reject the mount")
			}
		})
	}
}

// mustContainerBytes is mustContainer with a pvcMap.
func mustContainerBytes(t *testing.T, pod *corev1.Pod, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim) []byte {
	t.Helper()
	out, err := quadlet.Container(pod.Name, pod, configDir, nil, pvcMap, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	return out
}

// namedVolumeSubPathExecStartPre is the exact ExecStartPre= line q8s renders
// for one (volume, subPath) pair. It creates the volume if missing, reads its
// mountpoint and mkdirs the directory below it. The rootless case runs the
// mkdir through podman unshare; MANAGERPID is set only for a user manager.
func namedVolumeSubPathExecStartPre(volume, subPath string) string {
	return "ExecStartPre=/bin/sh -c 'podman volume create --ignore " + volume +
		" && p=$$(podman volume inspect --format \"{{.Mountpoint}}\" " + volume +
		") && $${MANAGERPID:+podman unshare }mkdir -p \"$$p/" + subPath + "\"'\n"
}

func TestValidateNamedVolumeSubPath(t *testing.T) {
	for _, value := range []string{"logs", "nested/logs", "a-b_c.d", "..foo", ".hidden", "a/..b"} {
		if err := quadlet.ValidateNamedVolumeSubPath(value); err != nil {
			t.Errorf("ValidateNamedVolumeSubPath(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"", "/abs", "..", "a/../b", "a//b", "a/", "./a", "a/./b", "a:b", "a,b", `a"b`, "a\nb", "logs dir", "logs;id", "logs$(id)", "logs`id`", "logs%i", "logs'x", "logs|x"} {
		if err := quadlet.ValidateNamedVolumeSubPath(value); err == nil {
			t.Errorf("ValidateNamedVolumeSubPath(%q) = nil, want an error", value)
		}
	}
}

func TestContainerSubPathStandardPVCEnsuresDirectory(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "data",
		MountPath: "/data",
		SubPath:   "logs",
		ReadOnly:  true,
	}}
	out := string(mustContainerBytes(t, pod, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}))
	assertContains(t, out, "Mount=type=volume,source=default_my-pvc,destination=/data,subpath=logs,ro,z\n")
	// The Mount= line names the volume, not the .volume unit, so the unit
	// depends on the volume service itself.
	assertContains(t, out, "After=q8s-api.service\nRequires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n")
	assertContains(t, out, "[Service]\nRestart=always\nRestartSec=5\n"+namedVolumeSubPathExecStartPre("default_my-pvc", "logs"))
}

func TestContainerSubPathEmptyDirEnsuresDirectory(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "scratch",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name:      "scratch",
		MountPath: "/scratch",
		SubPath:   "logs",
	}}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "Mount=type=volume,source=q8s_default_app_scratch,destination=/scratch,subpath=logs\n")
	// An emptyDir has no .volume unit, so there is no service to depend on,
	// and the ExecStartPre= creates the volume itself.
	assertNotContains(t, out, "Requires=q8s_default_app_scratch-volume.service")
	assertContains(t, out, "[Service]\nRestart=always\nRestartSec=5\n"+namedVolumeSubPathExecStartPre("q8s_default_app_scratch", "logs"))
}

func TestContainerSubPathSameVolumeTwoSubPaths(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
		{Name: "data", MountPath: "/logs", SubPath: "tmp"},
		{Name: "data", MountPath: "/more-logs", SubPath: "logs"},
		// A second mount of the same volume and subPath must not add a
		// second ExecStartPre=.
		{Name: "data", MountPath: "/logs-again", SubPath: "tmp"},
	}
	out := string(mustContainerBytes(t, pod, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}))
	assertContains(t, out, "Mount=type=volume,source=default_my-pvc,destination=/logs,subpath=tmp,z\n")
	assertContains(t, out, "Mount=type=volume,source=default_my-pvc,destination=/more-logs,subpath=logs,z\n")
	// One dependency pair, and the ExecStartPre= lines sorted by volume and
	// subPath, so rendering is deterministic.
	deps := "Requires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n"
	if got := strings.Count(out, deps); got != 1 {
		t.Errorf("expected one volume dependency, got %d\n%s", got, out)
	}
	block := namedVolumeSubPathExecStartPre("default_my-pvc", "logs") + namedVolumeSubPathExecStartPre("default_my-pvc", "tmp")
	assertContains(t, out, block)
	if got := strings.Count(out, "ExecStartPre="); got != 2 {
		t.Errorf("expected two ExecStartPre= lines, got %d\n%s", got, out)
	}
}

func TestJobAndCronContainerSubPathEnsuresDirectory(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	container := corev1.Container{
		Name: "worker", Image: "busybox:1.36",
		VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data", SubPath: "logs"}},
	}
	volume := corev1.Volume{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{container},
			Volumes:       []corev1.Volume{volume},
		}}},
	}
	out, err := quadlet.JobContainer("batch", job, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "[Unit]\nDescription=Job default/batch\nWants=q8s-api.service\nAfter=q8s-api.service\nRequires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n")
	assertContains(t, string(out), "[Service]\nRestart=no\nRemainAfterExit=yes\n"+namedVolumeSubPathExecStartPre("default_my-pvc", "logs"))

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule:    "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: job.Spec},
		},
	}
	out, err = quadlet.CronContainer("nightly", cj, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "[Unit]\nDescription=CronJob default/nightly\nWants=q8s-api.service\nAfter=q8s-api.service\nRequires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n")
	assertContains(t, string(out), "[Service]\nRestart=no\n"+namedVolumeSubPathExecStartPre("default_my-pvc", "logs"))
}

func TestPodUnitsSubPathNamedVolumeInitAndNativeSidecar(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{
				Name:         "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
			}},
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/init", SubPath: "logs"}}},
				{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/side", SubPath: "tmp"}}},
			},
			Containers: []corev1.Container{
				{Name: "app", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/app", SubPath: "logs"}}},
			},
		},
	}
	files, err := quadlet.PodUnits("multi", pod, "", nil, map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	for _, tc := range []struct {
		file    string
		subPath string
		want    string
	}{
		{
			file:    "default_multi_init.container",
			subPath: "logs",
			want:    "[Service]\nType=oneshot\nRemainAfterExit=yes\n",
		},
		{
			file:    "default_multi_sidecar.container",
			subPath: "tmp",
			want:    "[Service]\nRestart=always\nRestartSec=5\n",
		},
		{
			file:    "default_multi_app.container",
			subPath: "logs",
			want:    "[Service]\nRestart=always\nRestartSec=5\n",
		},
	} {
		content := string(files[tc.file])
		assertContains(t, content, "Requires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n")
		assertContains(t, content, tc.want)
		assertContains(t, content, namedVolumeSubPathExecStartPre("default_my-pvc", tc.subPath))
	}
}

func TestContainerWithoutNamedVolumeSubPathUnchanged(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}}},
		{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
		{Name: "data", MountPath: "/data"},
		{Name: "scratch", MountPath: "/scratch"},
	}
	out := string(mustContainerBytes(t, pod, "", map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}))
	assertContains(t, out, "Volume=default_my-pvc.volume:/data:z\n")
	assertContains(t, out, "Volume=q8s_default_app_scratch:/scratch\n")
	assertNotContains(t, out, "ExecStartPre=")
	assertNotContains(t, out, "Requires=default_my-pvc-volume.service")
}

func TestContainerNamedVolumeSubPathRejectsShellUnsafeValue(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	for _, subPath := range []string{"logs dir", "logs;id", "logs$(id)", "logs`id`", "logs%i", "logs'x", "logs|x"} {
		t.Run(subPath, func(t *testing.T) {
			pod := simplePod("default", "app", "busybox:1.36")
			pod.Spec.Volumes = []corev1.Volume{{
				Name:         "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
			}}
			pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data", SubPath: subPath}}
			if _, err := quadlet.Container(pod.Name, pod, "", nil, map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}, "", nil); err == nil {
				t.Fatalf("expected the renderer to reject subPath %q", subPath)
			}
		})
	}
}

func TestContainerSubPathNonNamedVolumeKeepsShellCharacters(t *testing.T) {
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "options", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-options"}}}},
		{Name: "host-root", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv/demo"}}},
	}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
		{Name: "options", MountPath: "/data/options file.json", SubPath: "options file.json"},
		{Name: "host-root", MountPath: "/hosts", SubPath: "dir with space"},
	}
	out := mustContainer(t, pod, "/run/q8s/configmaps")
	assertContains(t, out, "Volume=/run/q8s/configmaps/default/demo-options/options file.json:/data/options file.json:ro,z\n")
	assertContains(t, out, "Volume=/srv/demo/dir with space:/hosts\n")
	assertNotContains(t, out, "ExecStartPre=")
}

// TestJobAndCronJobUnitsSubPathNamedVolume covers the pod-shaped Job and
// CronJob render paths, where every member container creates its own subPath
// directory in the named volume.
func TestJobAndCronJobUnitsSubPathNamedVolume(t *testing.T) {
	class := quadlet.StorageClassStandard
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
	always := corev1.ContainerRestartPolicyAlways
	spec := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Volumes: []corev1.Volume{{
			Name:         "data",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"}},
		}},
		InitContainers: []corev1.Container{
			{Name: "init", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/init", SubPath: "logs"}}},
			{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/side", SubPath: "logs"}}},
		},
		Containers: []corev1.Container{
			{Name: "worker", Image: "busybox:1.36", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/work", SubPath: "logs"}}},
		},
	}
	pvcMap := map[string]*corev1.PersistentVolumeClaim{"my-pvc": pvc}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: spec}},
	}
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule:    "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: job.Spec},
		},
	}

	jobFiles, err := quadlet.JobUnits("batch", job, "", pvcMap, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	cronFiles, err := quadlet.CronJobUnits("nightly", cj, "", pvcMap, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	for kind, files := range map[string]map[string][]byte{"job": jobFiles, "cronjob": cronFiles} {
		containers := 0
		for name, content := range files {
			if !strings.HasSuffix(name, ".container") {
				continue
			}
			containers++
			text := string(content)
			assertContains(t, text, "Mount=type=volume,source=default_my-pvc,destination=")
			assertContains(t, text, "Requires=default_my-pvc-volume.service\nAfter=default_my-pvc-volume.service\n")
			assertContains(t, text, namedVolumeSubPathExecStartPre("default_my-pvc", "logs"))
		}
		if containers != 3 {
			t.Errorf("%s: expected three member container files, got %d (%s)", kind, containers, keys(files))
		}
	}
}
