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

func capabilities(add, drop []string) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{
			Add:  capabilityList(add),
			Drop: capabilityList(drop),
		},
	}
}

func capabilityList(values []string) []corev1.Capability {
	if values == nil {
		return nil
	}
	list := make([]corev1.Capability, 0, len(values))
	for _, value := range values {
		list = append(list, corev1.Capability(value))
	}
	return list
}

func TestContainerCapabilitiesAddOnly(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Containers[0].SecurityContext = capabilities([]string{"NET_ADMIN"}, nil)

	out := mustContainer(t, pod, "")
	assertContains(t, out, "AddCapability=NET_ADMIN\n")
	assertNotContains(t, out, "DropCapability=")
}

func TestContainerCapabilitiesDropOnly(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Containers[0].SecurityContext = capabilities(nil, []string{"ALL"})

	out := mustContainer(t, pod, "")
	assertContains(t, out, "DropCapability=ALL\n")
	assertNotContains(t, out, "AddCapability=")
}

func TestContainerCapabilitiesDropAllThenAddOne(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Containers[0].SecurityContext = capabilities([]string{"NET_BIND_SERVICE"}, []string{"ALL"})

	out := mustContainer(t, pod, "")
	drop := strings.Index(out, "DropCapability=ALL\n")
	add := strings.Index(out, "AddCapability=NET_BIND_SERVICE\n")
	if drop < 0 || add < 0 {
		t.Fatalf("drop ALL and add NET_BIND_SERVICE were not both rendered:\n%s", out)
	}
	if drop > add {
		t.Fatalf("AddCapability was rendered before DropCapability; podman applies them in line order:\n%s", out)
	}
}

func TestContainerCapabilitiesAcceptCAPPrefix(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	pod.Spec.Containers[0].SecurityContext = capabilities([]string{"CAP_NET_ADMIN"}, []string{"CAP_CHOWN"})

	out := mustContainer(t, pod, "")
	assertContains(t, out, "AddCapability=CAP_NET_ADMIN\n")
	assertContains(t, out, "DropCapability=CAP_CHOWN\n")
}

func TestInitContainerCapabilities(t *testing.T) {
	pod := initPod(corev1.Container{Name: "prepare", Image: "busybox:1.36"})
	pod.Spec.InitContainers[0].SecurityContext = capabilities([]string{"NET_ADMIN"}, []string{"ALL"})

	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	initOut := string(files["default_demo_prepare.container"])
	assertContains(t, initOut, "DropCapability=ALL\n")
	assertContains(t, initOut, "AddCapability=NET_ADMIN\n")

	appOut := string(files["default_demo_demo-app.container"])
	assertNotContains(t, appOut, "AddCapability=")
	assertNotContains(t, appOut, "DropCapability=")
}

func TestPodShapeMemberCapabilities(t *testing.T) {
	pod := multiPod()
	pod.Spec.Containers[0].SecurityContext = capabilities([]string{"NET_ADMIN"}, nil)
	pod.Spec.Containers[1].SecurityContext = capabilities(nil, []string{"ALL"})

	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	webOut := string(files["default_multi_web.container"])
	assertContains(t, webOut, "AddCapability=NET_ADMIN\n")
	assertNotContains(t, webOut, "DropCapability=")

	sidecarOut := string(files["default_multi_sidecar.container"])
	assertContains(t, sidecarOut, "DropCapability=ALL\n")
	assertNotContains(t, sidecarOut, "AddCapability=")
}

func TestDeploymentTemplateCapabilities(t *testing.T) {
	pod := deploymentOwnedPod(nil)
	pod.Spec.Containers[0].SecurityContext = capabilities([]string{"NET_ADMIN"}, nil)

	out, err := quadlet.Container("app-0", pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	assertContains(t, string(out), "AddCapability=NET_ADMIN\n")
}

func TestJobTemplateCapabilities(t *testing.T) {
	app := demoApp()
	app.SecurityContext = capabilities([]string{"NET_ADMIN"}, []string{"ALL"})
	job := batchJobWithContainers(corev1.RestartPolicyNever, nil, app)

	files, err := quadlet.JobUnits("batch", job, "", nil, "")
	if err != nil {
		t.Fatalf("JobUnits: %v", err)
	}
	out := string(files["demo_batch__job.container"])
	assertContains(t, out, "DropCapability=ALL\n")
	assertContains(t, out, "AddCapability=NET_ADMIN\n")
}

func TestCronJobTemplateCapabilities(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:            "task",
						Image:           "busybox:1.36",
						SecurityContext: capabilities([]string{"NET_BIND_SERVICE"}, []string{"ALL"}),
					}},
				}},
			}},
		},
	}

	files, err := quadlet.CronJobUnits("nightly", cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronJobUnits: %v", err)
	}
	out := string(files["default_nightly__cron.container"])
	assertContains(t, out, "DropCapability=ALL\n")
	assertContains(t, out, "AddCapability=NET_BIND_SERVICE\n")
}

func TestContainerWithoutCapabilitiesRendersUnchanged(t *testing.T) {
	plain := simplePod("default", "app", "myimage")
	plainOut, err := quadlet.Container(plain.Name, plain, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}

	emptyCaps := simplePod("default", "app", "myimage")
	emptyCaps.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{},
	}
	emptyOut, err := quadlet.Container(emptyCaps.Name, emptyCaps, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container with empty capabilities: %v", err)
	}

	if !bytes.Equal(plainOut, emptyOut) {
		t.Fatalf("empty capabilities changed the rendered container:\nplain:\n%s\nempty:\n%s", plainOut, emptyOut)
	}
	if got, want := labelValue(string(emptyOut), quadlet.TemplateHashLabel), labelValue(string(plainOut), quadlet.TemplateHashLabel); got != want {
		t.Fatalf("empty capabilities changed the template hash from %q to %q", want, got)
	}

	again, err := quadlet.Container(plain.Name, plain.DeepCopy(), "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container second render: %v", err)
	}
	if !bytes.Equal(plainOut, again) {
		t.Fatalf("rendering the same pod twice changed the unit:\nfirst:\n%s\nsecond:\n%s", plainOut, again)
	}
}

func TestContainerCapabilitiesRenderValidation(t *testing.T) {
	for _, value := range []string{
		"NOT_A_CAPABILITY",
		"net_admin",
		"NET ADMIN",
		"NET\nADMIN",
		"NET=ADMIN",
		"CAP_ALL",
	} {
		t.Run(value, func(t *testing.T) {
			pod := simplePod("default", "app", "myimage")
			pod.Spec.Containers[0].SecurityContext = capabilities([]string{value}, nil)
			if _, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil); err == nil {
				t.Fatalf("capability %q was rendered without an error", value)
			}
		})
	}
}

func TestHostAccessReasonsCapabilities(t *testing.T) {
	cases := []struct {
		name       string
		add        []string
		drop       []string
		init       bool
		wantReason string
	}{
		{name: "baseline", add: []string{"CHOWN"}},
		{name: "baseline with CAP prefix", add: []string{"CAP_NET_BIND_SERVICE"}},
		{name: "drop only", drop: []string{"ALL"}},
		{name: "drop all add baseline", add: []string{"NET_BIND_SERVICE"}, drop: []string{"ALL"}},
		{
			name:       "outside baseline",
			add:        []string{"NET_ADMIN"},
			wantReason: "spec.containers[0].securityContext.capabilities.add[NET_ADMIN]",
		},
		{
			name:       "outside baseline with CAP prefix",
			add:        []string{"CAP_NET_ADMIN"},
			wantReason: "spec.containers[0].securityContext.capabilities.add[CAP_NET_ADMIN]",
		},
		{
			name:       "ALL",
			add:        []string{"ALL"},
			wantReason: "spec.containers[0].securityContext.capabilities.add[ALL]",
		},
		{
			name:       "init container",
			init:       true,
			add:        []string{"SYS_PTRACE"},
			wantReason: "spec.initContainers[0].securityContext.capabilities.add[SYS_PTRACE]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "myimage")
			container := &pod.Spec.Containers[0]
			if tc.init {
				pod.Spec.InitContainers = []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}}
				container = &pod.Spec.InitContainers[0]
			}
			container.SecurityContext = capabilities(tc.add, tc.drop)

			reasons := quadlet.HostAccessReasons(pod.Spec, nil)
			if tc.wantReason == "" {
				if len(reasons) != 0 {
					t.Fatalf("HostAccessReasons = %v, want none", reasons)
				}
				return
			}
			if len(reasons) != 1 || reasons[0] != tc.wantReason {
				t.Fatalf("HostAccessReasons = %v, want [%q]", reasons, tc.wantReason)
			}
		})
	}
}

func TestHostAccessReasonsCapabilitiesDoNotDelegateHostNetwork(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers: []corev1.Container{{
				Name:            "app",
				Image:           "myimage",
				SecurityContext: capabilities([]string{"NET_ADMIN"}, nil),
			}},
		},
	}
	reasons := quadlet.HostAccessReasons(pod.Spec, nil)
	want := []string{
		"spec.containers[0].securityContext.capabilities.add[NET_ADMIN]",
		"spec.hostNetwork",
	}
	if strings.Join(reasons, ",") != strings.Join(want, ",") {
		t.Fatalf("HostAccessReasons = %v, want %v", reasons, want)
	}
}

func TestAllowPrivilegeEscalationFalseRendersNoNewPrivileges(t *testing.T) {
	pod := simplePod("default", "app", "myimage")
	sc := capabilities(nil, []string{"ALL"})
	sc.AllowPrivilegeEscalation = boolPtr(false)
	pod.Spec.Containers[0].SecurityContext = sc
	out := mustContainer(t, pod, "")
	assertContains(t, out, "NoNewPrivileges=true\n")
	assertContains(t, out, "DropCapability=ALL\n")

	for _, v := range []*bool{nil, boolPtr(true)} {
		other := simplePod("default", "app", "myimage")
		other.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: v}
		assertNotContains(t, mustContainer(t, other, ""), "NoNewPrivileges")
	}
}

func TestAllowPrivilegeEscalationFalseInitContainer(t *testing.T) {
	pod := initPod(corev1.Container{Name: "prepare", Image: "busybox:1.36"})
	pod.Spec.InitContainers[0].SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: boolPtr(false)}
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	assertContains(t, string(files["default_demo_prepare.container"]), "NoNewPrivileges=true\n")
	assertNotContains(t, string(files["default_demo_demo-app.container"]), "NoNewPrivileges")
}

func TestAllowPrivilegeEscalationFalseConflicts(t *testing.T) {
	privileged := corev1.Container{Name: "c", Image: "i", SecurityContext: &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false), Privileged: boolPtr(true)}}
	if err := quadlet.ValidateContainerCapabilities("spec.containers[0]", privileged); err == nil ||
		!strings.Contains(err.Error(), "spec.containers[0].securityContext: Invalid value: cannot set `allowPrivilegeEscalation` to false and `privileged` to true") {
		t.Fatalf("privileged: err = %v", err)
	}
	sysAdmin := corev1.Container{Name: "c", Image: "i", SecurityContext: capabilities([]string{"CAP_SYS_ADMIN"}, nil)}
	sysAdmin.SecurityContext.AllowPrivilegeEscalation = boolPtr(false)
	if err := quadlet.ValidateContainerCapabilities("", sysAdmin); err == nil || !strings.Contains(err.Error(), "CAP_SYS_ADMIN") {
		t.Fatalf("SYS_ADMIN: err = %v", err)
	}
	ok := corev1.Container{Name: "c", Image: "i", SecurityContext: capabilities([]string{"NET_BIND_SERVICE"}, []string{"ALL"})}
	ok.SecurityContext.AllowPrivilegeEscalation = boolPtr(false)
	if err := quadlet.ValidateContainerCapabilities("", ok); err != nil {
		t.Fatalf("valid combination rejected: %v", err)
	}
}
