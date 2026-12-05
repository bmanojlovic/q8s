package server

import (
	"fmt"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

// deviceWaitReason is the Kubernetes scheduling reason used while a workload
// waits for a configured host device.
const deviceWaitReason = "Unschedulable"

// deviceWaitAnnotation marks a CronJob whose quadlet files were not rendered
// because a device it requests is not available. A CronJob has no stored Pod
// status, so its object metadata carries the marker instead, like the PVC wait.
const deviceWaitAnnotation = "q8s.io/waiting-for-device"

const (
	deviceWaitMessagePrefix = "0/1 nodes are available: 1 Insufficient "
	deviceWaitMessageSuffix = "."
)

// deviceWaitMessage is the message Kubernetes uses for an unschedulable pod
// whose extended resource is not available on the single node.
func deviceWaitMessage(name corev1.ResourceName) string {
	return fmt.Sprintf("%s%s%s", deviceWaitMessagePrefix, name, deviceWaitMessageSuffix)
}

// deviceWaitResourceFromMessage extracts the resource name from the exact
// message shape this server writes, so an arbitrary Unschedulable condition is
// never mistaken for a device wait.
func deviceWaitResourceFromMessage(message string) (corev1.ResourceName, bool) {
	if !strings.HasPrefix(message, deviceWaitMessagePrefix) || !strings.HasSuffix(message, deviceWaitMessageSuffix) {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(message, deviceWaitMessagePrefix), deviceWaitMessageSuffix)
	if name == "" {
		return "", false
	}
	return corev1.ResourceName(name), true
}

// deviceWaitFromPod returns the device whose wait marker the pod carries.
func deviceWaitFromPod(pod *corev1.Pod) (corev1.ResourceName, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodScheduled || c.Status != corev1.ConditionFalse || c.Reason != deviceWaitReason {
			continue
		}
		if name, ok := deviceWaitResourceFromMessage(c.Message); ok {
			return name, true
		}
	}
	return "", false
}

// podWaitingForDevice reports whether pod carries the device wait marker.
func podWaitingForDevice(pod *corev1.Pod) bool {
	_, ok := deviceWaitFromPod(pod)
	return ok
}

// jobDeviceWaitFromStatus returns the device marker carried by a Job. Jobs
// have no stored Pod, so their status conditions hold the same information.
func jobDeviceWaitFromStatus(job *batchv1.Job) (corev1.ResourceName, bool) {
	for _, c := range job.Status.Conditions {
		if c.Type != batchv1.JobConditionType(corev1.PodScheduled) || c.Status != corev1.ConditionFalse || c.Reason != deviceWaitReason {
			continue
		}
		if name, ok := deviceWaitResourceFromMessage(c.Message); ok {
			return name, true
		}
	}
	return "", false
}

func jobWaitingForDevice(job *batchv1.Job) bool {
	_, ok := jobDeviceWaitFromStatus(job)
	return ok
}

func cronJobWaitingForDevice(cj *batchv1.CronJob) bool {
	name, ok := cj.Annotations[deviceWaitAnnotation]
	return ok && name != ""
}

// deviceRequestName reports whether name is an extended resource this server
// has to schedule. nvidia.com/gpu keeps its existing CDI behaviour and is
// never treated as one of the configured host devices.
func deviceRequestName(name corev1.ResourceName) bool {
	if quadlet.IsGPUResource(name) {
		return false
	}
	return strings.ContainsRune(string(name), '/')
}

// requestedDeviceQuantities sums the effective request of every extended
// resource in the pod spec. A container that sets only limits (or only
// requests) still counts; when both are present the larger one is used, as a
// Kubernetes scheduler would.
func requestedDeviceQuantities(spec *corev1.PodSpec) map[corev1.ResourceName]resource.Quantity {
	totals := make(map[corev1.ResourceName]resource.Quantity)
	for _, c := range quadlet.AllContainers(spec) {
		names := make(map[corev1.ResourceName]bool)
		for name := range c.Resources.Limits {
			if deviceRequestName(name) {
				names[name] = true
			}
		}
		for name := range c.Resources.Requests {
			if deviceRequestName(name) {
				names[name] = true
			}
		}
		for name := range names {
			quantity, ok := effectiveDeviceQuantity(c.Resources, name)
			if !ok || quantity.Sign() == 0 {
				continue
			}
			total, found := totals[name]
			if found {
				total.Add(quantity)
				totals[name] = total
				continue
			}
			totals[name] = quantity
		}
	}
	return totals
}

func effectiveDeviceQuantity(resources corev1.ResourceRequirements, name corev1.ResourceName) (resource.Quantity, bool) {
	limit, hasLimit := resources.Limits[name]
	request, hasRequest := resources.Requests[name]
	switch {
	case hasLimit && hasRequest:
		if request.Cmp(limit) > 0 {
			return request, true
		}
		return limit, true
	case hasLimit:
		return limit, true
	case hasRequest:
		return request, true
	default:
		return resource.Quantity{}, false
	}
}

// deviceUsedByOtherPod reports whether another stored pod requests the device.
// A pod holds its device until it is deleted, so a finished pod keeps the
// device allocated, exactly like a pod that is still running.
func (s *Server) deviceUsedByOtherPod(name corev1.ResourceName, selfNS, selfName string) bool {
	for _, other := range s.config.Store.AllPods() {
		if other.Namespace == selfNS && other.Name == selfName {
			continue
		}
		if podWaitingForDevice(other) || podWaitingForHostPort(other) {
			// A pod that is itself waiting for a device or a host port has
			// not been rendered and holds nothing, so it must not keep
			// another pod waiting.
			continue
		}
		quantity, ok := requestedDeviceQuantities(&other.Spec)[name]
		if ok && quantity.CmpInt64(1) == 0 {
			return true
		}
	}
	return false
}

// firstInsufficientDevice returns the first device request that cannot be
// satisfied now: an unknown extended resource, a quantity other than one, or a
// configured device another stored pod already holds. The in-memory store and
// the server configuration are the only sources, so the check makes no
// podman, systemd or filesystem call.
func (s *Server) firstInsufficientDevice(spec *corev1.PodSpec, selfNS, selfName string) (corev1.ResourceName, bool) {
	requests := requestedDeviceQuantities(spec)
	names := make([]string, 0, len(requests))
	for name := range requests {
		names = append(names, string(name))
	}
	sort.Strings(names)
	for _, raw := range names {
		name := corev1.ResourceName(raw)
		if _, configured := s.config.Devices[raw]; !configured {
			return name, true
		}
		quantity := requests[name]
		if quantity.CmpInt64(1) != 0 {
			return name, true
		}
	}
	for _, raw := range names {
		name := corev1.ResourceName(raw)
		quantity := requests[name]
		if quantity.CmpInt64(1) != 0 {
			continue
		}
		if s.deviceUsedByOtherPod(name, selfNS, selfName) {
			return name, true
		}
	}
	return "", false
}

func (s *Server) firstInsufficientDeviceForPod(pod *corev1.Pod) (corev1.ResourceName, bool) {
	return s.firstInsufficientDevice(&pod.Spec, pod.Namespace, pod.Name)
}

// markPodWaiting records a server-owned unschedulable condition with message
// on the stored pod. The mutation is store-only: nothing is rendered or
// started. kind only names the wait in log lines.
func (s *Server) markPodWaiting(kind, ns, name, message string) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		fmt.Printf("%s: mark pod %s/%s: %v\n", kind, ns, name, err)
		return
	}
	unchangedStatus := pod.Status.Phase == corev1.PodPending && pod.Status.StartTime != nil
	if pod.Status.Phase != corev1.PodPending {
		pod.Status.Phase = corev1.PodPending
	}
	if pod.Status.StartTime == nil {
		now := metav1.Now()
		pod.Status.StartTime = &now
	}
	now := metav1.Now()
	cond := corev1.PodCondition{
		Type:               corev1.PodScheduled,
		Status:             corev1.ConditionFalse,
		Reason:             deviceWaitReason,
		Message:            message,
		LastTransitionTime: now,
	}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type != corev1.PodScheduled {
			continue
		}
		if pod.Status.Conditions[i].Status == cond.Status &&
			pod.Status.Conditions[i].Reason == cond.Reason &&
			pod.Status.Conditions[i].Message == cond.Message &&
			unchangedStatus {
			return
		}
		changed := pod.Status.Conditions[i].Status != cond.Status ||
			pod.Status.Conditions[i].Reason != cond.Reason ||
			pod.Status.Conditions[i].Message != cond.Message
		pod.Status.Conditions[i] = cond
		if _, err := s.config.Store.UpdatePod(pod); err != nil {
			fmt.Printf("%s: mark pod %s/%s: %v\n", kind, ns, name, err)
			return
		}
		if changed {
			s.recordFailedScheduling(pod, message)
		}
		return
	}
	pod.Status.Conditions = append(pod.Status.Conditions, cond)
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("%s: mark pod %s/%s: %v\n", kind, ns, name, err)
		return
	}
	s.recordFailedScheduling(pod, message)
}

// recordFailedScheduling records the Warning event the Kubernetes scheduler
// writes for a pod it cannot place, so kubectl describe shows why the pod is
// Pending. Callers record it only when the waiting condition changes, never
// on a pass that leaves the condition as it was.
func (s *Server) recordFailedScheduling(pod *corev1.Pod, message string) {
	s.config.Store.RecordEvent("Pod", pod.Namespace, pod.Name, pod.UID,
		corev1.EventTypeWarning, "FailedScheduling", message)
}

func (s *Server) markPodWaitingForDevice(ns, name string, device corev1.ResourceName) {
	s.markPodWaiting("device wait", ns, name, deviceWaitMessage(device))
}

// clearPodWaiting removes the marker once the pod's unit has been rendered.
// PodScheduled becomes true so readers see a scheduled pod at once. matches
// selects the condition this wait wrote, so one wait never clears another.
func (s *Server) clearPodWaiting(kind, ns, name string, waiting func(*corev1.Pod) bool, matches func(corev1.PodCondition) bool) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil || !waiting(pod) {
		return
	}
	now := metav1.Now()
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type != corev1.PodScheduled {
			continue
		}
		if pod.Status.Conditions[i].Status == corev1.ConditionFalse &&
			pod.Status.Conditions[i].Reason == deviceWaitReason &&
			matches(pod.Status.Conditions[i]) {
			pod.Status.Conditions[i] = corev1.PodCondition{
				Type:               corev1.PodScheduled,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: now,
			}
		}
	}
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("%s: clear pod %s/%s: %v\n", kind, ns, name, err)
	}
}

func (s *Server) clearPodWaitingForDevice(ns, name string) {
	s.clearPodWaiting("device wait", ns, name, podWaitingForDevice, func(c corev1.PodCondition) bool {
		_, ok := deviceWaitResourceFromMessage(c.Message)
		return ok
	})
}

func (s *Server) markJobWaitingForDevice(ns, name string, device corev1.ResourceName) {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil {
		fmt.Printf("device wait: mark job %s/%s: %v\n", ns, name, err)
		return
	}
	now := metav1.Now()
	cond := batchv1.JobCondition{
		Type:               batchv1.JobConditionType(corev1.PodScheduled),
		Status:             corev1.ConditionFalse,
		Reason:             deviceWaitReason,
		Message:            deviceWaitMessage(device),
		LastTransitionTime: now,
	}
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
		if _, err := s.config.Store.UpdateJob(job); err != nil {
			fmt.Printf("device wait: mark job %s/%s: %v\n", ns, name, err)
		}
		return
	}
	job.Status.Conditions = append(job.Status.Conditions, cond)
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("device wait: mark job %s/%s: %v\n", ns, name, err)
	}
}

func (s *Server) clearJobWaitingForDevice(ns, name string) {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil || !jobWaitingForDevice(job) {
		return
	}
	conds := job.Status.Conditions[:0]
	for _, c := range job.Status.Conditions {
		if string(c.Type) == string(corev1.PodScheduled) && c.Status == corev1.ConditionFalse && c.Reason == deviceWaitReason {
			if _, ok := deviceWaitResourceFromMessage(c.Message); ok {
				continue
			}
		}
		conds = append(conds, c)
	}
	job.Status.Conditions = conds
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("device wait: clear job %s/%s: %v\n", ns, name, err)
	}
}

func (s *Server) markCronJobWaitingForDevice(ns, name string, device corev1.ResourceName) {
	cj, err := s.config.Store.GetCronJob(ns, name)
	if err != nil {
		fmt.Printf("device wait: mark cronjob %s/%s: %v\n", ns, name, err)
		return
	}
	if cj.Annotations == nil {
		cj.Annotations = make(map[string]string)
	}
	if cj.Annotations[deviceWaitAnnotation] == string(device) {
		return
	}
	cj.Annotations[deviceWaitAnnotation] = string(device)
	if _, err := s.config.Store.UpdateCronJob(cj); err != nil {
		fmt.Printf("device wait: mark cronjob %s/%s: %v\n", ns, name, err)
	}
}

func (s *Server) clearCronJobWaitingForDevice(ns, name string) {
	cj, err := s.config.Store.GetCronJob(ns, name)
	if err != nil {
		return
	}
	if _, ok := cj.Annotations[deviceWaitAnnotation]; !ok {
		return
	}
	delete(cj.Annotations, deviceWaitAnnotation)
	if _, err := s.config.Store.UpdateCronJob(cj); err != nil {
		fmt.Printf("device wait: clear cronjob %s/%s: %v\n", ns, name, err)
	}
}

// StartPodsWaitingForDevices renders and starts workloads held back by a
// device that was not available. Like the PVC and configuration wait passes,
// it is driven by the marker on the stored object, so it never restarts a
// rendered workload. It walks the in-memory store and makes no podman, systemd
// or filesystem call when nothing waits.
func (s *Server) StartPodsWaitingForDevices() {
	pods := s.config.Store.AllPods()
	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Namespace != pods[j].Namespace {
			return pods[i].Namespace < pods[j].Namespace
		}
		return pods[i].Name < pods[j].Name
	})
	for _, pod := range pods {
		if podWaitingForDevice(pod) || podWaitingForHostPort(pod) {
			s.startWaitingPodForDeviceOrHostPort(pod.Namespace, pod.Name)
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
		if jobWaitingForDevice(job) {
			s.startWaitingJobForDevice(job.Namespace, job.Name)
		}
	}

	cronJobs := s.config.Store.AllCronJobs()
	sort.Slice(cronJobs, func(i, j int) bool {
		if cronJobs[i].Namespace != cronJobs[j].Namespace {
			return cronJobs[i].Namespace < cronJobs[j].Namespace
		}
		return cronJobs[i].Name < cronJobs[j].Name
	})
	for _, cj := range cronJobs {
		if cronJobWaitingForDevice(cj) {
			s.startWaitingCronJobForDevice(cj.Namespace, cj.Name)
		}
	}
}

func (s *Server) startWaitingPodForDeviceOrHostPort(ns, name string) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return
	}
	waiting := func(pod *corev1.Pod) bool {
		return podWaitingForDevice(pod) || podWaitingForHostPort(pod)
	}
	if depName, index, ok := quadlet.DeploymentReplica(pod); ok {
		unlockDep := s.lockObject("Deployment", ns, depName)
		defer unlockDep()
		unlockPod := s.lockObject("Pod", ns, name)
		defer unlockPod()
		pod, err = s.config.Store.GetPod(ns, name)
		if err != nil || !waiting(pod) {
			return
		}
		dep, err := s.config.Store.GetDeployment(ns, depName)
		if err != nil {
			fmt.Printf("device wait: deployment %s/%s for pod %s: %v\n", ns, depName, name, err)
			return
		}
		if device, insuff := s.firstInsufficientDevice(&dep.Spec.Template.Spec, ns, name); insuff {
			s.markPodWaitingForDevice(ns, name, device)
			return
		}
		if s.firstHostPortConflict(&dep.Spec.Template.Spec, ns, name) {
			s.markPodWaitingForHostPort(ns, name)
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
	if err != nil || !waiting(pod) {
		return
	}
	if device, insuff := s.firstInsufficientDeviceForPod(pod); insuff {
		s.markPodWaitingForDevice(ns, name, device)
		return
	}
	if s.firstHostPortConflict(&pod.Spec, ns, name) {
		s.markPodWaitingForHostPort(ns, name)
		return
	}
	s.generatePodQuadlet(pod)
}

func (s *Server) startWaitingJobForDevice(ns, name string) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlock := s.lockObject("Job", ns, name)
	defer unlock()
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil || !jobWaitingForDevice(job) {
		return
	}
	if device, insuff := s.firstInsufficientDevice(&job.Spec.Template.Spec, ns, ""); insuff {
		s.markJobWaitingForDevice(ns, name, device)
		return
	}
	s.generateJobQuadlet(job)
}

func (s *Server) startWaitingCronJobForDevice(ns, name string) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlock := s.lockObject("CronJob", ns, name)
	defer unlock()
	cj, err := s.config.Store.GetCronJob(ns, name)
	if err != nil || !cronJobWaitingForDevice(cj) {
		return
	}
	if device, insuff := s.firstInsufficientDevice(&cj.Spec.JobTemplate.Spec.Template.Spec, ns, ""); insuff {
		s.markCronJobWaitingForDevice(ns, name, device)
		return
	}
	s.renderCronJobQuadlets(cj)
}
