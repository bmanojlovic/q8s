package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func int64Ptr(v int64) *int64 { return &v }

func TestContainerStopTimeoutRendering(t *testing.T) {
	for _, tc := range []struct {
		name        string
		grace       *int64
		wantArg     string
		wantSystemd string
	}{
		{"default", nil, "PodmanArgs=--stop-timeout=30\n", "TimeoutStopSec=45\n"},
		{"260", int64Ptr(260), "PodmanArgs=--stop-timeout=260\n", "TimeoutStopSec=275\n"},
		{"zero", int64Ptr(0), "PodmanArgs=--stop-timeout=0\n", "TimeoutStopSec=15\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "busybox:1.36")
			pod.Spec.TerminationGracePeriodSeconds = tc.grace
			out := mustContainer(t, pod, "")
			assertContains(t, out, tc.wantArg)
			assertContains(t, out, tc.wantSystemd)
		})
	}
}

func TestPreStopHookWritesOneTimeoutStopSec(t *testing.T) {
	if err := quadlet.SetHookBinary("/usr/local/bin/q8s"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { quadlet.SetHookBinary("") })
	pod := simplePod("default", "app", "busybox:1.36")
	grace := int64(20)
	pod.Spec.TerminationGracePeriodSeconds = &grace
	pod.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
	}
	out := mustContainer(t, pod, "")
	if got := strings.Count(out, "TimeoutStopSec="); got != 1 {
		t.Fatalf("TimeoutStopSec lines = %d, want 1:\n%s", got, out)
	}
	assertContains(t, out, "TimeoutStopSec=35\n")
	assertContains(t, out, "PodmanArgs=--stop-timeout=20\n")
}

func TestStopTimeoutOnAppAndSidecarOnly(t *testing.T) {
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
	initOut := string(files["default_multi_init.container"])
	assertNotContains(t, initOut, "PodmanArgs=--stop-timeout=")
	assertNotContains(t, initOut, "TimeoutStopSec=")
	for _, name := range []string{"default_multi_sidecar.container", "default_multi_app.container"} {
		out := string(files[name])
		assertContains(t, out, "PodmanArgs=--stop-timeout=30\n")
		assertContains(t, out, "TimeoutStopSec=45\n")
	}
	assertContains(t, string(files["default_multi.pod"]), "[Service]\nTimeoutStopSec=45\n")

	// Ephemeral containers do not get a unit file or stop timeout lines.
	pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox:1.36"},
	}}
	files, err = quadlet.PodUnits("multi", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits with ephemeral: %v", err)
	}
	if _, ok := files["default_multi_debug.container"]; ok {
		t.Fatal("ephemeral container rendered a quadlet unit")
	}
	for name, content := range files {
		if strings.HasSuffix(name, ".container") {
			assertNotContains(t, string(content), "name=debug")
		}
	}
}

func TestJobAndCronJobStopTimeout(t *testing.T) {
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
	assertContains(t, string(out), "PodmanArgs=--stop-timeout=30\n")
	assertContains(t, string(out), "TimeoutStopSec=45\n")

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy:                 corev1.RestartPolicyNever,
				TerminationGracePeriodSeconds: int64Ptr(260),
				Containers:                    []corev1.Container{{Name: "task", Image: "busybox:1.36"}},
			}}}},
		},
	}
	out, err = quadlet.CronContainer("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertContains(t, string(out), "PodmanArgs=--stop-timeout=260\n")
	assertContains(t, string(out), "TimeoutStopSec=275\n")
}

func TestTemplateHashStopTimeoutCompatibility(t *testing.T) {
	base := simplePod("default", "web-0", "nginx:1.0")
	base.OwnerReferences = []metav1.OwnerReference{{Kind: "Deployment", Name: "web", APIVersion: "apps/v1"}}
	defaultHash := labelValue(mustContainer(t, base, ""), quadlet.TemplateHashLabel)
	if defaultHash != "bba15b421255" {
		t.Fatalf("default-grace hash = %q, want pre-change golden bba15b421255", defaultHash)
	}

	explicit := base.DeepCopy()
	explicit.Spec.TerminationGracePeriodSeconds = int64Ptr(30)
	if got := labelValue(mustContainer(t, explicit, ""), quadlet.TemplateHashLabel); got != defaultHash {
		t.Fatalf("explicit grace 30 hash = %q, want unset hash %q", got, defaultHash)
	}

	changed := base.DeepCopy()
	changed.Spec.TerminationGracePeriodSeconds = int64Ptr(260)
	if got := labelValue(mustContainer(t, changed, ""), quadlet.TemplateHashLabel); got == defaultHash {
		t.Fatalf("grace 260 kept default hash %q", got)
	}

	zero := base.DeepCopy()
	zero.Spec.TerminationGracePeriodSeconds = int64Ptr(0)
	if got := labelValue(mustContainer(t, zero, ""), quadlet.TemplateHashLabel); got == defaultHash {
		t.Fatalf("grace 0 kept default hash %q", got)
	}
}

func TestPreStopUpgradeIsStopTimeoutOnly(t *testing.T) {
	if err := quadlet.SetHookBinary("/usr/local/bin/q8s"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { quadlet.SetHookBinary("") })
	pod := simplePod("default", "app", "busybox:1.36")
	pod.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
	}
	newContent := mustContainer(t, pod, "")
	oldContent := strings.Replace(newContent, "PodmanArgs=--stop-timeout=30\n", "", 1)
	oldContent = strings.Replace(oldContent, "Label=q8s.io/template-hash="+labelValue(newContent, quadlet.TemplateHashLabel),
		"Label=q8s.io/template-hash=0123456789ab", 1)
	if oldContent == newContent {
		t.Fatal("failed to build old preStop unit")
	}
	if !quadlet.StopTimeoutOnly([]byte(oldContent), []byte(newContent)) {
		t.Fatalf("preStop upgrade not stop-timeout-only\nold:\n%s\nnew:\n%s", oldContent, newContent)
	}
	if !quadlet.StopTimeoutOnly([]byte(newContent), []byte(oldContent)) {
		t.Fatal("StopTimeoutOnly is not symmetric")
	}
}

func TestStopTimeoutOnly(t *testing.T) {
	const base = "[Container]\nImage=example.com/app:1\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n\n[Service]\nRestart=always\n"
	withStops := "[Container]\nImage=example.com/app:1\nPodmanArgs=--stop-timeout=30\nLabel=q8s.io/template-hash=bbbbbbbbbbbb\n\n[Service]\nRestart=always\nTimeoutStopSec=45\n"
	podNoService := "[Pod]\nPodName=example_pod\nPodmanArgs=--label=q8s.io/template-hash=aaaaaaaaaaaa\n"
	podWithService := "[Pod]\nPodName=example_pod\nPodmanArgs=--label=q8s.io/template-hash=bbbbbbbbbbbb\n\n[Service]\nTimeoutStopSec=45\n"
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{"added", base, withStops, true},
		{"removed", withStops, base, true},
		{"value changed", strings.Replace(withStops, "--stop-timeout=30", "--stop-timeout=60", 1), withStops, true},
		{"pod added service", podNoService, podWithService, true},
		{"image changed", strings.Replace(withStops, "example.com/app:1", "example.com/app:2", 1), withStops, false},
		{"other service line changed", strings.Replace(withStops, "Restart=always", "Restart=no", 1), withStops, false},
		{"host alias changed", strings.Replace(withStops, "Image=example.com/app:1", "Image=example.com/app:1\nAddHost=app.example.com:192.0.2.1", 1), withStops, false},
		{"identical", withStops, withStops, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quadlet.StopTimeoutOnly([]byte(tc.old), []byte(tc.new)); got != tc.want {
				t.Fatalf("StopTimeoutOnly = %v, want %v\nold:\n%s\nnew:\n%s", got, tc.want, tc.old, tc.new)
			}
		})
	}
}
