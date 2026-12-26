package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

const testHookBinary = "/usr/local/bin/q8s"

func setTestHookBinary(t *testing.T) {
	t.Helper()
	if err := quadlet.SetHookBinary(testHookBinary); err != nil {
		t.Fatalf("SetHookBinary: %v", err)
	}
	t.Cleanup(func() {
		if err := quadlet.SetHookBinary(""); err != nil {
			t.Fatalf("clear hook binary: %v", err)
		}
	})
}

func hookLines() string {
	return "ExecStartPre=" + testHookBinary + " hook pre\n" +
		"ExecStartPost=" + testHookBinary + " hook post\n"
}

func TestContainerHookLines(t *testing.T) {
	setTestHookBinary(t)
	pod := simplePod("default", "app", "busybox:1.36")
	out := string(mustContainer(t, pod, ""))
	assertContains(t, out, "[Service]\nRestart=always\nRestartSec=5\n"+hookLines())
	if strings.Contains(out, "ExecStartPre=/bin/sh") {
		t.Fatalf("old shell ExecStartPre is still rendered:\n%s", out)
	}
}

// TestDeploymentInstanceHookLines covers a single-container Deployment
// instance: it is a stored Pod named <deployment>-<index> with a Deployment
// owner, which takes the same Container render path as a bare Pod.
func TestDeploymentInstanceHookLines(t *testing.T) {
	setTestHookBinary(t)
	pod := simplePod("default", "web-1", "busybox:1.36")
	pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Deployment", Name: "web"}}
	out := string(mustContainer(t, pod, ""))
	assertContains(t, out, hookLines())
}

func TestPodShapeHookLinesEveryMember(t *testing.T) {
	setTestHookBinary(t)
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36"},
				{Name: "sidecar", Image: "busybox:1.36", RestartPolicy: &always},
			},
			Containers: []corev1.Container{{Name: "app", Image: "busybox:1.36"}},
		},
	}
	files, err := quadlet.PodUnits("multi", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	for _, name := range []string{"default_multi_init.container", "default_multi_sidecar.container", "default_multi_app.container"} {
		content, ok := files[name]
		if !ok {
			t.Fatalf("missing %s in %v", name, keys(files))
		}
		if !strings.Contains(string(content), "[Service]\n") || !strings.Contains(string(content), hookLines()) {
			t.Errorf("%s does not carry the hook lines:\n%s", name, content)
		}
	}
}

func TestJobHookLines(t *testing.T) {
	setTestHookBinary(t)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: "worker", Image: "busybox:1.36"}},
		}}},
	}
	out, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "[Service]\nRestart=no\nRemainAfterExit=yes\n"+hookLines())

	job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}}
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	containers := 0
	for name, content := range files {
		if !strings.HasSuffix(name, ".container") {
			continue
		}
		containers++
		if !strings.Contains(string(content), hookLines()) {
			t.Errorf("%s does not carry the hook lines:\n%s", name, content)
		}
	}
	if containers != 2 {
		t.Errorf("job pod shape rendered %d container units, want 2 (%s)", containers, keys(files))
	}
}

func TestCronJobHookLines(t *testing.T) {
	setTestHookBinary(t)
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "task", Image: "busybox:1.36"}},
			}}}},
		},
	}
	out, err := quadlet.CronContainer("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "[Service]\nRestart=no\n"+hookLines())

	cj.Spec.JobTemplate.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}}
	files, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	containers := 0
	for name, content := range files {
		if !strings.HasSuffix(name, ".container") {
			continue
		}
		containers++
		if !strings.Contains(string(content), hookLines()) {
			t.Errorf("%s does not carry the hook lines:\n%s", name, content)
		}
	}
	if containers != 2 {
		t.Errorf("cronjob pod shape rendered %d container units, want 2 (%s)", containers, keys(files))
	}
}

func TestNoHookLinesWhenBinaryUnset(t *testing.T) {
	if err := quadlet.SetHookBinary(""); err != nil {
		t.Fatal(err)
	}
	pod := simplePod("default", "app", "busybox:1.36")
	out := string(mustContainer(t, pod, ""))
	if strings.Contains(out, " hook pre") || strings.Contains(out, " hook post") {
		t.Fatalf("hooks rendered without a configured binary:\n%s", out)
	}
}

func TestSetHookBinaryValidation(t *testing.T) {
	if err := quadlet.SetHookBinary(""); err != nil {
		t.Fatal(err)
	}
	invalid := []string{
		"q8s",
		"relative/q8s",
		"/usr/local/bin/q8s with space",
		"/usr/local/bin/q8s\targ",
		"/usr/local/bin/q8s\narg",
		"/usr/local/bin/%i",
		`/usr/local/bin/q"8s`,
		"/usr/local/bin/q'8s",
	}
	for _, path := range invalid {
		if err := quadlet.SetHookBinary(path); err == nil {
			t.Errorf("SetHookBinary(%q) = nil, want an error", path)
		}
	}
	if quadlet.HookBinary() != "" {
		t.Fatalf("an invalid path was stored: %q", quadlet.HookBinary())
	}
	if err := quadlet.SetHookBinary(testHookBinary); err != nil {
		t.Fatalf("SetHookBinary(%q): %v", testHookBinary, err)
	}
	if got := quadlet.HookBinary(); got != testHookBinary {
		t.Fatalf("HookBinary() = %q, want %q", got, testHookBinary)
	}
	if err := quadlet.SetHookBinary(""); err != nil {
		t.Fatal(err)
	}
}

func lifecycleExec(command ...string) *corev1.Lifecycle {
	return &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: command}}}
}

func TestPreStopHookLinesAndStopBudget(t *testing.T) {
	setTestHookBinary(t)
	pod := simplePod("default", "app", "busybox:1.36")
	grace := int64(20)
	pod.Spec.TerminationGracePeriodSeconds = &grace
	pod.Spec.Containers[0].Lifecycle = lifecycleExec("sh", "-c", "touch /tmp/drained")
	out := string(mustContainer(t, pod, ""))

	// The postStart line has to come after the fixed post hook; the preStop
	// line is written before quadlet's generated ExecStop=podman rm line,
	// because quadlet appends its generated [Service] directives after the
	// section q8s writes.
	assertContains(t, out, hookLines()+
		"ExecStop=-"+testHookBinary+" hook prestop\n"+
		"TimeoutStopSec=35\n")
	assertNotContains(t, out, "/tmp/drained")
}

func TestPostStartHookLine(t *testing.T) {
	setTestHookBinary(t)
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{
		PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
	}
	out := string(mustContainer(t, pod, ""))
	assertContains(t, out, hookLines()+"ExecStartPost="+testHookBinary+" hook poststart\n")
	assertNotContains(t, out, "ExecStop=")
	assertContains(t, out, "TimeoutStopSec=45\n")
}

func TestPreStopDefaultStopBudget(t *testing.T) {
	setTestHookBinary(t)
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Containers[0].Lifecycle = lifecycleExec("true")
	out := string(mustContainer(t, pod, ""))
	assertContains(t, out, "TimeoutStopSec=45\n")
}

func TestLifecycleOnInitContainers(t *testing.T) {
	setTestHookBinary(t)
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1.36", Lifecycle: lifecycleExec("true")},
			},
			Containers: []corev1.Container{{Name: "app", Image: "busybox:1.36"}},
		},
	}
	if _, err := quadlet.PodUnits("multi", pod, "", nil, nil, "", nil); err == nil || !strings.Contains(err.Error(), "lifecycle is not supported on init containers") {
		t.Fatalf("plain init container lifecycle error = %v", err)
	}

	pod.Spec.InitContainers = []corev1.Container{{
		Name:          "sidecar",
		Image:         "busybox:1.36",
		RestartPolicy: &always,
		Lifecycle:     lifecycleExec("true"),
	}}
	files, err := quadlet.PodUnits("multi", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits with a native sidecar lifecycle: %v", err)
	}
	assertContains(t, string(files["default_multi_sidecar.container"]), "ExecStop=-"+testHookBinary+" hook prestop\n")
	assertContains(t, string(files["default_multi_app.container"]), hookLines())
	assertNotContains(t, string(files["default_multi_app.container"]), " hook prestop")
}

func TestJobAndCronJobLifecycleHookLines(t *testing.T) {
	setTestHookBinary(t)
	lifecycle := lifecycleExec("true")
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: "worker", Image: "busybox:1.36", Lifecycle: lifecycle}},
		}}},
	}
	out, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertContains(t, string(out), "ExecStop=-"+testHookBinary+" hook prestop\n")
	assertContains(t, string(out), "TimeoutStopSec=45\n")

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "task", Image: "busybox:1.36", Lifecycle: lifecycle}},
			}}}},
		},
	}
	out, err = quadlet.CronContainer("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "ExecStop=-"+testHookBinary+" hook prestop\n")
	assertContains(t, string(out), "TimeoutStopSec=45\n")
}
