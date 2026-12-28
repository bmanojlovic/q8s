package server

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

// podIPWaitReason is the Kubernetes scheduling reason used while no address is
// free on the namespace network.
const podIPWaitReason = "Unschedulable"

// podIPWaitMessagePrefix identifies the server-owned PodScheduled=False marker
// written when the namespace subnet has no free pod address. The exact shape
// matters: a condition with an arbitrary Unschedulable message is not ours.
const podIPWaitMessagePrefix = "failed to allocate a pod IP on network "

func podIPWaitMessage(ns, subnet string) string {
	return fmt.Sprintf("failed to allocate a pod IP on network q8s-%s: no free address in subnet %s", ns, subnet)
}

// podIPFromStatus returns the pod's fixed IPv4 address, if it has one.
func podIPFromStatus(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if ip, ok := normalizePodIPv4(pod.Status.PodIP); ok {
		return ip
	}
	for _, candidate := range pod.Status.PodIPs {
		if ip, ok := normalizePodIPv4(candidate.IP); ok {
			return ip
		}
	}
	return ""
}

// normalizePodIPv4 returns the canonical IPv4 form of an address, or ok=false
// for an empty or non-IPv4 value.
func normalizePodIPv4(value string) (string, bool) {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return "", false
	}
	return ip.To4().String(), true
}

// ensurePodIP gives a stored pod the fixed address it keeps for its lifetime.
// It returns the stored pod and whether its unit may be rendered now. A
// hostNetwork pod gets the node's InternalIP, as in Kubernetes. A subnet that
// cannot be looked up (a test server without podman, or a namespace network
// that does not exist yet) keeps today's dynamic podman address. A full subnet
// marks the pod Pending and returns false: its unit is never rendered with a
// dynamic address.
func (s *Server) ensurePodIP(ns, name string) (*corev1.Pod, bool) {
	return s.ensurePodIPWithin(ns, name, podIPSubnetWait)
}

// podIPSubnetWait bounds how long a render waits for a namespace network that
// is still being created. The network is a quadlet unit started without
// waiting for its job; the first pod of a new namespace is rendered right
// after, and without the wait it would get no fixed address (podman would
// pick a dynamic one, which changes on every restart).
var podIPSubnetWait = 10 * time.Second

// awaitNamespaceSubnet returns the namespace network's subnet, starting the
// network unit and polling for up to wait while the network does not exist
// yet. A zero wait is a single lookup.
func (s *Server) awaitNamespaceSubnet(ns string, wait time.Duration) (string, error) {
	subnet, err := s.subnetForNamespace(ns)
	if err == nil || wait <= 0 || s.networkOps() == nil {
		return subnet, err
	}
	_ = s.ensureNetwork(ns)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if subnet, err = s.subnetForNamespace(ns); err == nil {
			return subnet, nil
		}
	}
	return "", err
}

// ensurePodIPWithin is ensurePodIP with a bound on waiting for the namespace
// network; the sync loop passes 0 so it never blocks on a missing network.
func (s *Server) ensurePodIPWithin(ns, name string, wait time.Duration) (*corev1.Pod, bool) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		fmt.Printf("pod IP %s/%s: %v\n", ns, name, err)
		return nil, false
	}
	if pod.Spec.HostNetwork {
		s.setHostNetworkPodIP(pod)
		updated, err := s.config.Store.GetPod(ns, name)
		if err != nil {
			return pod, true
		}
		return updated, true
	}
	if quadlet.PodNetworkIsolated(&pod.Spec) {
		if podIPFromStatus(pod) != "" {
			pod.Status.PodIP = ""
			pod.Status.PodIPs = nil
			if updated, err := s.config.Store.UpdatePod(pod); err == nil {
				return updated, true
			}
		}
		return pod, true
	}
	if attachAllNetworks(pod) {
		// An attach-all pod keeps its existing pinning: the last usable
		// address on each namespace network, its own included. Its
		// status.podIP is that pinned own-network address, never an
		// ordinary allocation.
		s.setAttachAllPodIP(pod)
		updated, err := s.config.Store.GetPod(ns, name)
		if err != nil {
			return pod, true
		}
		return updated, true
	}
	subnet, err := s.awaitNamespaceSubnet(ns, wait)
	if err != nil {
		return pod, true
	}
	if _, err := s.config.Store.AssignPodIP(ns, name, subnet, podIPFromStatus(pod)); err != nil {
		if errors.Is(err, store.ErrPodIPRangeFull) {
			s.markPodWaitingForIP(pod, subnet)
			updated, getErr := s.config.Store.GetPod(ns, name)
			if getErr != nil {
				return pod, false
			}
			return updated, false
		}
		// A malformed subnet leaves the pod on podman's dynamic address
		// instead of blocking it; the allocator retries on the next sync.
		fmt.Printf("pod IP %s/%s: %v\n", ns, name, err)
		return pod, true
	}
	s.clearPodWaitingForIP(ns, name)
	updated, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return pod, true
	}
	return updated, true
}

// RefreshNodeIP re-reads the node InternalIP and, when it changed since the
// last pass, rebinds every pod's status.hostIP and the podIP of every
// hostNetwork pod. q8s-api can start before the host's address is up (socket
// activation at boot), when the fallback is 127.0.0.1, and a DHCP address can
// change while it runs. The sync loop calls it on its existing pass; an
// unchanged address costs one interface lookup.
func (s *Server) RefreshNodeIP() {
	ip := getInternalIP()
	if ip == "" || ip == s.config.Store.NodeIP() {
		return
	}
	fmt.Printf("node: InternalIP is now %s\n", ip)
	s.config.Store.SetNode(nodeName(), ip)
	for _, pod := range s.config.Store.AllPods() {
		if pod.Spec.HostNetwork && podIPFromStatus(pod) != "" {
			s.setHostNetworkPodIP(pod)
		}
	}
}

// setHostNetworkPodIP reports the node's InternalIP as the pod address, which
// is what Kubernetes does for a hostNetwork pod. It is not a Service backend
// address: the pod is not attached to a namespace network.
func (s *Server) setHostNetworkPodIP(pod *corev1.Pod) {
	ip := getInternalIP()
	if ip == "" {
		return
	}
	if _, ok := normalizePodIPv4(ip); !ok {
		return
	}
	if pod.Status.PodIP == ip && len(pod.Status.PodIPs) == 1 && pod.Status.PodIPs[0].IP == ip {
		return
	}
	if err := s.config.Store.SetPodIP(pod.Namespace, pod.Name, ip); err != nil {
		fmt.Printf("pod IP %s/%s: %v\n", pod.Namespace, pod.Name, err)
	}
}

// setAttachAllPodIP reports the pinned own-network address of an
// attach-all-networks pod (the last usable address of its namespace subnet).
func (s *Server) setAttachAllPodIP(pod *corev1.Pod) {
	subnet, err := s.subnetForNamespace(pod.Namespace)
	if err != nil {
		return
	}
	last, err := quadlet.LastUsableIPv4(subnet)
	if err != nil {
		return
	}
	if pod.Status.PodIP == last && len(pod.Status.PodIPs) == 1 && pod.Status.PodIPs[0].IP == last {
		return
	}
	if err := s.config.Store.SetPodIP(pod.Namespace, pod.Name, last); err != nil {
		fmt.Printf("pod IP %s/%s: %v\n", pod.Namespace, pod.Name, err)
	}
}

// markPodWaitingForIP records the unschedulable state on a pod whose namespace
// subnet is full. The mutation is store-only: no unit is written, so the pod
// cannot come up with a podman-assigned address that changes on restart.
func (s *Server) markPodWaitingForIP(pod *corev1.Pod, subnet string) {
	if pod == nil {
		return
	}
	message := podIPWaitMessage(pod.Namespace, subnet)
	now := metav1.Now()
	cond := corev1.PodCondition{
		Type:               corev1.PodScheduled,
		Status:             corev1.ConditionFalse,
		Reason:             podIPWaitReason,
		Message:            message,
		LastTransitionTime: now,
	}
	changed := false
	if pod.Status.Phase != corev1.PodPending {
		pod.Status.Phase = corev1.PodPending
		changed = true
	}
	if pod.Status.StartTime == nil {
		pod.Status.StartTime = &now
		changed = true
	}
	replaced := false
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type != corev1.PodScheduled {
			continue
		}
		existing := pod.Status.Conditions[i]
		if existing.Status == cond.Status && existing.Reason == cond.Reason && existing.Message == cond.Message {
			cond.LastTransitionTime = existing.LastTransitionTime
			if !changed {
				return
			}
		}
		pod.Status.Conditions[i] = cond
		replaced = true
		changed = true
		break
	}
	if !replaced {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
		changed = true
	}
	if !changed {
		return
	}
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("pod IP %s/%s: mark unschedulable: %v\n", pod.Namespace, pod.Name, err)
		return
	}
	s.config.Store.RecordEvent("Pod", pod.Namespace, pod.Name, pod.UID, corev1.EventTypeWarning,
		"FailedScheduling", message)
}

// podWaitingForIP reports whether a pod carries the server-owned marker written
// when its namespace subnet is full.
func podWaitingForIP(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.PodScheduled || cond.Status != corev1.ConditionFalse || cond.Reason != podIPWaitReason {
			continue
		}
		if strings.HasPrefix(cond.Message, podIPWaitMessagePrefix) {
			return true
		}
	}
	return false
}

// clearPodWaitingForIP removes the full-subnet marker after an address was
// allocated (space was freed by deleting another pod).
func (s *Server) clearPodWaitingForIP(ns, name string) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil || !podWaitingForIP(pod) {
		return
	}
	conds := make([]corev1.PodCondition, 0, len(pod.Status.Conditions))
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse &&
			cond.Reason == podIPWaitReason && strings.HasPrefix(cond.Message, podIPWaitMessagePrefix) {
			continue
		}
		conds = append(conds, cond)
	}
	pod.Status.Conditions = conds
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("pod IP %s/%s: clear unschedulable: %v\n", ns, name, err)
	}
}

// AllocatePodIPs is the start-up migration: every stored pod that has no fixed
// address gets one, preferring the address the store already observed for its
// running container so a running pod does not change address. Stored Jobs get
// the same treatment for their single run pod. The units are re-rendered by
// the reconcile pass that follows, which restarts an active one once.
func (s *Server) AllocatePodIPs() {
	for _, pod := range s.config.Store.AllPods() {
		s.ensurePodIPWithin(pod.Namespace, pod.Name, 0)
	}
	for _, job := range s.config.Store.AllJobs() {
		s.ensureJobPodIP(job)
	}
}

// preserveJobPodIPAnnotation keeps the server-owned address annotation when a
// client PUTs or patches a Job without repeating it, and overrides a client
// value.
func preserveJobPodIPAnnotation(existing, job *batchv1.Job) {
	if existing == nil || job == nil {
		return
	}
	ip := existing.Annotations[quadlet.AnnotationPodIP]
	if ip == "" {
		delete(job.Annotations, quadlet.AnnotationPodIP)
		return
	}
	if job.Annotations == nil {
		job.Annotations = make(map[string]string)
	}
	job.Annotations[quadlet.AnnotationPodIP] = ip
}

// ensureJobPodIP gives a stored Job the fixed address its run pod uses. Jobs
// are rendered directly from their object, so the address is kept in the
// server-owned quadlet.AnnotationPodIP annotation on the Job. It returns the
// stored Job and whether its unit may be rendered now; a full subnet marks the
// Job unschedulable and renders nothing, so the run never falls back to a
// dynamic address. A subnet that cannot be looked up keeps today's dynamic
// behaviour.
func (s *Server) ensureJobPodIP(job *batchv1.Job) (*batchv1.Job, bool) {
	stored, err := s.config.Store.GetJob(job.Namespace, job.Name)
	if err != nil {
		fmt.Printf("pod IP %s/%s: %v\n", job.Namespace, job.Name, err)
		return job, false
	}
	if stored.Spec.Template.Spec.HostNetwork || quadlet.PodNetworkIsolated(&stored.Spec.Template.Spec) {
		// No namespace network address. Drop a stale allocation so another
		// workload can use it.
		if stored.Annotations[quadlet.AnnotationPodIP] != "" {
			if err := s.config.Store.ClearJobPodIP(stored.Namespace, stored.Name); err != nil {
				fmt.Printf("pod IP %s/%s: %v\n", stored.Namespace, stored.Name, err)
			} else if updated, getErr := s.config.Store.GetJob(stored.Namespace, stored.Name); getErr == nil {
				return updated, true
			}
		}
		return stored, true
	}
	subnet, err := s.subnetForNamespace(stored.Namespace)
	if err != nil {
		return stored, true
	}
	if _, err := s.config.Store.AssignJobPodIP(stored.Namespace, stored.Name, subnet, stored.Annotations[quadlet.AnnotationPodIP]); err != nil {
		if errors.Is(err, store.ErrPodIPRangeFull) {
			s.markJobWaitingForIP(stored, subnet)
			updated, getErr := s.config.Store.GetJob(stored.Namespace, stored.Name)
			if getErr != nil {
				return stored, false
			}
			return updated, false
		}
		fmt.Printf("pod IP %s/%s: %v\n", stored.Namespace, stored.Name, err)
		return stored, true
	}
	s.clearJobWaitingForIP(stored.Namespace, stored.Name)
	updated, err := s.config.Store.GetJob(stored.Namespace, stored.Name)
	if err != nil {
		return stored, true
	}
	return updated, true
}

// markJobWaitingForIP records the full-subnet state on a Job. It uses the same
// server-owned PodScheduled=False marker the PVC wait uses, so the derived Job
// Pod shows the reason in its conditions and status.
func (s *Server) markJobWaitingForIP(job *batchv1.Job, subnet string) {
	if job == nil {
		return
	}
	message := podIPWaitMessage(job.Namespace, subnet)
	cond := batchv1.JobCondition{
		Type:               batchv1.JobConditionType(corev1.PodScheduled),
		Status:             corev1.ConditionFalse,
		Reason:             podIPWaitReason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
	for i := range job.Status.Conditions {
		if job.Status.Conditions[i].Type != cond.Type {
			continue
		}
		if job.Status.Conditions[i].Status == cond.Status && job.Status.Conditions[i].Reason == cond.Reason && job.Status.Conditions[i].Message == cond.Message {
			return
		}
		job.Status.Conditions[i] = cond
		if _, err := s.config.Store.UpdateJob(job); err != nil {
			fmt.Printf("pod IP %s/%s: mark unschedulable: %v\n", job.Namespace, job.Name, err)
			return
		}
		s.config.Store.RecordEvent("Job", job.Namespace, job.Name, job.UID, corev1.EventTypeWarning,
			"FailedScheduling", message)
		return
	}
	job.Status.Conditions = append(job.Status.Conditions, cond)
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("pod IP %s/%s: mark unschedulable: %v\n", job.Namespace, job.Name, err)
		return
	}
	s.config.Store.RecordEvent("Job", job.Namespace, job.Name, job.UID, corev1.EventTypeWarning,
		"FailedScheduling", message)
}

// jobIPWaitCondition returns the server-owned full-subnet condition of a Job,
// converted to the Pod condition the derived Job Pod reports.
func jobIPWaitCondition(job *batchv1.Job) (corev1.PodCondition, bool) {
	if job == nil {
		return corev1.PodCondition{}, false
	}
	for _, cond := range job.Status.Conditions {
		if string(cond.Type) != string(corev1.PodScheduled) || cond.Status != corev1.ConditionFalse || cond.Reason != podIPWaitReason {
			continue
		}
		if !strings.HasPrefix(cond.Message, podIPWaitMessagePrefix) {
			continue
		}
		return corev1.PodCondition{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             cond.Reason,
			Message:            cond.Message,
			LastTransitionTime: cond.LastTransitionTime,
		}, true
	}
	return corev1.PodCondition{}, false
}

// jobWaitingForIP reports whether a Job carries the server-owned full-subnet
// marker.
func jobWaitingForIP(job *batchv1.Job) bool {
	_, ok := jobIPWaitCondition(job)
	return ok
}

// clearJobWaitingForIP removes the full-subnet marker after an address was
// allocated.
func (s *Server) clearJobWaitingForIP(ns, name string) {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil || !jobWaitingForIP(job) {
		return
	}
	conds := make([]batchv1.JobCondition, 0, len(job.Status.Conditions))
	for _, cond := range job.Status.Conditions {
		if string(cond.Type) == string(corev1.PodScheduled) && cond.Status == corev1.ConditionFalse &&
			cond.Reason == podIPWaitReason && strings.HasPrefix(cond.Message, podIPWaitMessagePrefix) {
			continue
		}
		conds = append(conds, cond)
	}
	job.Status.Conditions = conds
	if _, err := s.config.Store.UpdateJob(job); err != nil {
		fmt.Printf("pod IP %s/%s: clear unschedulable: %v\n", ns, name, err)
	}
}

// previewPodIP fills in the address a dry-run create would get, without
// storing it. It uses the same allocator as the real create.
func (s *Server) previewPodIP(pod *corev1.Pod) {
	if pod == nil {
		return
	}
	if pod.Spec.HostNetwork {
		if ip := getInternalIP(); ip != "" {
			if _, ok := normalizePodIPv4(ip); ok {
				pod.Status.PodIP = ip
				pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
			}
		}
		return
	}
	if quadlet.PodNetworkIsolated(&pod.Spec) {
		pod.Status.PodIP = ""
		pod.Status.PodIPs = nil
		return
	}
	if podIPFromStatus(pod) != "" {
		return
	}
	subnet, err := s.subnetForNamespace(pod.Namespace)
	if err != nil {
		return
	}
	ip, err := s.config.Store.NextPodIP(pod.Namespace, subnet, pod.Status.PodIP)
	if err != nil {
		if errors.Is(err, store.ErrPodIPRangeFull) {
			now := metav1.Now()
			if pod.Status.StartTime == nil {
				pod.Status.StartTime = &now
			}
			pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
				Type:               corev1.PodScheduled,
				Status:             corev1.ConditionFalse,
				Reason:             podIPWaitReason,
				Message:            podIPWaitMessage(pod.Namespace, subnet),
				LastTransitionTime: now,
			})
		}
		return
	}
	pod.Status.PodIP = ip
	pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
}
