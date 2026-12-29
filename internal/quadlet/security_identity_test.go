package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func ptr64(v int64) *int64 { return &v }

func TestContainerPodSecurityIdentityInheritance(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsUser:          ptr64(1000),
		RunAsGroup:         ptr64(2000),
		FSGroup:            ptr64(3000),
		SupplementalGroups: []int64{2000, 1000, 3000, 4000},
	}
	out := mustContainer(t, pod, "")

	assertContains(t, out, "User=1000\n")
	assertContains(t, out, "Group=2000\n")
	assertContains(t, out, "GroupAdd=1000\nGroupAdd=2000\nGroupAdd=3000\nGroupAdd=4000\n")
	if got := strings.Count(out, "GroupAdd="); got != 4 {
		t.Fatalf("GroupAdd lines = %d, want 4 deduplicated:\n%s", got, out)
	}
}

func TestContainerSecurityIdentityOverridesPod(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsUser:          ptr64(1000),
		RunAsGroup:         ptr64(2000),
		FSGroup:            ptr64(3000),
		SupplementalGroups: []int64{4000},
	}
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		RunAsUser:  ptr64(1001),
		RunAsGroup: ptr64(2001),
	}
	out := mustContainer(t, pod, "")

	assertContains(t, out, "User=1001\n")
	assertContains(t, out, "Group=2001\n")
	assertNotContains(t, out, "User=1000\n")
	assertNotContains(t, out, "Group=2000\n")
	assertContains(t, out, "GroupAdd=3000\nGroupAdd=4000\n")
}

func TestContainerRunAsGroupWithContainerRunAsUser(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsGroup: ptr64(2000)}
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr64(1000)}
	out := mustContainer(t, pod, "")

	assertContains(t, out, "User=1000\n")
	assertContains(t, out, "Group=2000\n")
}

// A stored object with runAsGroup but no runAsUser (accepted before API
// validation rejected it) renders without Group= instead of failing.
func TestContainerRunAsGroupWithoutRunAsUserRendersWithoutGroup(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsGroup: ptr64(2000)}
	out := mustContainer(t, pod, "")
	if strings.Contains(out, "Group=") || strings.Contains(out, "User=") {
		t.Fatalf("runAsGroup alone rendered an identity:\n%s", out)
	}
}

func TestPodUnitsInitAndSidecarSecurityIdentity(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:          ptr64(1000),
				RunAsGroup:         ptr64(2000),
				FSGroup:            ptr64(3000),
				SupplementalGroups: []int64{4000, 3000},
			},
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36"},
				{
					Name:          "sidecar",
					Image:         "busybox:1.36",
					RestartPolicy: &always,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr64(1500),
						RunAsGroup: ptr64(2500),
					},
				},
			},
			Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
		},
	}
	files, err := quadlet.PodUnits("multi", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	assertContains(t, string(files["default_multi_init.container"]), "User=1000\nGroup=2000\nGroupAdd=3000\nGroupAdd=4000\n")
	sidecar := string(files["default_multi_sidecar.container"])
	assertContains(t, sidecar, "User=1500\nGroup=2500\nGroupAdd=3000\nGroupAdd=4000\n")
	app := string(files["default_multi_app.container"])
	assertContains(t, app, "User=1000\nGroup=2000\nGroupAdd=3000\nGroupAdd=4000\n")
}

func TestJobAndCronSecurityIdentity(t *testing.T) {
	podSpec := corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:          ptr64(1000),
			RunAsGroup:         ptr64(2000),
			FSGroup:            ptr64(3000),
			SupplementalGroups: []int64{4000},
		},
		Containers: []corev1.Container{{
			Name:  "worker",
			Image: "busybox:1.36",
			SecurityContext: &corev1.SecurityContext{
				RunAsUser: ptr64(1001),
			},
		}},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: podSpec}},
	}
	out, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "User=1001\nGroup=2000\nGroupAdd=3000\nGroupAdd=4000\n")

	job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox:1.36"}}
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	for name, content := range files {
		if strings.HasSuffix(name, ".container") {
			assertContains(t, string(content), "GroupAdd=3000\nGroupAdd=4000\n")
		}
	}

	cron := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				SecurityContext: podSpec.SecurityContext,
				Containers:      []corev1.Container{{Name: "task", Image: "busybox:1.36"}},
			}},
		}}},
	}
	cronOut, err := quadlet.CronContainer("nightly", cron, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(cronOut), "User=1000\nGroup=2000\nGroupAdd=3000\nGroupAdd=4000\n")
}
