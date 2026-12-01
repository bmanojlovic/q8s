package server

import (
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
	"q8s/internal/systemd"
)

func initJobWithPolicy(policy corev1.RestartPolicy) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy:  policy,
			InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}},
			Containers:     []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		}}},
	}
}

func TestJobInitFailedWithNever(t *testing.T) {
	failed := initContainerStatusFromUnit(corev1.Container{Name: "prepare", Image: "busybox:1.36"},
		&systemd.UnitState{Active: "failed", Result: "exit-code", ExitCode: 2})

	never := initJobWithPolicy(corev1.RestartPolicyNever)
	if !jobInitFailedWithNever(never, []corev1.ContainerStatus{failed}) {
		t.Fatal("a failed plain init under Never was not reported as a failed Job")
	}
	onFailure := initJobWithPolicy(corev1.RestartPolicyOnFailure)
	if jobInitFailedWithNever(onFailure, []corev1.ContainerStatus{failed}) {
		t.Fatal("a failed plain init under OnFailure must be retried, not fail the Job")
	}
}

func TestUpdateJobStatusSetsFailedCondition(t *testing.T) {
	st := store.New()
	if _, err := st.CreateJob(initJobWithPolicy(corev1.RestartPolicyNever)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	st.UpdateJobStatus("default", "batch", 0, 0, 1)
	job, err := st.GetJob("default", "batch")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status.Failed != 1 {
		t.Fatalf("status.failed = %d, want 1", job.Status.Failed)
	}
	found := false
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			found = true
		}
	}
	if !found {
		t.Fatalf("no Failed condition: %+v", job.Status.Conditions)
	}
}

func TestInitContainerStatusFromUnitFinishedAt(t *testing.T) {
	start := time.Unix(1700000100, 0)
	exit := time.Unix(1700000160, 0)
	status := initContainerStatusFromUnit(
		corev1.Container{Name: "prepare", Image: "busybox:1.36"},
		&systemd.UnitState{Active: "inactive", Result: "success", MainStart: start, MainExit: exit})
	terminated := status.State.Terminated
	if terminated == nil {
		t.Fatalf("state = %+v, want terminated", status.State)
	}
	if !terminated.StartedAt.Time.Equal(start) {
		t.Errorf("startedAt = %v, want %v", terminated.StartedAt, start)
	}
	if !terminated.FinishedAt.Time.Equal(exit) {
		t.Errorf("finishedAt = %v, want %v", terminated.FinishedAt, exit)
	}

	// No exit timestamp in systemd means no finishedAt.
	status = initContainerStatusFromUnit(
		corev1.Container{Name: "prepare", Image: "busybox:1.36"},
		&systemd.UnitState{Active: "inactive", Result: "success", MainStart: start})
	if !status.State.Terminated.FinishedAt.IsZero() {
		t.Errorf("finishedAt = %v, want zero without a systemd timestamp", status.State.Terminated.FinishedAt)
	}
}
