package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func batchJobWithContainers(restart corev1.RestartPolicy, init []corev1.Container, app corev1.Container) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "demo"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "demo-app"}},
			Spec: corev1.PodSpec{
				RestartPolicy:  restart,
				InitContainers: init,
				Containers:     []corev1.Container{app},
			},
		}},
	}
}

func plainInit(name string) corev1.Container {
	return corev1.Container{Name: name, Image: "busybox:1.36", Command: []string{"sh", "-c", "echo prepare"}}
}

func nativeSidecar(name string) corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	return corev1.Container{Name: name, Image: "envoy:1.31", RestartPolicy: &always}
}

func demoApp() corev1.Container {
	return corev1.Container{Name: "app", Image: "example.com/demo-app:1", Command: []string{"sh", "-c", "echo done"}}
}

func TestJobUnitsPlainInit(t *testing.T) {
	job := batchJobWithContainers(corev1.RestartPolicyNever, []corev1.Container{plainInit("prepare")}, demoApp())
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("expected .pod, one init and the app unit, got %d: %v", len(files), keys(files))
	}

	podOut := string(files["demo_batch__jobpod.pod"])
	for _, want := range []string{
		"PodName=demo_batch__jobpod",
		"PodmanArgs=--exit-policy=continue",
		"Network=q8s-demo.network",
		"PodmanArgs=--label=io.kubernetes.job.name=batch",
		"PodmanArgs=--label=io.kubernetes.pod.namespace=demo",
	} {
		assertContains(t, podOut, want)
	}

	initOut := string(files["demo_batch__jobpod_prepare.container"])
	for _, want := range []string{
		"ContainerName=demo_batch__jobpod_prepare",
		"Pod=demo_batch__jobpod.pod",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"Restart=no",
		"ExecStartPost=/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} start --no-block demo_batch__job.service'",
		"ExecStopPost=-/bin/sh -c 'test \"$${EXIT_STATUS}\" = 0 || exec systemctl $${MANAGERPID:+--user} stop --no-block demo_batch__jobpod-pod.service'",
	} {
		assertContains(t, initOut, want)
	}

	appOut := string(files["demo_batch__job.container"])
	for _, want := range []string{
		"ContainerName=demo_batch__job",
		"Pod=demo_batch__jobpod.pod",
		"Description=Job demo/batch",
		"Requires=demo_batch__jobpod_prepare.service",
		"After=demo_batch__jobpod_prepare.service",
		"Restart=no",
		"ExecStopPost=-/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} stop --no-block demo_batch__jobpod-pod.service'",
		"Label=io.kubernetes.job.name=batch",
	} {
		assertContains(t, appOut, want)
	}
	for _, unwanted := range []string{"Network=", "NetworkAlias=", "PublishPort=", "UserNS=", "WantedBy="} {
		assertNotContains(t, appOut, unwanted)
	}
}

func TestJobUnitsNativeSidecar(t *testing.T) {
	job := batchJobWithContainers(corev1.RestartPolicyNever, []corev1.Container{nativeSidecar("proxy")}, demoApp())
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}

	sidecarOut := string(files["demo_batch__jobpod_proxy.container"])
	for _, want := range []string{
		"ContainerName=demo_batch__jobpod_proxy",
		"SuccessExitStatus=137 143",
		"Restart=always",
		"RestartSec=5",
	} {
		assertContains(t, sidecarOut, want)
	}
	assertNotContains(t, sidecarOut, "Type=oneshot")
	assertNotContains(t, sidecarOut, "RemainAfterExit=yes")

	appOut := string(files["demo_batch__job.container"])
	for _, want := range []string{
		"ContainerName=demo_batch__job",
		"Wants=demo_batch__jobpod_proxy.service",
		"After=demo_batch__jobpod_proxy.service",
		"ExecStopPost=-/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} stop --no-block demo_batch__jobpod-pod.service'",
	} {
		assertContains(t, appOut, want)
	}
	assertNotContains(t, appOut, "Requires=demo_batch__jobpod_proxy.service")

	// No member of a Job pod is installed: an init or sidecar unit started at
	// boot would pull in the pod and, through its Wants=, run the Job again.
	for _, content := range files {
		assertNotContains(t, string(content), "WantedBy=")
	}
}

func TestJobInitRestartPolicyNeverVsOnFailure(t *testing.T) {
	never := batchJobWithContainers(corev1.RestartPolicyNever, []corev1.Container{plainInit("prepare")}, demoApp())
	neverFiles, err := quadlet.JobUnits("batch", never, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits Never: %v", err)
	}
	neverOut := string(neverFiles["demo_batch__jobpod_prepare.container"])
	assertContains(t, neverOut, "Restart=no")
	assertContains(t, neverOut, "ExecStopPost=-/bin/sh -c 'test \"$${EXIT_STATUS}\" = 0")
	assertNotContains(t, neverOut, "Restart=on-failure")

	retry := batchJobWithContainers(corev1.RestartPolicyOnFailure, []corev1.Container{plainInit("prepare")}, demoApp())
	retryFiles, err := quadlet.JobUnits("batch", retry, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits OnFailure: %v", err)
	}
	retryOut := string(retryFiles["demo_batch__jobpod_prepare.container"])
	assertContains(t, retryOut, "Restart=on-failure")
	assertNotContains(t, retryOut, "ExecStopPost=")

	retryAgain := batchJobWithContainers(corev1.RestartPolicyAlways, []corev1.Container{plainInit("prepare")}, demoApp())
	retryAgainFiles, err := quadlet.JobUnits("batch", retryAgain, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits Always: %v", err)
	}
	assertContains(t, string(retryAgainFiles["demo_batch__jobpod_prepare.container"]), "Restart=on-failure")
}

func TestCronJobUnitsWithInit(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "demo"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{plainInit("prepare")},
					Containers:     []corev1.Container{demoApp()},
				}},
			}},
		},
	}
	files, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	for _, name := range []string{
		"demo_nightly__cronpod.pod",
		"demo_nightly__cronpod_prepare.container",
		"demo_nightly__cron.container",
	} {
		if _, ok := files[name]; !ok {
			t.Fatalf("missing %s: %v", name, keys(files))
		}
	}
	appOut := string(files["demo_nightly__cron.container"])
	for _, want := range []string{
		"ContainerName=demo_nightly__cron",
		"Pod=demo_nightly__cronpod.pod",
		"Description=CronJob demo/nightly",
		"Requires=demo_nightly__cronpod_prepare.service",
		"Restart=no",
		"ExecStopPost=-/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} stop --no-block demo_nightly__cronpod-pod.service'",
		"Label=io.kubernetes.cronjob.name=nightly",
	} {
		assertContains(t, appOut, want)
	}

	plainCron := cj.DeepCopy()
	plainCron.Spec.JobTemplate.Spec.Template.Spec.InitContainers = nil
	timer, err := quadlet.CronTimer("nightly", cj)
	if err != nil {
		t.Fatalf("CronTimer: %v", err)
	}
	plainTimer, err := quadlet.CronTimer("nightly", plainCron)
	if err != nil {
		t.Fatalf("CronTimer without init: %v", err)
	}
	if string(timer) != string(plainTimer) {
		t.Fatalf("init containers changed the timer:\nwith init:\n%s\nwithout:\n%s", timer, plainTimer)
	}
	assertContains(t, string(timer), "Description=Timer for CronJob demo/nightly")
	assertContains(t, string(timer), "WantedBy=timers.target")
}

func TestJobAndCronJobUnitsWithoutInitAreUnchanged(t *testing.T) {
	job := batchJobWithContainers(corev1.RestartPolicyNever, nil, demoApp())
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	legacy, err := quadlet.JobContainer("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	if len(files) != 1 || string(files["demo_batch__job.container"]) != string(legacy) {
		t.Fatalf("JobUnits without init changed the Job unit:\n%s", files["demo_batch__job.container"])
	}

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "demo"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{demoApp()},
				}},
			}},
		},
	}
	cronFiles, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	cronLegacy, err := quadlet.CronContainer("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	if len(cronFiles) != 1 || string(cronFiles["demo_nightly__cron.container"]) != string(cronLegacy) {
		t.Fatalf("CronJobUnits without init changed the CronJob unit:\n%s", cronFiles["demo_nightly__cron.container"])
	}
}

func TestGeneratedNamesCoverJobAndCronJobPodShape(t *testing.T) {
	job := batchJobWithContainers(corev1.RestartPolicyNever,
		[]corev1.Container{plainInit("prepare"), nativeSidecar("proxy")}, demoApp())
	set := generatedNameSet(t, job)
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	for filename, content := range files {
		if strings.HasSuffix(filename, ".pod") {
			wantGeneratedName(t, set, filename)
			wantGeneratedName(t, set, strings.TrimSuffix(filename, ".pod")+"-pod.service")
		} else if strings.HasSuffix(filename, ".container") {
			wantGeneratedName(t, set, strings.TrimSuffix(filename, ".container")+".service")
		}
		for _, name := range containerNames(t, content) {
			wantGeneratedName(t, set, name)
		}
	}

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "demo"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{plainInit("prepare")},
					Containers:     []corev1.Container{demoApp()},
				}},
			}},
		},
	}
	set = generatedNameSet(t, cj)
	files, err = quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	for filename, content := range files {
		if strings.HasSuffix(filename, ".pod") {
			wantGeneratedName(t, set, filename)
			wantGeneratedName(t, set, strings.TrimSuffix(filename, ".pod")+"-pod.service")
		} else if strings.HasSuffix(filename, ".container") {
			wantGeneratedName(t, set, strings.TrimSuffix(filename, ".container")+".service")
		}
		for _, name := range containerNames(t, content) {
			wantGeneratedName(t, set, name)
		}
	}
}

func TestCronJobSidecarSuccessExitStatus(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "demo"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{nativeSidecar("proxy")},
					Containers:     []corev1.Container{demoApp()},
				}},
			}},
		},
	}
	files, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	assertContains(t, string(files["demo_nightly__cronpod_proxy.container"]), "SuccessExitStatus=137 143")
}

func TestPodSidecarKeepsFailureExitStatus(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "demo"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{nativeSidecar("proxy")},
			Containers:     []corev1.Container{demoApp()},
		},
	}
	files, err := quadlet.PodUnits("demo", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	sidecarOut := string(files["demo_demo_proxy.container"])
	assertContains(t, sidecarOut, "Restart=always")
	assertNotContains(t, sidecarOut, "SuccessExitStatus=")
}
