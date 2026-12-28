package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"q8s/internal/cronruns"
	"q8s/internal/names"
	"q8s/internal/quadlet"
)

// Labels and the suffix of the Pod derived from a stored Job.
const (
	jobNameLabel      = "job-name"
	batchJobNameLabel = "batch.kubernetes.io/job-name"
	jobPodSuffix      = "-run"
)

// ensureJobPodIdentity adds the selector and template labels kubectl relies
// on when they are missing. Kubernetes sets the same job-name labels on a Job
// and its Pods; without them a Job has no selector, and kubectl logs job/X
// falls back to selecting every pod in the namespace.
func ensureJobPodIdentity(job *batchv1.Job) {
	if job == nil {
		return
	}
	if job.Spec.Template.Labels == nil {
		job.Spec.Template.Labels = make(map[string]string)
	}
	if _, ok := job.Spec.Template.Labels[jobNameLabel]; !ok {
		job.Spec.Template.Labels[jobNameLabel] = job.Name
	}
	if _, ok := job.Spec.Template.Labels[batchJobNameLabel]; !ok {
		job.Spec.Template.Labels[batchJobNameLabel] = job.Name
	}
	if job.Spec.Selector == nil ||
		(len(job.Spec.Selector.MatchLabels) == 0 && len(job.Spec.Selector.MatchExpressions) == 0) {
		job.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: map[string]string{jobNameLabel: job.Name},
		}
	}
}

// normalizeJobs adds the derived Pod identity to Job copies on read, so Jobs
// stored before this defaulting still return a usable selector and template.
func normalizeJobs(jobs []*batchv1.Job) []*batchv1.Job {
	for _, job := range jobs {
		ensureJobPodIdentity(job)
	}
	return jobs
}

// jobPodObjects derives one Pod per stored Job in ns (all namespaces when ns
// is empty). Like CronJob runs it reads the journal on every call and keeps
// no state. A Job pod exists even without a journal source: its phase then
// comes from the Job status the sync loop stores.
func (s *Server) jobPodObjects(ctx context.Context, ns string) []*corev1.Pod {
	var jobs []*batchv1.Job
	if ns == "" {
		jobs = s.config.Store.AllJobs()
	} else {
		jobs = s.config.Store.Jobs(ns)
	}
	pods := make([]*corev1.Pod, 0, len(jobs))
	for _, job := range jobs {
		var run *cronruns.Run
		if runs := s.jobRuns(ctx, job); len(runs) > 0 {
			run = &runs[0]
		}
		pods = append(pods, s.jobPodObjectFor(job, run))
	}
	sortCronRunPods(pods)
	return pods
}

// jobRunStartTolerance is how far a unit run may start before the stored
// creationTimestamp and still count as the new Job's own run. The Job
// request starts the unit, and the journal timestamp and the API timestamp
// come from different clocks, so a few seconds of skew are expected. The
// window is small: a run outside it belongs to a predecessor.
const jobRunStartTolerance = 2 * time.Second

// jobRuns reads the runs of a Job's unit, newest first. Runs from before the
// Job object was created belong to a previous Job with the same unit name:
// namespace team-prod Job db and namespace team Job prod-db both map to
// team-prod-db-job.service. Only runs since creation are returned.
func (s *Server) jobRuns(ctx context.Context, job *batchv1.Job) []cronruns.Run {
	if s.config.CronRuns == nil {
		return nil
	}
	runs, err := s.config.CronRuns.RunsForJob(ctx, job.Namespace, job.Name)
	if err != nil || len(runs) == 0 {
		return nil
	}
	if kept := runsSinceTime(runs, job.CreationTimestamp.Time); len(kept) > 0 {
		return kept
	}
	// A run normally starts after the Job is stored, but the unit starts in
	// the same request and the two clocks are not perfectly aligned. Allow a
	// small backward window instead of the old "return every run" fallback,
	// which after a delete and create showed a predecessor's whole history.
	return runsSinceTimeWithin(runs, job.CreationTimestamp.Time, jobRunStartTolerance)
}

func (s *Server) jobPodFindPod(ctx context.Context, ns, name string) (*corev1.Pod, bool) {
	for _, pod := range s.jobPodObjects(ctx, ns) {
		if pod.Name == name {
			return pod, true
		}
	}
	return nil, false
}

// derivedPodsExtra combines CronJob run pods and plain Job pods for
// respondListMerged. CronJob run pods need the journal source; Job pods do
// not, their phase then comes from the stored Job status.
func (s *Server) derivedPodsExtra(ctx context.Context, ns string) func() []*corev1.Pod {
	cronExtra := s.cronRunPodsExtra(ctx, ns)
	return func() []*corev1.Pod {
		pods := s.jobPodObjects(ctx, ns)
		if cronExtra != nil {
			// A stored Job wins a name clash with a CronJob run, matching
			// getJob.
			pods = append(pods, cronExtra()...)
		}
		return pods
	}
}

// rejectJobPodWrite answers 405 for writes to a pod that only exists as a
// derived Job pod. A stored pod with the same name keeps normal behaviour.
func (s *Server) rejectJobPodWrite(w http.ResponseWriter, r *http.Request, ns, name string) bool {
	if name == "" {
		return false
	}
	switch r.Method {
	case http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	if _, err := s.config.Store.GetPod(ns, name); err == nil {
		return false
	}
	if _, ok := s.jobPodFindPod(r.Context(), ns, name); !ok {
		return false
	}
	s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
		"Pod %s is a Job run derived from the systemd journal: delete/update is not implemented", name)
	return true
}

// handleJobPodLogs serves a Job pod's logs from the job unit. The unit is the
// same one JobContainer renders, <ns>_<name>__job.service (or the legacy
// name for a run recorded before the names migration). The run annotation
// alone is not trusted: it is checked against the runs the stored Job owns,
// because the unit name is shared by other namespace/name pairs and an older
// invocation would stream another tenant's output.
func (s *Server) handleJobPodLogs(w http.ResponseWriter, r *http.Request, pod *corev1.Pod) {
	jobName := pod.Labels[jobNameLabel]
	job, err := s.config.Store.GetJob(pod.Namespace, jobName)
	if err != nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "pod %q not found", pod.Name)
		return
	}
	run, ok := ownedRun(s.jobRuns(r.Context(), job), pod.Annotations[cronRunInvocationAnnotation])
	if !ok {
		s.respondStatus(w, http.StatusNotFound, "NotFound",
			"pod %q has no run of Job %s/%s", pod.Name, job.Namespace, job.Name)
		return
	}
	unit, container := run.Unit, strings.TrimSuffix(run.Unit, ".service")
	if unit == "" {
		unit = cronruns.JobUnitName(pod.Namespace, jobName)
		container = cronruns.JobContainerName(pod.Namespace, jobName)
	}
	// A named init container or native sidecar is a different unit and has
	// its own invocation id. Selecting it by the requested container name is
	// what makes `kubectl logs <job pod> -c <init>` work for the run.
	logPod := pod
	if c, ok := initContainerByName(&job.Spec.Template.Spec, r.URL.Query().Get("container")); ok {
		unit = names.Host(names.KindJobPodContainerService, pod.Namespace, jobName, c.Name)
		container = names.Host(names.KindJobPodContainer, pod.Namespace, jobName, c.Name)
		logPod = pod.DeepCopy()
		if invocation := s.initRunInvocation(r.Context(), unit, run.Start); invocation != "" {
			logPod.Annotations[cronRunInvocationAnnotation] = invocation
		} else {
			delete(logPod.Annotations, cronRunInvocationAnnotation)
		}
	}
	s.handleJournalPodLogs(w, r, logPod, unit, container,
		job.CreationTimestamp.Time.Add(-jobRunStartTolerance))
}

func (s *Server) jobPodObjectFor(job *batchv1.Job, run *cronruns.Run) *corev1.Pod {
	labels := make(map[string]string, len(job.Spec.Template.Labels)+2)
	for k, v := range job.Spec.Template.Labels {
		labels[k] = v
	}
	// The Job's own name wins: kubectl finds this pod through the Job
	// selector, which ensureJobPodIdentity points at job-name.
	labels[jobNameLabel] = job.Name
	labels[batchJobNameLabel] = job.Name

	annotations := make(map[string]string, len(job.Spec.Template.Annotations)+1)
	for k, v := range job.Spec.Template.Annotations {
		annotations[k] = v
	}

	podSpec := job.Spec.Template.Spec.DeepCopy()
	containerName := ""
	containerImage := ""
	if len(podSpec.Containers) > 0 {
		containerName = podSpec.Containers[0].Name
		containerImage = podSpec.Containers[0].Image
	}

	phase := jobPodPhaseFromStatus(job)
	// A non-Pending status is the unit state the sync loop observed, so it
	// wins over a journal run that may predate the current Job. The journal
	// fills in the phase while that status is still empty.
	if run != nil {
		switch runPhase := jobPodPhaseFromRun(*run); {
		case phase == corev1.PodPending:
			phase = runPhase
		case phase == corev1.PodRunning && (runPhase == corev1.PodSucceeded || runPhase == corev1.PodFailed):
			// The journal already has the end of this Job's run (jobRuns only
			// returns runs since the Job was created), while the sync loop has
			// not observed it yet. Dropping the run here would hide the pod's
			// logs until the next sync.
			phase = runPhase
		}
	}
	// jobRuns only returns runs that started after this Job was created, so a
	// run that disagrees with the stored phase is still this Job's run: the
	// journal just lacks its end message (systemd does not always log one).
	// The stored phase wins, and the run keeps selecting the pod's logs.
	if run != nil && jobPodPhaseFromRun(*run) != phase {
		adjusted := *run
		switch phase {
		case corev1.PodSucceeded:
			adjusted.State = cronruns.StateSucceeded
		case corev1.PodFailed:
			adjusted.State = cronruns.StateFailed
		default:
			adjusted.State = cronruns.StateRunning
		}
		run = &adjusted
	}

	creation := job.CreationTimestamp
	var start *metav1.Time
	if run != nil {
		creation = metav1.NewTime(run.Start)
		start = &metav1.Time{Time: run.Start}
		annotations[cronRunInvocationAnnotation] = run.InvocationID
		if run.Unit != "" {
			annotations[cronRunUnitAnnotation] = run.Unit
		}
	}

	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              job.Name + jobPodSuffix,
			Namespace:         job.Namespace,
			UID:               jobPodUID(job),
			ResourceVersion:   jobPodResourceVersion(job, run),
			CreationTimestamp: creation,
			Labels:            labels,
			Annotations:       annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
				Controller: boolPtr(true),
			}},
		},
		Spec: *podSpec,
	}
	if s.config.Store != nil {
		// The derived Pod is already scheduled on the single node. The deferred
		// call runs after the status below is filled in, and leaves an
		// unschedulable (device/address wait) Pod unbound.
		defer s.config.Store.BindPodToNode(pod)
	}
	if pod.Spec.SecurityContext == nil {
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	pod.Status.Phase = phase
	pod.Status.StartTime = start
	// The Job's fixed address is known before its unit runs, so the derived
	// Pod reports it from the start. A hostNetwork Job reports the node
	// InternalIP, as a hostNetwork Pod does.
	if pod.Spec.HostNetwork {
		if nodeIP, ok := normalizePodIPv4(getInternalIP()); ok {
			pod.Status.PodIP = nodeIP
			pod.Status.PodIPs = []corev1.PodIP{{IP: nodeIP}}
		}
	} else if !quadlet.PodNetworkIsolated(&pod.Spec) {
		if ip, ok := normalizePodIPv4(job.Annotations[quadlet.AnnotationPodIP]); ok {
			pod.Status.PodIP = ip
			pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
		}
	}

	// A Job with init containers shows their state even before the app unit
	// has run, which is also the only state a restartPolicy Never Job has
	// when a plain init container failed.
	initStatuses := s.jobInitContainerStatuses(job, run)
	if len(initStatuses) > 0 {
		pod.Status.InitContainerStatuses = initStatuses
		complete, initFailed := initContainerStatusesFinished(&job.Spec.Template.Spec, initStatuses)
		switch {
		case initFailed && job.Spec.Template.Spec.RestartPolicy == corev1.RestartPolicyNever:
			pod.Status.Phase = corev1.PodFailed
		case !complete:
			pod.Status.Phase = corev1.PodPending
		}
	}

	if reason, message, ok := jobConfigWaitFromStatus(job); ok {
		// The Job is held back by a missing Secret or ConfigMap. The derived
		// Pod is what kubectl lists, so it carries the same waiting state a
		// stored Pod gets; no unit exists until the reference appears.
		pod.Status.Phase = corev1.PodPending
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:               configWaitConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: job.CreationTimestamp,
		}}
		if containerName != "" {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  containerName,
				Image: containerImage,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
			}}
		}
		return pod
	}

	if cond, ok := jobIPWaitCondition(job); ok {
		// The namespace subnet is full: the Job has no unit and its derived
		// Pod is Pending with the server-owned scheduling reason.
		pod.Status.Phase = corev1.PodPending
		pod.Status.Conditions = []corev1.PodCondition{cond}
		return pod
	}

	if device, ok := jobDeviceWaitFromStatus(job); ok {
		// The Job is held back by an unavailable host device. The derived Pod
		// shows the same PodScheduled=False condition a stored Pod gets.
		pod.Status.Phase = corev1.PodPending
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             deviceWaitReason,
			Message:            deviceWaitMessage(device),
			LastTransitionTime: job.CreationTimestamp,
		}}
		return pod
	}

	if run == nil {
		return pod
	}

	status := corev1.ContainerStatus{Name: containerName, Image: containerImage}
	end := run.End
	if end.IsZero() {
		end = run.Start
	}
	switch run.State {
	case cronruns.StateSucceeded:
		status.State.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   finishedExitCode(*run, 0),
			Reason:     "Completed",
			StartedAt:  metav1.NewTime(run.Start),
			FinishedAt: metav1.NewTime(end),
		}
	case cronruns.StateFailed:
		status.State.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   finishedExitCode(*run, 1),
			Reason:     "Error",
			StartedAt:  metav1.NewTime(run.Start),
			FinishedAt: metav1.NewTime(end),
		}
	default:
		status.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(run.Start)}
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
	return pod
}

func jobPodPhaseFromRun(run cronruns.Run) corev1.PodPhase {
	switch run.State {
	case cronruns.StateSucceeded:
		return corev1.PodSucceeded
	case cronruns.StateFailed:
		return corev1.PodFailed
	default:
		return corev1.PodRunning
	}
}

// jobPodPhaseFromStatus maps the counts the sync loop stores from the
// systemd unit state to a Pod phase.
func jobPodPhaseFromStatus(job *batchv1.Job) corev1.PodPhase {
	switch {
	case job.Status.Active > 0:
		return corev1.PodRunning
	case job.Status.Succeeded > 0:
		return corev1.PodSucceeded
	case job.Status.Failed > 0:
		return corev1.PodFailed
	default:
		return corev1.PodPending
	}
}

func jobPodUID(job *batchv1.Job) types.UID {
	seed := string(job.UID)
	if seed == "" {
		seed = job.Namespace + "/" + job.Name
	}
	return cronRunPodUID(seed)
}

func jobPodResourceVersion(job *batchv1.Job, run *cronruns.Run) string {
	if run != nil {
		return cronRunResourceVersion("job-pod", *run)
	}
	if job.ResourceVersion != "" {
		return job.ResourceVersion
	}
	sum := sha256.Sum256([]byte("job-pod\x00" + job.Namespace + "/" + job.Name))
	return fmt.Sprintf("%x", sum[:8])
}
