package quadlet_test

import (
	"bytes"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func selinuxPod(name string, opts *corev1.SELinuxOptions) *corev1.Pod {
	pod := simplePod("default", name, "myimage")
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{SELinuxOptions: opts}
	return pod
}

func TestContainerSELinuxTypeOnly(t *testing.T) {
	pod := selinuxPod("app", &corev1.SELinuxOptions{Type: "container_logreader_t"})
	out := mustContainer(t, pod, "")
	assertContains(t, out, "SecurityLabelType=container_logreader_t\n")
	assertNotContains(t, out, "SecurityLabelLevel=")
	assertNotContains(t, out, "label=user:")
	assertNotContains(t, out, "label=role:")
}

func TestContainerSELinuxLevelOnly(t *testing.T) {
	pod := selinuxPod("app", &corev1.SELinuxOptions{Level: "s0-s0:c0.c1023"})
	out := mustContainer(t, pod, "")
	assertContains(t, out, "SecurityLabelLevel=s0-s0:c0.c1023\n")
	assertNotContains(t, out, "SecurityLabelType=")
}

func TestContainerSELinuxUserAndRole(t *testing.T) {
	pod := selinuxPod("app", &corev1.SELinuxOptions{
		User: "system_u",
		Role: "object_r",
	})
	out := mustContainer(t, pod, "")
	assertContains(t, out, "PodmanArgs=--security-opt label=user:system_u\n")
	assertContains(t, out, "PodmanArgs=--security-opt label=role:object_r\n")
	assertNotContains(t, out, "SecurityLabelType=")
	assertNotContains(t, out, "SecurityLabelLevel=")
}

func TestPodSELinuxOptions(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{
			Type:  "container_t",
			Level: "s0:c1,c2",
			User:  "system_u",
			Role:  "system_r",
		},
	}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "SecurityLabelType=container_t\n")
	assertContains(t, out, "SecurityLabelLevel=s0:c1,c2\n")
	assertContains(t, out, "PodmanArgs=--security-opt label=user:system_u\n")
	assertContains(t, out, "PodmanArgs=--security-opt label=role:system_r\n")
}

func TestSELinuxContainerOverridesPodFieldByField(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{
			Type:  "container_t",
			Level: "s0:c1,c2",
			User:  "system_u",
			Role:  "object_r",
		},
	}
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{
			Type: "container_logreader_t",
		},
	}
	out := mustContainer(t, pod, "")
	assertContains(t, out, "SecurityLabelType=container_logreader_t\n")
	assertContains(t, out, "SecurityLabelLevel=s0:c1,c2\n")
	assertContains(t, out, "PodmanArgs=--security-opt label=user:system_u\n")
	assertContains(t, out, "PodmanArgs=--security-opt label=role:object_r\n")
	assertNotContains(t, out, "SecurityLabelType=container_t\n")
}

func TestInitContainerSELinuxOptions(t *testing.T) {
	pod := initPod(corev1.Container{Name: "prepare", Image: "busybox:1.36"})
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Level: "s0"},
	}
	pod.Spec.InitContainers[0].SecurityContext = &corev1.SecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Type: "container_init_t"},
	}
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	initOut := string(files["default_demo_prepare.container"])
	assertContains(t, initOut, "SecurityLabelType=container_init_t\n")
	assertContains(t, initOut, "SecurityLabelLevel=s0\n")

	appOut := string(files["default_demo_demo-app.container"])
	assertContains(t, appOut, "SecurityLabelLevel=s0\n")
	assertNotContains(t, appOut, "SecurityLabelType=")
}

func TestContainerWithoutSELinuxOptionsRendersUnchanged(t *testing.T) {
	plain := simplePod("default", "app", "myimage")
	plainOut, err := quadlet.Container(plain.Name, plain, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}

	emptyOpts := simplePod("default", "app", "myimage")
	emptyOpts.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{},
	}
	emptyOpts.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{},
	}
	emptyOut, err := quadlet.Container(emptyOpts.Name, emptyOpts, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container with empty SELinuxOptions: %v", err)
	}
	if !bytes.Equal(plainOut, emptyOut) {
		t.Fatalf("empty SELinuxOptions changed the rendered container:\nplain:\n%s\nempty:\n%s", plainOut, emptyOut)
	}
	if got, want := labelValue(string(emptyOut), quadlet.TemplateHashLabel), labelValue(string(plainOut), quadlet.TemplateHashLabel); got != want {
		t.Fatalf("empty SELinuxOptions changed the template hash from %q to %q", want, got)
	}
	if strings.Contains(string(plainOut), "SecurityLabel") || strings.Contains(string(plainOut), "label=user:") || strings.Contains(string(plainOut), "label=role:") {
		t.Fatalf("plain container rendered SELinux options:\n%s", plainOut)
	}
}

func TestJobAndCronJobSELinuxOptions(t *testing.T) {
	app := demoApp()
	app.SecurityContext = &corev1.SecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Type: "container_logreader_t"},
	}
	job := batchJobWithContainers(corev1.RestartPolicyNever, nil, app)
	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	assertContains(t, string(files["demo_batch__job.container"]), "SecurityLabelType=container_logreader_t\n")

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{app},
				}},
			}},
		},
	}
	cjFiles, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	assertContains(t, string(cjFiles["default_nightly__cron.container"]), "SecurityLabelType=container_logreader_t\n")
}

func TestSELinuxOptionsValidation(t *testing.T) {
	good := []corev1.SELinuxOptions{
		{User: "system_u", Role: "object_r", Type: "container_t", Level: "s0"},
		{Type: "container_logreader_t", Level: "s0:c1,c2"},
		{Type: "container_init_t", Level: "s0-s0:c0.c1023"},
		{User: "user.name_1", Role: "role_2", Type: "type.3", Level: "s1:c0,c1-s2:c2.c3"},
		{Type: strings.Repeat("a", 256), Level: strings.Repeat("0", 256)},
	}
	for _, opts := range good {
		c := corev1.Container{Name: "c", Image: "i", SecurityContext: &corev1.SecurityContext{SELinuxOptions: &opts}}
		if err := quadlet.ValidateContainerCapabilities("spec.containers[0]", c); err != nil {
			t.Errorf("valid seLinuxOptions %+v rejected: %v", opts, err)
		}
	}

	badValues := []string{
		"bad value", "bad\tvalue", "bad\nvalue", "bad=value", "bad\"value",
		"bad'value", "bad%value", "bad$value", "bad\\value", "bad/value",
		"bad:value", "bad,value", strings.Repeat("a", 257),
	}
	for _, field := range []string{"user", "role", "type"} {
		for _, value := range badValues {
			opts := &corev1.SELinuxOptions{}
			switch field {
			case "user":
				opts.User = value
			case "role":
				opts.Role = value
			case "type":
				opts.Type = value
			}
			c := corev1.Container{Name: "c", Image: "i", SecurityContext: &corev1.SecurityContext{SELinuxOptions: opts}}
			err := quadlet.ValidateContainerCapabilities("spec.containers[0]", c)
			if err == nil {
				t.Errorf("%s %q was accepted", field, value)
				continue
			}
			wantField := "spec.containers[0].securityContext.seLinuxOptions." + field
			if !strings.Contains(err.Error(), wantField) || !strings.Contains(err.Error(), "Invalid value") {
				t.Errorf("%s %q: error = %q, want field %q and Invalid value", field, value, err, wantField)
			}
		}
	}
	// Level permits : , and - but not whitespace, quotes, =, %, $ or backslash.
	for _, value := range []string{"s0 c1", "s0\nc1", "s0=c1", "s0\"c1", "s0'c1", "s0%c1", "s0$c1", `s0\c1`, strings.Repeat("0", 257)} {
		c := corev1.Container{Name: "c", Image: "i", SecurityContext: &corev1.SecurityContext{
			SELinuxOptions: &corev1.SELinuxOptions{Level: value},
		}}
		err := quadlet.ValidateContainerCapabilities("spec.containers[0]", c)
		if err == nil {
			t.Errorf("level %q was accepted", value)
			continue
		}
		wantField := "spec.containers[0].securityContext.seLinuxOptions.level"
		if !strings.Contains(err.Error(), wantField) || !strings.Contains(err.Error(), "Invalid value") {
			t.Errorf("level %q: error = %q, want field %q and Invalid value", value, err, wantField)
		}
	}
}

func TestSELinuxPodLevelRenderValidation(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Type: "bad value"},
	}
	_, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "securityContext.seLinuxOptions.type") {
		t.Fatalf("err = %v, want pod-level seLinuxOptions.type field path", err)
	}
}
