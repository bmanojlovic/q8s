package server

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

// configWaitConditionType is the server-owned pod condition written while a
// pod waits for a Secret or ConfigMap it references. Its Reason is the status
// kubectl shows in the container's waiting state, so a marked pod is
// distinguishable from an ordinary pending one without reading the units.
const configWaitConditionType corev1.PodConditionType = "PodReadyToStartContainers"

// The Kubernetes waiting reasons used for a missing configuration object.
const (
	configWaitEnvReason    = "CreateContainerConfigError"
	configWaitVolumeReason = "ContainerCreating"
)

func secretNotFoundMessage(name string) string {
	return fmt.Sprintf("secret %q not found", name)
}

func configMapNotFoundMessage(name string) string {
	return fmt.Sprintf("configmap %q not found", name)
}

func secretKeyMessage(key, namespace, name string) string {
	return fmt.Sprintf("couldn't find key %s in Secret %s/%s", key, namespace, name)
}

func configMapKeyMessage(key, namespace, name string) string {
	return fmt.Sprintf("couldn't find key %s in ConfigMap %s/%s", key, namespace, name)
}

func optionalValue(optional *bool) bool {
	return optional != nil && *optional
}

// firstMissingEnvRef returns the first non-optional env or envFrom reference
// whose Secret, ConfigMap or key is not in the store. It mirrors
// resolveContainerEnv, but reports the Kubernetes waiting message instead of
// failing the render: a Pod whose configuration is not there yet must exist
// and wait, not disappear.
func (s *Server) firstMissingEnvRef(ns string, containers []corev1.Container) (message string, ok bool) {
	for i := range containers {
		c := &containers[i]
		for j := range c.Env {
			ev := &c.Env[j]
			if ev.ValueFrom == nil {
				continue
			}
			if ref := ev.ValueFrom.ConfigMapKeyRef; ref != nil {
				if optionalValue(ref.Optional) {
					continue
				}
				cm, err := s.getConfigMap(ns, ref.Name)
				if err != nil {
					return configMapNotFoundMessage(ref.Name), true
				}
				if _, found := cm.Data[ref.Key]; !found {
					return configMapKeyMessage(ref.Key, ns, ref.Name), true
				}
			}
			if ref := ev.ValueFrom.SecretKeyRef; ref != nil {
				if optionalValue(ref.Optional) {
					continue
				}
				sec, err := s.config.Store.GetSecret(ns, ref.Name)
				if err != nil {
					return secretNotFoundMessage(ref.Name), true
				}
				if _, found := sec.Data[ref.Key]; found {
					continue
				}
				if _, found := sec.StringData[ref.Key]; found {
					continue
				}
				return secretKeyMessage(ref.Key, ns, ref.Name), true
			}
		}
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil {
				if optionalValue(ef.ConfigMapRef.Optional) {
					continue
				}
				if _, err := s.getConfigMap(ns, ef.ConfigMapRef.Name); err != nil {
					return configMapNotFoundMessage(ef.ConfigMapRef.Name), true
				}
			}
			if ef.SecretRef != nil {
				if optionalValue(ef.SecretRef.Optional) {
					continue
				}
				if _, err := s.config.Store.GetSecret(ns, ef.SecretRef.Name); err != nil {
					return secretNotFoundMessage(ef.SecretRef.Name), true
				}
			}
		}
	}
	return "", false
}

// firstMissingVolumeRef returns the Kubernetes message for the first
// non-optional Secret or ConfigMap volume whose object (or listed item) is
// not in the store. Kubernetes mounts such a volume before it creates the
// container, so the waiting reason is ContainerCreating.
func (s *Server) firstMissingVolumeRef(ns string, spec *corev1.PodSpec) (message string, ok bool) {
	for i := range spec.Volumes {
		vol := &spec.Volumes[i]
		switch {
		case vol.Secret != nil:
			if msg, missing := s.missingSecretSource(ns, vol.Secret.SecretName, vol.Secret.Optional, vol.Secret.Items); missing {
				return msg, true
			}
		case vol.ConfigMap != nil:
			if msg, missing := s.missingConfigMapSource(ns, vol.ConfigMap.Name, vol.ConfigMap.Optional, vol.ConfigMap.Items); missing {
				return msg, true
			}
		case vol.Projected != nil:
			// A projected volume waits for its non-optional Secret and
			// ConfigMap sources exactly like the plain volumes do; the
			// kubelet does not mount it half-filled either.
			for _, src := range vol.Projected.Sources {
				if src.Secret != nil {
					if msg, missing := s.missingSecretSource(ns, src.Secret.Name, src.Secret.Optional, src.Secret.Items); missing {
						return msg, true
					}
				}
				if src.ConfigMap != nil {
					if msg, missing := s.missingConfigMapSource(ns, src.ConfigMap.Name, src.ConfigMap.Optional, src.ConfigMap.Items); missing {
						return msg, true
					}
				}
			}
		}
	}
	return "", false
}

// missingSecretSource reports why a non-optional Secret volume source (plain
// or projected) cannot be resolved yet: the Secret or one of its items is
// missing.
func (s *Server) missingSecretSource(ns, name string, optional *bool, items []corev1.KeyToPath) (string, bool) {
	if optionalValue(optional) {
		return "", false
	}
	sec, err := s.config.Store.GetSecret(ns, name)
	if err != nil {
		return secretNotFoundMessage(name), true
	}
	for _, item := range items {
		if _, found := sec.Data[item.Key]; found {
			continue
		}
		if _, found := sec.StringData[item.Key]; found {
			continue
		}
		return secretKeyMessage(item.Key, ns, name), true
	}
	return "", false
}

// missingConfigMapSource is missingSecretSource for a ConfigMap source. The
// virtual kube-root-ca.crt resolves through getConfigMap like a stored one.
func (s *Server) missingConfigMapSource(ns, name string, optional *bool, items []corev1.KeyToPath) (string, bool) {
	if optionalValue(optional) {
		return "", false
	}
	cm, err := s.getConfigMap(ns, name)
	if err != nil {
		return configMapNotFoundMessage(name), true
	}
	for _, item := range items {
		if _, found := cm.Data[item.Key]; found {
			continue
		}
		if _, found := cm.BinaryData[item.Key]; found {
			continue
		}
		return configMapKeyMessage(item.Key, ns, name), true
	}
	return "", false
}

// firstMissingConfigRef returns the reason and message for a pod spec whose
// non-optional Secret or ConfigMap reference cannot be resolved. Volumes are
// checked first: a kubelet mounts them before it builds a container, so a
// missing volume source leaves the pod ContainerCreating even when an env ref
// is missing too. The in-memory store is the only source, so the check makes
// no filesystem or podman call.
func (s *Server) firstMissingConfigRef(ns string, spec *corev1.PodSpec) (reason, message string, ok bool) {
	if message, ok := s.firstMissingVolumeRef(ns, spec); ok {
		return configWaitVolumeReason, message, true
	}
	if message, ok := s.firstMissingEnvRef(ns, quadlet.AllContainers(spec)); ok {
		return configWaitEnvReason, message, true
	}
	return "", "", false
}

// configWaitFromPod returns the server-owned marker a pod carries.
func configWaitFromPod(pod *corev1.Pod) (reason, message string, ok bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type != configWaitConditionType || c.Status != corev1.ConditionFalse {
			continue
		}
		if c.Reason != configWaitEnvReason && c.Reason != configWaitVolumeReason {
			continue
		}
		if !configWaitMessageShape(c.Reason, c.Message) {
			continue
		}
		return c.Reason, c.Message, true
	}
	return "", "", false
}

// configWaitMessageShape accepts only the message forms this server writes
// for a missing configuration object.
func configWaitMessageShape(reason, message string) bool {
	switch reason {
	case configWaitEnvReason, configWaitVolumeReason:
	default:
		return false
	}
	for _, prefix := range []string{`secret "`, `configmap "`} {
		if strings.HasPrefix(message, prefix) && strings.HasSuffix(message, `" not found`) {
			return true
		}
	}
	return strings.HasPrefix(message, "couldn't find key ") &&
		(strings.Contains(message, " in Secret ") || strings.Contains(message, " in ConfigMap "))
}

// podWaitingForConfig reports whether pod is held back by a missing Secret or
// ConfigMap. The marker is cleared as soon as its units are rendered.
func podWaitingForConfig(pod *corev1.Pod) bool {
	_, _, ok := configWaitFromPod(pod)
	return ok
}

// markPodWaitingForConfigRef records the waiting state on the stored pod. The
// mutation is store-only: a create request leaves the pod visible with the
// same STATUS kubectl shows for a kubelet that cannot build the container.
func (s *Server) markPodWaitingForConfigRef(ns, name, reason, message string) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		fmt.Printf("config wait: mark pod %s/%s: %v\n", ns, name, err)
		return
	}
	before := pod.Status.DeepCopy()
	if pod.Status.Phase != corev1.PodPending {
		pod.Status.Phase = corev1.PodPending
	}
	if pod.Status.StartTime == nil {
		now := metav1.Now()
		pod.Status.StartTime = &now
	}
	cond := corev1.PodCondition{
		Type:               configWaitConditionType,
		Status:             corev1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
	replaced := false
	condChanged := true
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type != configWaitConditionType {
			continue
		}
		if pod.Status.Conditions[i].Status == cond.Status &&
			pod.Status.Conditions[i].Reason == cond.Reason &&
			pod.Status.Conditions[i].Message == cond.Message {
			cond.LastTransitionTime = pod.Status.Conditions[i].LastTransitionTime
			condChanged = false
		}
		pod.Status.Conditions[i] = cond
		replaced = true
		break
	}
	if !replaced {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
	}
	existing := make(map[string]corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for _, cs := range pod.Status.ContainerStatuses {
		existing[cs.Name] = cs
	}
	statuses := make([]corev1.ContainerStatus, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		cs := existing[c.Name]
		cs.Name = c.Name
		if cs.Image == "" {
			cs.Image = c.Image
		}
		cs.Ready = false
		cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
		statuses = append(statuses, cs)
	}
	if len(statuses) > 0 {
		pod.Status.ContainerStatuses = statuses
	}
	if reflect.DeepEqual(*before, pod.Status) {
		return
	}
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("config wait: mark pod %s/%s: %v\n", ns, name, err)
		return
	}
	if condChanged {
		// The kubelet's event for a container it cannot build.
		s.config.Store.RecordEvent("Pod", ns, name, pod.UID, corev1.EventTypeWarning, "Failed", "Error: "+message)
	}
}

// clearPodWaitingForConfigRef removes the marker once the pod's units have
// been written. The containers move back to ContainerCreating, the ordinary
// waiting reason before their unit starts.
func (s *Server) clearPodWaitingForConfigRef(ns, name string) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil || !podWaitingForConfig(pod) {
		return
	}
	_, message, _ := configWaitFromPod(pod)
	conds := make([]corev1.PodCondition, 0, len(pod.Status.Conditions))
	for _, c := range pod.Status.Conditions {
		if c.Type == configWaitConditionType {
			continue
		}
		conds = append(conds, c)
	}
	pod.Status.Conditions = conds
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.State.Waiting == nil || cs.State.Waiting.Message != message {
			continue
		}
		cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	}
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("config wait: clear pod %s/%s: %v\n", ns, name, err)
	}
}

// jobConfigWaitFromStatus returns the marker carried by a Job. Jobs have no
// stored Pod, so their status conditions hold the same waiting information.
func jobConfigWaitFromStatus(job *batchv1.Job) (reason, message string, ok bool) {
	for _, c := range job.Status.Conditions {
		if c.Type != batchv1.JobConditionType(corev1.PodScheduled) || c.Status != corev1.ConditionFalse {
			continue
		}
		if c.Reason != configWaitEnvReason && c.Reason != configWaitVolumeReason {
			continue
		}
		if !configWaitMessageShape(c.Reason, c.Message) {
			continue
		}
		return c.Reason, c.Message, true
	}
	return "", "", false
}

func jobWaitingForConfig(job *batchv1.Job) bool {
	_, _, ok := jobConfigWaitFromStatus(job)
	return ok
}

func (s *Server) markJobWaitingForConfigRef(ns, name, reason, message string) {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil {
		fmt.Printf("config wait: mark job %s/%s: %v\n", ns, name, err)
		return
	}
	cond := batchv1.JobCondition{
		Type:               batchv1.JobConditionType(corev1.PodScheduled),
		Status:             corev1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastProbeTime:      metav1.Now(),
		LastTransitionTime: metav1.Now(),
	}
	replaced := false
	for i := range job.Status.Conditions {
		if job.Status.Conditions[i].Type != cond.Type {
			continue
		}
		if job.Status.Conditions[i].Status == cond.Status &&
			job.Status.Conditions[i].Reason == cond.Reason &&
			job.Status.Conditions[i].Message == cond.Message {
			return
		}
		job.Status.Conditions[i] = cond
		replaced = true
		break
	}
	if !replaced {
		job.Status.Conditions = append(job.Status.Conditions, cond)
	}
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("config wait: mark job %s/%s: %v\n", ns, name, err)
	}
}

func (s *Server) clearJobWaitingForConfigRef(ns, name string) {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil || !jobWaitingForConfig(job) {
		return
	}
	conds := job.Status.Conditions[:0]
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobConditionType(corev1.PodScheduled) &&
			(c.Reason == configWaitEnvReason || c.Reason == configWaitVolumeReason) {
			continue
		}
		conds = append(conds, c)
	}
	job.Status.Conditions = conds
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("config wait: clear job %s/%s: %v\n", ns, name, err)
	}
}

// StartPodsWaitingForConfigRefs renders and starts workloads held back by a
// missing Secret or ConfigMap. Like StartPodsWaitingForClaims it is driven by
// the marker on the stored object, so it never restarts an already rendered
// workload. It walks the in-memory store and makes no podman, systemd or
// filesystem call when nothing waits.
func (s *Server) StartPodsWaitingForConfigRefs() {
	s.startPodsWaitingForConfigRefs("", false)
}

// retryPodsWaitingForConfigRefs is the Secret and ConfigMap handler's direct
// retry. The caller still holds the shared Namespace lock, so the namespace
// lock is not taken again here.
func (s *Server) retryPodsWaitingForConfigRefs(ns string) {
	s.startPodsWaitingForConfigRefs(ns, true)
}

func (s *Server) startPodsWaitingForConfigRefs(namespace string, namespaceLocked bool) {
	pods := s.config.Store.AllPods()
	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Namespace != pods[j].Namespace {
			return pods[i].Namespace < pods[j].Namespace
		}
		return pods[i].Name < pods[j].Name
	})
	for _, pod := range pods {
		if namespace != "" && pod.Namespace != namespace {
			continue
		}
		if podWaitingForConfig(pod) {
			s.startWaitingPodForConfig(pod.Namespace, pod.Name, namespaceLocked)
		}
	}

	jobs := s.config.Store.AllJobs()
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].Namespace != jobs[j].Namespace {
			return jobs[i].Namespace < jobs[j].Namespace
		}
		return jobs[i].Name < jobs[j].Name
	})
	for _, job := range jobs {
		if namespace != "" && job.Namespace != namespace {
			continue
		}
		if jobWaitingForConfig(job) {
			s.startWaitingJobForConfig(job.Namespace, job.Name, namespaceLocked)
		}
	}
}

func (s *Server) startWaitingPodForConfig(ns, name string, namespaceLocked bool) {
	if !namespaceLocked {
		unlockNS := s.lockObjectShared("Namespace", "", ns)
		defer unlockNS()
	}
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return
	}
	if depName, index, ok := quadlet.DeploymentReplica(pod); ok {
		unlockDep := s.lockObject("Deployment", ns, depName)
		defer unlockDep()
		unlockPod := s.lockObject("Pod", ns, name)
		defer unlockPod()
		pod, err = s.config.Store.GetPod(ns, name)
		if err != nil || !podWaitingForConfig(pod) {
			return
		}
		dep, err := s.config.Store.GetDeployment(ns, depName)
		if err != nil {
			return
		}
		if reason, message, missing := s.firstMissingConfigRef(ns, &dep.Spec.Template.Spec); missing {
			s.markPodWaitingForConfigRef(ns, name, reason, message)
			return
		}
		if index >= deploymentReplicas(dep) {
			return
		}
		s.deployDeploymentInstance(dep, index, false)
		return
	}
	unlockPod := s.lockObject("Pod", ns, name)
	defer unlockPod()
	pod, err = s.config.Store.GetPod(ns, name)
	if err != nil || !podWaitingForConfig(pod) {
		return
	}
	if reason, message, missing := s.firstMissingConfigRef(ns, &pod.Spec); missing {
		s.markPodWaitingForConfigRef(ns, name, reason, message)
		return
	}
	s.generatePodQuadlet(pod)
}

func (s *Server) startWaitingJobForConfig(ns, name string, namespaceLocked bool) {
	if !namespaceLocked {
		unlockNS := s.lockObjectShared("Namespace", "", ns)
		defer unlockNS()
	}
	unlock := s.lockObject("Job", ns, name)
	defer unlock()
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil || !jobWaitingForConfig(job) {
		return
	}
	if reason, message, missing := s.firstMissingConfigRef(ns, &job.Spec.Template.Spec); missing {
		s.markJobWaitingForConfigRef(ns, name, reason, message)
		return
	}
	s.generateJobQuadlet(job)
}
