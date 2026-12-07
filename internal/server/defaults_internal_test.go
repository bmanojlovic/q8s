package server

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"q8s/internal/quadlet"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestPodDefaultsAreAppliedOnlyWhenUnset(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "demo-app"}},
		},
	}
	defaultPod(pod)
	spec := &pod.Spec
	if spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Fatalf("restartPolicy = %q", spec.RestartPolicy)
	}
	if spec.DNSPolicy != corev1.DNSClusterFirst {
		t.Fatalf("dnsPolicy = %q", spec.DNSPolicy)
	}
	if spec.TerminationGracePeriodSeconds == nil || *spec.TerminationGracePeriodSeconds != 30 {
		t.Fatalf("terminationGracePeriodSeconds = %v", spec.TerminationGracePeriodSeconds)
	}
	if spec.SchedulerName != corev1.DefaultSchedulerName {
		t.Fatalf("schedulerName = %q", spec.SchedulerName)
	}
	if spec.SecurityContext == nil {
		t.Fatal("securityContext was not defaulted")
	}
	if spec.EnableServiceLinks == nil || !*spec.EnableServiceLinks {
		t.Fatalf("enableServiceLinks = %v", spec.EnableServiceLinks)
	}
	c := spec.Containers[0]
	if c.TerminationMessagePath != "/dev/termination-log" || c.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Fatalf("termination message defaults = %q %q", c.TerminationMessagePath, c.TerminationMessagePolicy)
	}
	if c.ImagePullPolicy != "" {
		t.Fatalf("imagePullPolicy must stay unset (not defaulted by q8s), got %q", c.ImagePullPolicy)
	}

	// A second pass over the stored object must not change anything.
	again := pod.DeepCopy()
	defaultPod(again)
	if !reflect.DeepEqual(pod, again) {
		t.Fatalf("defaulting is not idempotent:\n%#v\n%#v", pod, again)
	}

	explicit := &corev1.Pod{Spec: corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		DNSPolicy:                     corev1.DNSDefault,
		TerminationGracePeriodSeconds: defaultPtr(int64(5)),
		SchedulerName:                 "custom-scheduler",
		SecurityContext:               &corev1.PodSecurityContext{RunAsUser: defaultPtr(int64(1000))},
		EnableServiceLinks:            defaultPtr(false),
		Containers: []corev1.Container{{
			Name:                     "app",
			Image:                    "demo-app:1",
			TerminationMessagePath:   "/tmp/term",
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			ImagePullPolicy:          corev1.PullNever,
			Ports:                    []corev1.ContainerPort{{ContainerPort: 8080, Protocol: corev1.ProtocolUDP}},
		}},
	}}
	defaultPod(explicit)
	got := explicit.Spec
	if got.RestartPolicy != corev1.RestartPolicyNever || got.DNSPolicy != corev1.DNSDefault ||
		*got.TerminationGracePeriodSeconds != 5 || got.SchedulerName != "custom-scheduler" ||
		*got.SecurityContext.RunAsUser != 1000 || *got.EnableServiceLinks {
		t.Fatalf("pod defaults overwrote explicit values: %#v", got)
	}
	c = got.Containers[0]
	if c.ImagePullPolicy != corev1.PullNever || c.TerminationMessagePath != "/tmp/term" ||
		c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError ||
		c.Ports[0].Protocol != corev1.ProtocolUDP {
		t.Fatalf("container defaults overwrote explicit values: %#v", c)
	}
}

func TestDeploymentDefaultsAreAppliedOnlyWhenUnset(t *testing.T) {
	dep := &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}},
			}},
		},
	}
	defaultDeployment(dep)
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 ||
		dep.Spec.RevisionHistoryLimit == nil || *dep.Spec.RevisionHistoryLimit != 10 ||
		dep.Spec.ProgressDeadlineSeconds == nil || *dep.Spec.ProgressDeadlineSeconds != 600 {
		t.Fatalf("deployment scalar defaults = %#v", dep.Spec)
	}
	if dep.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType ||
		dep.Spec.Strategy.RollingUpdate == nil ||
		dep.Spec.Strategy.RollingUpdate.MaxUnavailable.String() != "25%" ||
		dep.Spec.Strategy.RollingUpdate.MaxSurge.String() != "25%" {
		t.Fatalf("deployment strategy defaults = %#v", dep.Spec.Strategy)
	}
	if dep.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Fatalf("deployment template restartPolicy = %q", dep.Spec.Template.Spec.RestartPolicy)
	}

	recreate := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
		Replicas:                defaultPtr(int32(3)),
		RevisionHistoryLimit:    defaultPtr(int32(2)),
		ProgressDeadlineSeconds: defaultPtr(int32(30)),
		Strategy: appsv1.DeploymentStrategy{
			Type: appsv1.RecreateDeploymentStrategyType,
		},
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}},
		}},
	}}
	defaultDeployment(recreate)
	if *recreate.Spec.Replicas != 3 || *recreate.Spec.RevisionHistoryLimit != 2 || *recreate.Spec.ProgressDeadlineSeconds != 30 {
		t.Fatalf("deployment defaults overwrote explicit values: %#v", recreate.Spec)
	}
	if recreate.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || recreate.Spec.Strategy.RollingUpdate != nil {
		t.Fatalf("Recreate strategy was given rollingUpdate defaults: %#v", recreate.Spec.Strategy)
	}
}

func TestServiceDefaultsAreAppliedOnlyWhenUnset(t *testing.T) {
	svc := &corev1.Service{Spec: corev1.ServiceSpec{
		Ports: []corev1.ServicePort{{Name: "http", Port: 8080}},
	}}
	defaultService(svc)
	if svc.Spec.SessionAffinity != corev1.ServiceAffinityNone {
		t.Fatalf("sessionAffinity = %q", svc.Spec.SessionAffinity)
	}
	if svc.Spec.Ports[0].TargetPort != intstr.FromInt32(8080) {
		t.Fatalf("targetPort = %#v", svc.Spec.Ports[0].TargetPort)
	}
	if svc.Spec.InternalTrafficPolicy == nil || *svc.Spec.InternalTrafficPolicy != corev1.ServiceInternalTrafficPolicyCluster {
		t.Fatalf("internalTrafficPolicy = %v", svc.Spec.InternalTrafficPolicy)
	}
	if svc.Spec.IPFamilyPolicy == nil || *svc.Spec.IPFamilyPolicy != corev1.IPFamilyPolicySingleStack ||
		len(svc.Spec.IPFamilies) != 1 || svc.Spec.IPFamilies[0] != corev1.IPv4Protocol {
		t.Fatalf("IP family defaults = %v %v", svc.Spec.IPFamilyPolicy, svc.Spec.IPFamilies)
	}

	nodePort := svc.DeepCopy()
	nodePort.Spec.Type = corev1.ServiceTypeNodePort
	defaultService(nodePort)
	if nodePort.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyCluster {
		t.Fatalf("NodePort externalTrafficPolicy = %q", nodePort.Spec.ExternalTrafficPolicy)
	}

	external := &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "example.com"}}
	defaultService(external)
	if external.Spec.IPFamilyPolicy != nil || len(external.Spec.IPFamilies) != 0 {
		t.Fatalf("ExternalName Service got IP families: %v %v", external.Spec.IPFamilyPolicy, external.Spec.IPFamilies)
	}
}

func TestJobDefaultsLeaveRestartPolicyAlone(t *testing.T) {
	job := &batchv1.Job{Spec: batchv1.JobSpec{
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "task", Image: "demo-app"}},
		}},
	}}
	defaultJob(job)
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 6 ||
		job.Spec.Completions == nil || *job.Spec.Completions != 1 ||
		job.Spec.Parallelism == nil || *job.Spec.Parallelism != 1 ||
		job.Spec.CompletionMode == nil || *job.Spec.CompletionMode != batchv1.NonIndexedCompletion ||
		job.Spec.Suspend == nil || *job.Spec.Suspend {
		t.Fatalf("job defaults = %#v", job.Spec)
	}
	if job.Spec.Template.Spec.RestartPolicy != "" {
		t.Fatalf("Job template restartPolicy was defaulted to %q", job.Spec.Template.Spec.RestartPolicy)
	}
	if job.Spec.ManualSelector != nil {
		t.Fatalf("manualSelector was defaulted: %v", job.Spec.ManualSelector)
	}
	if job.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirst {
		t.Fatalf("Job template dnsPolicy = %q", job.Spec.Template.Spec.DNSPolicy)
	}

	explicit := &batchv1.Job{Spec: batchv1.JobSpec{
		BackoffLimit:   defaultPtr(int32(2)),
		Completions:    defaultPtr(int32(4)),
		Parallelism:    defaultPtr(int32(3)),
		CompletionMode: defaultPtr(batchv1.IndexedCompletion),
		Suspend:        defaultPtr(true),
		ManualSelector: defaultPtr(true),
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyOnFailure,
			Containers:    []corev1.Container{{Name: "task", Image: "demo-app:1"}},
		}},
	}}
	defaultJob(explicit)
	if *explicit.Spec.BackoffLimit != 2 || *explicit.Spec.Completions != 4 || *explicit.Spec.Parallelism != 3 ||
		*explicit.Spec.CompletionMode != batchv1.IndexedCompletion || !*explicit.Spec.Suspend ||
		!*explicit.Spec.ManualSelector || explicit.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Fatalf("job defaults overwrote explicit values: %#v", explicit.Spec)
	}
}

func TestCronJobDefaultsAreAppliedOnlyWhenUnset(t *testing.T) {
	cj := &batchv1.CronJob{Spec: batchv1.CronJobSpec{
		JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "task", Image: "demo-app:1"}},
			}},
		}},
	}}
	defaultCronJob(cj)
	if cj.Spec.ConcurrencyPolicy != batchv1.AllowConcurrent ||
		cj.Spec.Suspend == nil || *cj.Spec.Suspend ||
		cj.Spec.SuccessfulJobsHistoryLimit == nil || *cj.Spec.SuccessfulJobsHistoryLimit != 3 ||
		cj.Spec.FailedJobsHistoryLimit == nil || *cj.Spec.FailedJobsHistoryLimit != 1 {
		t.Fatalf("cronjob defaults = %#v", cj.Spec)
	}
	if cj.Spec.JobTemplate.Spec.Template.Spec.RestartPolicy != "" {
		t.Fatalf("CronJob template restartPolicy was defaulted to %q", cj.Spec.JobTemplate.Spec.Template.Spec.RestartPolicy)
	}

	explicit := &batchv1.CronJob{Spec: batchv1.CronJobSpec{
		ConcurrencyPolicy:          batchv1.ForbidConcurrent,
		Suspend:                    defaultPtr(true),
		SuccessfulJobsHistoryLimit: defaultPtr(int32(9)),
		FailedJobsHistoryLimit:     defaultPtr(int32(8)),
		JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "task", Image: "demo-app:1"}},
			}},
		}},
	}}
	defaultCronJob(explicit)
	if explicit.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent || !*explicit.Spec.Suspend ||
		*explicit.Spec.SuccessfulJobsHistoryLimit != 9 || *explicit.Spec.FailedJobsHistoryLimit != 8 {
		t.Fatalf("cronjob defaults overwrote explicit values: %#v", explicit.Spec)
	}
}

// defaultEquivalencePods are representative Pods from the generator and
// handler fixtures: env, an emptyDir volume, probes, ports and init
// containers.
func defaultEquivalencePods() []*corev1.Pod {
	return []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "env-volumes", Namespace: "default"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{
					Name:    "prepare",
					Image:   "busybox:1.36",
					Command: []string{"/bin/sh", "-c", "echo ready"},
				}},
				Containers: []corev1.Container{{
					Name:  "app",
					Image: "demo-app",
					Env: []corev1.EnvVar{
						{Name: "MODE", Value: "test"},
						{Name: "FROM_SECRET", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-secret"}, Key: "token"}}},
					},
					Ports:        []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
					VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"cat", "/data/ready"}},
					}},
				}},
				Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "host-network", Namespace: "default"},
			Spec: corev1.PodSpec{
				HostNetwork: true,
				Containers: []corev1.Container{{
					Name:  "app",
					Image: "nginx:1.25",
					Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, HostPort: 8080}},
					LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)},
					}},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "latest-sidecar", Namespace: "default"},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "app", Image: "llm:latest"},
					{Name: "sidecar", Image: "demo-proxy:1"},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "explicit", Namespace: "default"},
			Spec: corev1.PodSpec{
				RestartPolicy:      corev1.RestartPolicyOnFailure,
				DNSPolicy:          corev1.DNSDefault,
				SchedulerName:      "custom-scheduler",
				EnableServiceLinks: defaultPtr(false),
				Containers: []corev1.Container{{
					Name:            "app",
					Image:           "llm:latest",
					ImagePullPolicy: corev1.PullAlways,
					Ports:           []corev1.ContainerPort{{ContainerPort: 8080, Protocol: corev1.ProtocolUDP}},
				}},
			},
		},
	}
}

func renderDefaultEquivalencePod(t *testing.T, pod *corev1.Pod) map[string][]byte {
	t.Helper()
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits(%s): %v", pod.Name, err)
	}
	return files
}

func deploymentInstanceForRender(dep *appsv1.Deployment) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        quadlet.DeploymentInstanceName(dep.Name, 0),
			Namespace:   dep.Namespace,
			Labels:      dep.Spec.Template.Labels,
			Annotations: dep.Spec.Template.Annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       dep.Name,
			}},
		},
		Spec: *dep.Spec.Template.Spec.DeepCopy(),
	}
}

func templateHashes(files map[string][]byte) []string {
	var hashes []string
	for name, content := range files {
		for _, line := range strings.Split(string(content), "\n") {
			if line = quadlet.LabelLine(line); strings.HasPrefix(line, "Label="+quadlet.TemplateHashLabel+"=") {
				hashes = append(hashes, name+":"+line)
			}
		}
	}
	sort.Strings(hashes)
	return hashes
}

func TestDefaultsDoNotChangeRenderedPodsAndDeployments(t *testing.T) {
	for _, pod := range defaultEquivalencePods() {
		before := renderDefaultEquivalencePod(t, pod.DeepCopy())
		after := pod.DeepCopy()
		defaultPod(after)
		afterFiles := renderDefaultEquivalencePod(t, after)
		if !reflect.DeepEqual(before, afterFiles) {
			t.Fatalf("Pod %s rendered differently after defaulting\nbefore: %s\nafter: %s", pod.Name, before, afterFiles)
		}
		if !reflect.DeepEqual(templateHashes(before), templateHashes(afterFiles)) {
			t.Fatalf("Pod %s template hash changed after defaulting: %v vs %v", pod.Name, templateHashes(before), templateHashes(afterFiles))
		}
	}

	deps := []*appsv1.Deployment{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{"app": "demo"},
						Annotations: map[string]string{"example.com/checksum": "abc"},
					},
					Spec: defaultEquivalencePods()[0].Spec,
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "host-network", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "host-network"}},
					Spec:       defaultEquivalencePods()[1].Spec,
				},
			},
		},
	}
	for _, dep := range deps {
		beforePod := deploymentInstanceForRender(dep)
		before := renderDefaultEquivalencePod(t, beforePod)
		after := dep.DeepCopy()
		defaultDeployment(after)
		afterPod := deploymentInstanceForRender(after)
		afterFiles := renderDefaultEquivalencePod(t, afterPod)
		if !reflect.DeepEqual(before, afterFiles) {
			t.Fatalf("Deployment %s rendered differently after defaulting\nbefore: %s\nafter: %s", dep.Name, before, afterFiles)
		}
		if !reflect.DeepEqual(templateHashes(before), templateHashes(afterFiles)) {
			t.Fatalf("Deployment %s template hash changed after defaulting: %v vs %v", dep.Name, templateHashes(before), templateHashes(afterFiles))
		}
	}
}
