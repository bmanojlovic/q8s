package server

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// defaultPtr returns a pointer to v, for the defaulting functions below.
func defaultPtr[T any](v T) *T { return &v }

// defaultPod applies the Kubernetes API defaults to a Pod before validation.
func defaultPod(pod *corev1.Pod) {
	if pod == nil {
		return
	}
	defaultPodSpec(&pod.Spec, true)
}

// defaultPodSpec applies the Kubernetes API defaults shared by every pod
// spec. restartPolicy is true for a Pod, Deployment or DaemonSet template and
// false for a Job or CronJob template, whose restartPolicy has no default in
// Kubernetes and must be set by the client.
func defaultPodSpec(spec *corev1.PodSpec, restartPolicy bool) {
	if spec == nil {
		return
	}
	if restartPolicy && spec.RestartPolicy == "" {
		spec.RestartPolicy = corev1.RestartPolicyAlways
	}
	if spec.DNSPolicy == "" {
		spec.DNSPolicy = corev1.DNSClusterFirst
	}
	if spec.TerminationGracePeriodSeconds == nil {
		spec.TerminationGracePeriodSeconds = defaultPtr(int64(30))
	}
	if spec.SchedulerName == "" {
		spec.SchedulerName = corev1.DefaultSchedulerName
	}
	if spec.SecurityContext == nil {
		spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	if spec.EnableServiceLinks == nil {
		spec.EnableServiceLinks = defaultPtr(true)
	}
	defaultContainers(spec.InitContainers)
	defaultContainers(spec.Containers)
}

// defaultContainers applies the per-container defaults. imagePullPolicy is
// deliberately not defaulted: Kubernetes' default (Always for a latest or
// untagged image) would change the rendered Pull= line of existing workloads
// and restart them, so q8s keeps an unset policy unset (quadlet Pull=missing).
func defaultContainers(containers []corev1.Container) {
	for i := range containers {
		c := &containers[i]
		if c.TerminationMessagePath == "" {
			c.TerminationMessagePath = "/dev/termination-log"
		}
		if c.TerminationMessagePolicy == "" {
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}
		for j := range c.Ports {
			if c.Ports[j].Protocol == "" {
				c.Ports[j].Protocol = corev1.ProtocolTCP
			}
		}
	}
}

// defaultDeployment applies the Kubernetes API defaults to a Deployment
// before validation. It is never called for a DaemonSet, which is stored as a
// Deployment but must not serve Deployment-only defaults.
func defaultDeployment(dep *appsv1.Deployment) {
	if dep == nil {
		return
	}
	defaultPodSpec(&dep.Spec.Template.Spec, true)
	if dep.Spec.Replicas == nil {
		dep.Spec.Replicas = defaultPtr(int32(1))
	}
	if dep.Spec.RevisionHistoryLimit == nil {
		dep.Spec.RevisionHistoryLimit = defaultPtr(int32(10))
	}
	if dep.Spec.ProgressDeadlineSeconds == nil {
		dep.Spec.ProgressDeadlineSeconds = defaultPtr(int32(600))
	}
	if dep.Spec.Strategy.Type == "" {
		dep.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
	}
	if dep.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType {
		if dep.Spec.Strategy.RollingUpdate == nil {
			dep.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{}
		}
		if dep.Spec.Strategy.RollingUpdate.MaxUnavailable == nil {
			dep.Spec.Strategy.RollingUpdate.MaxUnavailable = defaultPtr(intstr.FromString("25%"))
		}
		if dep.Spec.Strategy.RollingUpdate.MaxSurge == nil {
			dep.Spec.Strategy.RollingUpdate.MaxSurge = defaultPtr(intstr.FromString("25%"))
		}
	}
}

// defaultDaemonSet applies the pod-template defaults to a DaemonSet, which is
// stored as a Deployment. The Deployment-only fields are left alone so
// deploymentToDaemonSet does not serve values the client never wrote.
func defaultDaemonSet(dep *appsv1.Deployment) {
	if dep == nil {
		return
	}
	defaultPodSpec(&dep.Spec.Template.Spec, true)
}

// defaultService applies the Kubernetes API defaults to a Service before
// validation. The Service type and per-port protocol are already defaulted by
// the store, so they are not repeated here.
func defaultService(svc *corev1.Service) {
	if svc == nil {
		return
	}
	if svc.Spec.SessionAffinity == "" {
		svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
	}
	for i := range svc.Spec.Ports {
		if svc.Spec.Ports[i].TargetPort == (intstr.IntOrString{}) {
			svc.Spec.Ports[i].TargetPort = intstr.FromInt32(svc.Spec.Ports[i].Port)
		}
	}
	if svc.Spec.InternalTrafficPolicy == nil {
		svc.Spec.InternalTrafficPolicy = defaultPtr(corev1.ServiceInternalTrafficPolicyCluster)
	}
	if svc.Spec.Type == corev1.ServiceTypeNodePort && svc.Spec.ExternalTrafficPolicy == "" {
		svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	}
	if svc.Spec.Type != corev1.ServiceTypeExternalName {
		if svc.Spec.IPFamilyPolicy == nil {
			svc.Spec.IPFamilyPolicy = defaultPtr(corev1.IPFamilyPolicySingleStack)
		}
		if len(svc.Spec.IPFamilies) == 0 {
			svc.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		}
	}
}

// defaultJob applies the Kubernetes API defaults to a Job before validation.
// Its pod template has no restartPolicy default.
func defaultJob(job *batchv1.Job) {
	if job == nil {
		return
	}
	defaultPodSpec(&job.Spec.Template.Spec, false)
	if job.Spec.BackoffLimit == nil {
		job.Spec.BackoffLimit = defaultPtr(int32(6))
	}
	if job.Spec.Completions == nil {
		job.Spec.Completions = defaultPtr(int32(1))
	}
	if job.Spec.Parallelism == nil {
		job.Spec.Parallelism = defaultPtr(int32(1))
	}
	if job.Spec.CompletionMode == nil {
		job.Spec.CompletionMode = defaultPtr(batchv1.NonIndexedCompletion)
	}
	if job.Spec.Suspend == nil {
		job.Spec.Suspend = defaultPtr(false)
	}
}

// defaultCronJob applies the Kubernetes API defaults to a CronJob before
// validation. The pod template gets the pod defaults; its Job spec keeps the
// values Kubernetes leaves unset.
func defaultCronJob(cj *batchv1.CronJob) {
	if cj == nil {
		return
	}
	defaultPodSpec(&cj.Spec.JobTemplate.Spec.Template.Spec, false)
	if cj.Spec.ConcurrencyPolicy == "" {
		cj.Spec.ConcurrencyPolicy = batchv1.AllowConcurrent
	}
	if cj.Spec.Suspend == nil {
		cj.Spec.Suspend = defaultPtr(false)
	}
	if cj.Spec.SuccessfulJobsHistoryLimit == nil {
		cj.Spec.SuccessfulJobsHistoryLimit = defaultPtr(int32(3))
	}
	if cj.Spec.FailedJobsHistoryLimit == nil {
		cj.Spec.FailedJobsHistoryLimit = defaultPtr(int32(1))
	}
}

// DefaultStoredObjects applies the API defaults to every stored object once,
// at startup. kube-apiserver defaults on read as well as on write, so objects
// stored before a default existed still come back defaulted; clients such as
// Terraform rely on it (a JSON Patch replace of a defaulted member). q8s
// defaults on write, so this pass brings objects stored by an older q8s up to
// date. Defaults never change a rendered unit or a template hash, so it
// restarts nothing. It runs before ReconcileQuadlets and makes no podman or
// systemd call.
func (s *Server) DefaultStoredObjects() {
	st := s.config.Store
	if st == nil {
		return
	}
	n := 0
	for _, svc := range st.AllServices() {
		updated := svc.DeepCopy()
		defaultService(updated)
		if !equality.Semantic.DeepEqual(svc.Spec, updated.Spec) {
			if _, err := st.UpdateService(updated); err != nil {
				fmt.Printf("defaults: service %s/%s: %v\n", svc.Namespace, svc.Name, err)
				continue
			}
			n++
		}
	}
	for _, dep := range st.AllDeployments() {
		updated := dep.DeepCopy()
		if isDaemonSetDeployment(dep) {
			defaultDaemonSet(updated)
		} else {
			defaultDeployment(updated)
		}
		if !equality.Semantic.DeepEqual(dep.Spec, updated.Spec) {
			if _, err := st.UpdateDeployment(updated); err != nil {
				fmt.Printf("defaults: deployment %s/%s: %v\n", dep.Namespace, dep.Name, err)
				continue
			}
			n++
		}
	}
	for _, pod := range st.AllPods() {
		if isDeploymentOwned(pod) {
			// Instances get the defaulted template from the Deployment.
			continue
		}
		updated := pod.DeepCopy()
		defaultPod(updated)
		if !equality.Semantic.DeepEqual(pod.Spec, updated.Spec) {
			if _, err := st.UpdatePod(updated); err != nil {
				fmt.Printf("defaults: pod %s/%s: %v\n", pod.Namespace, pod.Name, err)
				continue
			}
			n++
		}
	}
	for _, job := range st.AllJobs() {
		updated := job.DeepCopy()
		defaultJob(updated)
		if !equality.Semantic.DeepEqual(job.Spec, updated.Spec) {
			if _, err := st.UpdateJob(updated); err != nil {
				fmt.Printf("defaults: job %s/%s: %v\n", job.Namespace, job.Name, err)
				continue
			}
			n++
		}
	}
	for _, cj := range st.AllCronJobs() {
		updated := cj.DeepCopy()
		defaultCronJob(updated)
		if !equality.Semantic.DeepEqual(cj.Spec, updated.Spec) {
			if _, err := st.UpdateCronJob(updated); err != nil {
				fmt.Printf("defaults: cronjob %s/%s: %v\n", cj.Namespace, cj.Name, err)
				continue
			}
			n++
		}
	}
	if n > 0 {
		fmt.Printf("defaults: applied API defaults to %d stored objects\n", n)
	}
}
