package quadlet_test

import (
	"strings"
	"testing"

	"q8s/internal/quadlet"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func projectionTestPodVolume(vol corev1.Volume) *corev1.Pod {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Volumes = []corev1.Volume{vol}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: vol.Name, MountPath: "/etc/data"}}
	return pod
}

func TestContainerSharedSecretVolumeKeepsPath(t *testing.T) {
	pod := projectionTestPodVolume(corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "my-secret",
		}},
	})
	out := mustContainer(t, pod, "/run/q8s/configmaps")

	// The shared Secret directory and its Volume= line are unchanged.
	assertContains(t, out, "Volume=/run/q8s/secrets/default/my-secret:/etc/data:ro,z")
}

func TestContainerSharedSecretVolumeDefaultModeIsShared(t *testing.T) {
	mode := int32(0644)
	pod := projectionTestPodVolume(corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  "my-secret",
			DefaultMode: &mode,
		}},
	})
	out := mustContainer(t, pod, "/run/q8s/configmaps")

	assertContains(t, out, "Volume=/run/q8s/secrets/default/my-secret:/etc/data:ro,z")
}

func TestContainerProjectedSecretVolumeDefaultMode(t *testing.T) {
	mode := int32(0444)
	pod := projectionTestPodVolume(corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  "my-secret",
			DefaultMode: &mode,
		}},
	})
	out := mustContainer(t, pod, "/run/q8s/configmaps")

	assertContains(t, out, "Volume=/run/q8s/secrets/default/_vol/app/creds:/etc/data:ro,z")
}

func TestContainerProjectedSecretVolumeItems(t *testing.T) {
	itemMode := int32(0400)
	pod := projectionTestPodVolume(corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "my-secret",
			Items: []corev1.KeyToPath{
				{Key: "user", Path: "nested/user.txt", Mode: &itemMode},
			},
		}},
	})
	out := mustContainer(t, pod, "/run/q8s/configmaps")

	assertContains(t, out, "Volume=/run/q8s/secrets/default/_vol/app/creds:/etc/data:ro,z")
}

func TestProjectedVolumeItemsModes(t *testing.T) {
	defaultMode := int32(0440)
	itemMode := int32(0400)
	vol := corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  "my-secret",
			DefaultMode: &defaultMode,
			Items: []corev1.KeyToPath{
				{Key: "user", Path: "nested/user.txt", Mode: &itemMode},
				{Key: "pass", Path: "pass"},
			},
		}},
	}

	items := quadlet.ProjectedVolumeItems(&vol)
	if len(items) != 2 {
		t.Fatalf("expected 2 projected items, got %d", len(items))
	}
	if items[0].Key != "user" || items[0].Path != "nested/user.txt" || items[0].Mode != 0400 {
		t.Errorf("unexpected item mode override: %+v", items[0])
	}
	if items[1].Key != "pass" || items[1].Path != "pass" || items[1].Mode != 0440 {
		t.Errorf("unexpected default item mode: %+v", items[1])
	}
}

func TestProjectedVolumeItemPathRejectsTraversal(t *testing.T) {
	for _, value := range []string{"", "/abs", "../x", "a/../../x", "a/..", "a/../b"} {
		if _, err := quadlet.ProjectedVolumeItemPath(value); err == nil {
			t.Errorf("expected path %q to be rejected", value)
		}
	}
	if got, err := quadlet.ProjectedVolumeItemPath("nested/sub/file.txt"); err != nil || got != "nested/sub/file.txt" {
		t.Errorf("valid path = %q, %v", got, err)
	}
}

func TestJobAndCronProjectedVolumePaths(t *testing.T) {
	defaultMode := int32(0444)
	vol := corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  "my-secret",
			DefaultMode: &defaultMode,
		}},
	}

	job, err := quadlet.JobContainer("batch", projectionTestJob(vol), "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	jobPath := "/run/q8s/secrets/default/_vol/" + quadlet.JobEnvBaseName("batch") + "/creds"
	assertContains(t, string(job), "Volume="+jobPath+":/etc/data:ro,z")

	cron, err := quadlet.CronContainer("nightly", projectionTestCronJob(vol), "/run/q8s/configmaps", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	cronPath := "/run/q8s/secrets/default/_vol/" + quadlet.CronJobEnvBaseName("nightly") + "/creds"
	assertContains(t, string(cron), "Volume="+cronPath+":/etc/data:ro,z")
}

func projectionTestJob(vol corev1.Volume) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "busybox", VolumeMounts: []corev1.VolumeMount{{Name: vol.Name, MountPath: "/etc/data"}}}},
			Volumes:    []corev1.Volume{vol},
		}}},
	}
}

func projectionTestCronJob(vol corev1.Volume) *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "task", Image: "busybox", VolumeMounts: []corev1.VolumeMount{{Name: vol.Name, MountPath: "/etc/data"}}}},
			Volumes:    []corev1.Volume{vol},
		}}}}},
	}
}

func TestVolumeHostDirRefusesUnsafeElements(t *testing.T) {
	mode := int32(0400)
	for _, tc := range []struct{ ns, workload, vol string }{
		{"default", "app", "../../other"},
		{"default", "../app", "data"},
		{"../x", "app", "data"},
	} {
		vol := corev1.Volume{Name: tc.vol, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s", DefaultMode: &mode}}}
		if dir, projected := quadlet.VolumeHostDir("/run/q8s/config", tc.ns, tc.workload, &vol); projected || dir != "" && strings.Contains(dir, "..") {
			t.Errorf("VolumeHostDir(%q, %q, %q) = %q, %v; want no projected path", tc.ns, tc.workload, tc.vol, dir, projected)
		}
	}
}
