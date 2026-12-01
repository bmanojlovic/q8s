package server

import (
	"context"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/cronruns"
	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/systemd"
)

// unitState reads one systemd unit. Tests can inject Config.UnitState; a
// server without systemd has no state to report.
func (s *Server) unitState(name string) (*systemd.UnitState, error) {
	if s.config.UnitState != nil {
		return s.config.UnitState(name)
	}
	if s.config.Manager != nil {
		return s.config.Manager.UnitState(name)
	}
	return nil, nil
}

// jobInitContainerStatuses derives status.initContainerStatuses of a Job pod.
// A finished run reports every init container as completed, matching the
// journal-derived app status. The current run reads the plain init unit's
// systemd state, exactly like the Pod shape does: quadlet runs a plain init
// container with --rm, so a finished one is gone from the Podman listing.
func (s *Server) jobInitContainerStatuses(job *batchv1.Job, run *cronruns.Run) []corev1.ContainerStatus {
	spec := &job.Spec.Template.Spec
	if len(spec.InitContainers) == 0 {
		return nil
	}
	if run != nil && run.State != cronruns.StateRunning {
		return finishedInitContainerStatuses(spec, *run)
	}
	statuses := make([]corev1.ContainerStatus, 0, len(spec.InitContainers))
	seenUnit := false
	for _, c := range spec.InitContainers {
		unit, _ := s.unitState(names.Host(names.KindJobPodContainerService, job.Namespace, job.Name, c.Name))
		if unit != nil {
			seenUnit = true
		}
		statuses = append(statuses, initContainerStatusFromUnit(c, unit))
	}
	if !seenUnit && run != nil {
		// The app unit is running, so the init containers must have finished
		// even on a host where their own units cannot be read (for example a
		// server without a systemd manager).
		return cronRunInitContainerStatuses(spec, *run)
	}
	return statuses
}

// cronRunInitContainerStatuses is jobInitContainerStatuses for a CronJob run.
// A run object only exists once the app unit has run, so the app running means
// the plain init containers completed; a finished run reports all of them as
// terminated.
func cronRunInitContainerStatuses(spec *corev1.PodSpec, run cronruns.Run) []corev1.ContainerStatus {
	if len(spec.InitContainers) == 0 {
		return nil
	}
	if run.State != cronruns.StateRunning {
		return finishedInitContainerStatuses(spec, run)
	}
	start := metav1.NewTime(run.Start)
	statuses := make([]corev1.ContainerStatus, 0, len(spec.InitContainers))
	for _, c := range spec.InitContainers {
		status := corev1.ContainerStatus{Name: c.Name, Image: c.Image}
		if quadlet.IsNativeSidecar(c) {
			status.State.Running = &corev1.ContainerStateRunning{StartedAt: start}
			status.Started = boolPtr(true)
		} else {
			status.State.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   0,
				Reason:     "Completed",
				StartedAt:  start,
				FinishedAt: start,
			}
			status.Started = boolPtr(true)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

func finishedInitContainerStatuses(spec *corev1.PodSpec, run cronruns.Run) []corev1.ContainerStatus {
	start := metav1.NewTime(run.Start)
	end := metav1.NewTime(run.End)
	if run.End.IsZero() {
		end = start
	}
	statuses := make([]corev1.ContainerStatus, 0, len(spec.InitContainers))
	for _, c := range spec.InitContainers {
		statuses = append(statuses, corev1.ContainerStatus{
			Name:  c.Name,
			Image: c.Image,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode:   0,
				Reason:     "Completed",
				StartedAt:  start,
				FinishedAt: end,
			}},
			Started: boolPtr(true),
		})
	}
	return statuses
}

// initContainerStatusFromUnit maps one init container unit to a Kubernetes
// container status. A plain init container is active once it completed
// (RemainAfterExit); a native sidecar is running while its unit is active and
// terminated after the pod stopped it.
func initContainerStatusFromUnit(c corev1.Container, unit *systemd.UnitState) corev1.ContainerStatus {
	status := corev1.ContainerStatus{Name: c.Name, Image: c.Image}
	if unit == nil {
		status.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		return status
	}
	status.RestartCount = int32(unit.NRestarts)
	started := metav1.NewTime(unit.MainStart)
	sidecar := quadlet.IsNativeSidecar(c)
	switch unit.Active {
	case "active", "activating":
		if sidecar {
			status.State.Running = &corev1.ContainerStateRunning{StartedAt: started}
			status.Started = boolPtr(true)
			return status
		}
		if unit.Active == "activating" {
			status.State.Running = &corev1.ContainerStateRunning{StartedAt: started}
			status.Started = boolPtr(true)
			return status
		}
		status.State.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   0,
			Reason:     "Completed",
			StartedAt:  started,
			FinishedAt: metav1.NewTime(unit.MainExit),
		}
		status.Started = boolPtr(true)
	case "failed":
		status.State.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   int32(unit.ExitCode),
			Reason:     "Error",
			StartedAt:  started,
			FinishedAt: metav1.NewTime(unit.MainExit),
		}
		status.Started = boolPtr(true)
	case "inactive":
		if unit.MainStart.IsZero() {
			status.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
			return status
		}
		switch unit.Result {
		case "success":
			status.State.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   0,
				Reason:     "Completed",
				StartedAt:  started,
				FinishedAt: metav1.NewTime(unit.MainExit),
			}
			status.Started = boolPtr(true)
		case "exit-code", "signal", "core-dump", "watchdog", "timeout":
			status.State.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   int32(unit.ExitCode),
				Reason:     "Error",
				StartedAt:  started,
				FinishedAt: metav1.NewTime(unit.MainExit),
			}
			status.Started = boolPtr(true)
		default:
			status.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		}
	default:
		status.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
	}
	return status
}

// initContainerStatusesFinished reports whether every init container no longer
// blocks the pod and whether a plain one failed. It mirrors initProgress in
// cmd/q8s: a native sidecar only has to have started.
func initContainerStatusesFinished(spec *corev1.PodSpec, statuses []corev1.ContainerStatus) (complete, failed bool) {
	byName := make(map[string]corev1.ContainerStatus, len(statuses))
	for _, cs := range statuses {
		byName[cs.Name] = cs
	}
	complete = true
	for _, c := range spec.InitContainers {
		cs := byName[c.Name]
		if quadlet.IsNativeSidecar(c) {
			if !(cs.Started != nil && *cs.Started) && cs.State.Running == nil && cs.State.Terminated == nil {
				complete = false
			}
			continue
		}
		if cs.State.Terminated != nil {
			if cs.State.Terminated.ExitCode != 0 {
				failed = true
				complete = false
			}
			continue
		}
		complete = false
	}
	return complete, failed
}

// jobInitFailedWithNever returns true when a plain init container of a
// restartPolicy Never Job failed, which is the case where the app unit never
// starts and no journal run exists.
func jobInitFailedWithNever(job *batchv1.Job, statuses []corev1.ContainerStatus) bool {
	if job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever || len(statuses) == 0 {
		return false
	}
	_, failed := initContainerStatusesFinished(&job.Spec.Template.Spec, statuses)
	return failed
}

// initContainerByName returns the init container with the requested name.
func initContainerByName(spec *corev1.PodSpec, name string) (corev1.Container, bool) {
	for _, c := range spec.InitContainers {
		if c.Name == name {
			return c, true
		}
	}
	return corev1.Container{}, false
}

// initRunInvocation returns the invocation id of the unit run that belongs to
// appStart. A Job or CronJob log request for an init container cannot use the
// app run's invocation id: the init container is a different unit. The newest
// init run that started before the app run is the one this app run waited for.
func (s *Server) initRunInvocation(ctx context.Context, unit string, appStart time.Time) string {
	src := s.config.CronRuns
	if src == nil || unit == "" || appStart.IsZero() {
		return ""
	}
	runs, err := src.RunsForUnit(ctx, unit)
	if err != nil {
		return ""
	}
	for _, r := range runs {
		if !r.Start.After(appStart) {
			return r.InvocationID
		}
	}
	if len(runs) > 0 {
		return runs[len(runs)-1].InvocationID
	}
	return ""
}
