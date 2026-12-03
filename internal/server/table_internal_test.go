package server

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodsTableRestarts(t *testing.T) {
	finished := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	pod := func(name string, statuses ...corev1.ContainerStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", CreationTimestamp: metav1.Now()},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "img"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: statuses},
		}
	}

	tbl := podsToTable([]*corev1.Pod{
		pod("none"),
		pod("plain", corev1.ContainerStatus{Name: "app", RestartCount: 2}),
		pod("aged", corev1.ContainerStatus{
			Name:         "app",
			RestartCount: 2,
			LastTerminationState: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: finished},
			},
		}),
	}, "1")

	def := tbl.ColumnDefinitions[3]
	if def.Name != "Restarts" || def.Type != "string" {
		t.Fatalf("Restarts column = %+v, want name Restarts and type string", def)
	}

	want := []string{"0", "2", "2 (5m ago)"}
	if len(tbl.Rows) != len(want) {
		t.Fatalf("rows = %d, want %d", len(tbl.Rows), len(want))
	}
	for i, w := range want {
		got, ok := tbl.Rows[i].Cells[3].(string)
		if !ok {
			t.Fatalf("row %d restarts cell is %T, want string", i, tbl.Rows[i].Cells[3])
		}
		if got != w {
			t.Errorf("row %d restarts = %q, want %q", i, got, w)
		}
	}
}

func TestPodsTableRestartsUsesMostRecentFinished(t *testing.T) {
	older := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	newer := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "a", Image: "img-a"},
			{Name: "b", Image: "img-b"},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "a", RestartCount: 1, LastTerminationState: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: older},
			}},
			{Name: "b", RestartCount: 1, LastTerminationState: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: newer},
			}},
		}},
	}

	tbl := podsToTable([]*corev1.Pod{p}, "1")
	if got := tbl.Rows[0].Cells[3]; got != "2 (2m ago)" {
		t.Errorf("restarts = %v, want %q", got, "2 (2m ago)")
	}
}

func TestPodStatusContainerStates(t *testing.T) {
	cases := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{
			name: "creating",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "app",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}},
			}},
			want: "ContainerCreating",
		},
		{
			name: "running",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "app",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
				}},
			}},
			want: "Running",
		},
		{
			name: "crashloop",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:         "app",
					RestartCount: 2,
					State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
					},
				}},
			}},
			want: "CrashLoopBackOff",
		},
		{
			// Running again after crashes: kubectl shows Running, not the
			// last run's failure.
			name: "running after crashes",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:         "app",
					RestartCount: 645,
					State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"},
					},
				}},
			}},
			want: "Running",
		},
		{
			name: "unschedulable",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				Phase:      corev1.PodPending,
				Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "app",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}},
			}},
			want: "Pending",
		},
	}
	for _, tc := range cases {
		if got := podStatus(tc.pod); got != tc.want {
			t.Errorf("%s: podStatus = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func initTablePod(name string, phase corev1.PodPhase, appReady bool, initStatuses ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec: corev1.PodSpec{
			Containers:     []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{{Name: "first", Image: "busybox:1.36"}, {Name: "second", Image: "busybox:1.36"}},
		},
		Status: corev1.PodStatus{
			Phase:                 phase,
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "demo-app", Image: "nginx:latest", Ready: appReady}},
			InitContainerStatuses: initStatuses,
		},
	}
}

func terminatedInit(name string, exitCode int32, restarts int32) corev1.ContainerStatus {
	cs := corev1.ContainerStatus{
		Name:         name,
		Image:        "busybox:1.36",
		RestartCount: restarts,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: exitCode,
		}},
	}
	if exitCode != 0 {
		cs.LastTerminationState = cs.State
	}
	return cs
}

func TestPodStatusInitContainers(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{
			name: "Init:0/2",
			pod:  initTablePod("demo", corev1.PodPending, false),
			want: "Init:0/2",
		},
		{
			name: "Init:1/2",
			pod: initTablePod("demo", corev1.PodPending, false,
				terminatedInit("first", 0, 0),
				corev1.ContainerStatus{Name: "second", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}),
			want: "Init:1/2",
		},
		{
			name: "Init:Error",
			pod: initTablePod("demo", corev1.PodFailed, false,
				terminatedInit("first", 2, 0)),
			want: "Init:Error",
		},
		{
			name: "Init:CrashLoopBackOff",
			pod: initTablePod("demo", corev1.PodPending, false,
				terminatedInit("first", 2, 3)),
			want: "Init:CrashLoopBackOff",
		},
		{
			name: "running once initialized",
			pod: initTablePod("demo", corev1.PodRunning, true,
				terminatedInit("first", 0, 0),
				terminatedInit("second", 0, 0)),
			want: "Running",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := podStatus(tc.pod); got != tc.want {
				t.Fatalf("podStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPodsTableReadyIgnoresInitContainers(t *testing.T) {
	// A completed init container is ready, but READY still counts only app
	// containers, so the pod is 0/1 until its app container is ready.
	first := terminatedInit("first", 0, 0)
	first.Ready = true
	pod := initTablePod("demo", corev1.PodPending, false, first)
	tbl := podsToTable([]*corev1.Pod{pod}, "1")
	if len(tbl.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(tbl.Rows))
	}
	if got := tbl.Rows[0].Cells[1]; got != "0/1" {
		t.Fatalf("READY = %v, want 0/1", got)
	}
	if got := tbl.Rows[0].Cells[2]; got != "Init:1/2" {
		t.Fatalf("STATUS = %v, want Init:1/2", got)
	}
}

func TestPodsTableReadyZeroWhileInitializing(t *testing.T) {
	pod := initTablePod("demo", corev1.PodPending, true,
		terminatedInit("first", 0, 0),
		corev1.ContainerStatus{Name: "second", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
	tbl := podsToTable([]*corev1.Pod{pod}, "1")
	if got := tbl.Rows[0].Cells[1]; got != "0/1" {
		t.Fatalf("READY = %v, want 0/1 while the pod initializes", got)
	}
}
