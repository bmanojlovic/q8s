package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

// fakeUnitManager answers UnitState from a map and records reset and start
// calls, so the reconcile loop can be tested without systemd.
type fakeUnitManager struct {
	mu     sync.Mutex
	states map[string]*systemd.UnitState
	resets []string
	starts []string
}

func newFakeUnitManager(states map[string]*systemd.UnitState) *fakeUnitManager {
	return &fakeUnitManager{states: states}
}

func (f *fakeUnitManager) UnitState(name string) (*systemd.UnitState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.states[name]
	if !ok {
		return nil, nil
	}
	copied := *state
	return &copied, nil
}

func (f *fakeUnitManager) ResetFailedUnit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, name)
	return nil
}

func (f *fakeUnitManager) StartUnit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, name)
	return nil
}

func (f *fakeUnitManager) calls() (resets, starts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resets...), append([]string(nil), f.starts...)
}

// gatedRetrier returns a retrier whose timers only fire when the test closes
// the returned gate. The after call count shows how many retries were
// scheduled.
func gatedRetrier(t *testing.T, policy crashLoopBackoffPolicy) (*unitRetrier, chan time.Time, *atomic.Int32, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gate := make(chan time.Time)
	var scheduled atomic.Int32
	retrier := newUnitRetrier(ctx)
	retrier.policy = policy
	retrier.after = func(time.Duration) <-chan time.Time {
		scheduled.Add(1)
		return gate
	}
	return retrier, gate, &scheduled, cancel
}

func crashLoopTestPod(name string, policy corev1.RestartPolicy, restartCount int32, finished time.Time) *corev1.Pod {
	started := finished.Add(-time.Minute)
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{
			RestartPolicy: policy,
			Containers:    []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				Image:        "example.com/demo-app:1",
				RestartCount: restartCount,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   1,
					Reason:     "Error",
					StartedAt:  metav1.NewTime(started),
					FinishedAt: metav1.NewTime(finished),
				}},
			}},
		},
	}
}

func waitForCalls(t *testing.T, fake *fakeUnitManager, wantResets int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resets, _ := fake.calls()
		if len(resets) >= wantResets {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	resets, starts := fake.calls()
	t.Fatalf("timed out waiting for %d reset(s), got resets=%v starts=%v", wantResets, resets, starts)
}

// TestCrashLoopRetryAfterBackoff drives one reconcile pass with a failed unit
// and restartPolicy Always: nothing happens before the backoff, then the unit
// is reset and started once.
func TestCrashLoopRetryAfterBackoff(t *testing.T) {
	st := store.New()
	now := time.Now()
	pod, err := st.CreatePod(crashLoopTestPod("demo-app", corev1.RestartPolicyAlways, 3, now))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Sub: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)

	if resets, starts := fake.calls(); len(resets) != 0 || len(starts) != 0 {
		t.Fatalf("retry ran before the backoff: resets=%v starts=%v", resets, starts)
	}
	if got := scheduled.Load(); got != 1 {
		t.Fatalf("scheduled retries = %d, want 1", got)
	}

	close(gate)
	waitForCalls(t, fake, 1)
	resets, starts := fake.calls()
	if len(resets) != 1 || resets[0] != unit {
		t.Fatalf("resets = %v, want [%s]", resets, unit)
	}
	if len(starts) != 1 || starts[0] != unit {
		t.Fatalf("starts = %v, want [%s]", starts, unit)
	}
}

// TestCrashLoopRetryNeverPolicy proves restartPolicy Never is left alone.
func TestCrashLoopRetryNeverPolicy(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(crashLoopTestPod("never", corev1.RestartPolicyNever, 3, time.Now()))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	close(gate)
	time.Sleep(20 * time.Millisecond)

	if got := scheduled.Load(); got != 0 {
		t.Fatalf("scheduled retries = %d, want 0 for restartPolicy Never", got)
	}
	if resets, starts := fake.calls(); len(resets) != 0 || len(starts) != 0 {
		t.Fatalf("retry ran for restartPolicy Never: resets=%v starts=%v", resets, starts)
	}
}

// TestCrashLoopRetrySkipsJobPod proves a Job-owned pod is not retried; Job
// failure semantics belong to the Job.
func TestCrashLoopRetrySkipsJobPod(t *testing.T) {
	st := store.New()
	pod := crashLoopTestPod("job-run", corev1.RestartPolicyAlways, 3, time.Now())
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "batch"}}
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, created.Namespace, created.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	close(gate)
	time.Sleep(20 * time.Millisecond)

	if got := scheduled.Load(); got != 0 {
		t.Fatalf("scheduled retries = %d, want 0 for a Job-owned pod", got)
	}
	if resets, starts := fake.calls(); len(resets) != 0 || len(starts) != 0 {
		t.Fatalf("retry ran for a Job-owned pod: resets=%v starts=%v", resets, starts)
	}
}

// TestCrashLoopRetrySkipsDeletedPod proves a pod deleted while the backoff
// runs is never restarted.
func TestCrashLoopRetrySkipsDeletedPod(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(crashLoopTestPod("gone", corev1.RestartPolicyAlways, 2, time.Now()))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, _, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	if err := st.DeletePod(pod.Namespace, pod.Name); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	close(gate)
	time.Sleep(50 * time.Millisecond)

	if resets, starts := fake.calls(); len(resets) != 0 || len(starts) != 0 {
		t.Fatalf("retry ran for a deleted pod: resets=%v starts=%v", resets, starts)
	}
}

// TestCrashLoopRetryAtMostOnce proves repeated reconcile passes schedule only
// one retry goroutine per unit.
func TestCrashLoopRetryAtMostOnce(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(crashLoopTestPod("once", corev1.RestartPolicyAlways, 1, time.Now()))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	reconcileOnce(st, fake, nil, retrier)
	reconcileOnce(st, fake, nil, retrier)
	if got := scheduled.Load(); got != 1 {
		t.Fatalf("scheduled retries = %d, want exactly 1", got)
	}

	close(gate)
	waitForCalls(t, fake, 1)
	resets, starts := fake.calls()
	if len(resets) != 1 || len(starts) != 1 {
		t.Fatalf("resets=%v starts=%v, want one each", resets, starts)
	}
}

// TestCrashLoopWaitingStatus proves the waiting container status and kubectl
// status carry CrashLoopBackOff and kubelet's back-off message.
func TestCrashLoopWaitingStatus(t *testing.T) {
	st := store.New()
	now := time.Now()
	pod, err := st.CreatePod(crashLoopTestPod("waiting", corev1.RestartPolicyAlways, 2, now))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, _, _, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)

	got, err := st.GetPod(pod.Namespace, pod.Name)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if len(got.Status.ContainerStatuses) != 1 {
		t.Fatalf("container statuses = %d, want 1", len(got.Status.ContainerStatuses))
	}
	cs := got.Status.ContainerStatuses[0]
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != "CrashLoopBackOff" {
		t.Fatalf("state = %+v, want Waiting CrashLoopBackOff", cs.State)
	}
	want := "back-off 40s restarting failed container=app pod=waiting"
	if cs.State.Waiting.Message != want {
		t.Fatalf("message = %q, want %q", cs.State.Waiting.Message, want)
	}
	if cs.Ready || (cs.Started != nil && *cs.Started) {
		t.Fatalf("waiting container should not be ready or started: %+v", cs)
	}
}

// TestCrashLoopBackoffSchedule covers the doubling schedule, the 5 min cap and
// the reset after a run of 10 min or more.
func TestCrashLoopBackoffSchedule(t *testing.T) {
	policy := defaultCrashLoopBackoffPolicy
	finished := time.Now()
	longRun := &corev1.ContainerStateTerminated{
		StartedAt:  metav1.NewTime(finished.Add(-10 * time.Minute)),
		FinishedAt: metav1.NewTime(finished),
	}
	shortRun := &corev1.ContainerStateTerminated{
		StartedAt:  metav1.NewTime(finished.Add(-time.Minute)),
		FinishedAt: metav1.NewTime(finished),
	}
	cases := []struct {
		name         string
		restartCount int32
		last         *corev1.ContainerStateTerminated
		want         time.Duration
	}{
		{"first failure", 0, nil, 10 * time.Second},
		{"one restart", 1, shortRun, 20 * time.Second},
		{"second failure", 2, shortRun, 40 * time.Second},
		{"third failure", 3, shortRun, 80 * time.Second},
		{"fourth failure", 4, shortRun, 160 * time.Second},
		{"capped", 20, shortRun, 5 * time.Minute},
		{"reaches the cap", 5, shortRun, 5 * time.Minute},
		{"reset after long run", 8, longRun, 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := crashLoopBackoff(tc.restartCount, tc.last, policy); got != tc.want {
				t.Fatalf("crashLoopBackoff(%d) = %v, want %v", tc.restartCount, got, tc.want)
			}
		})
	}
}

// TestCrashLoopWaitUsesLastTermination proves the wait is measured from the
// last termination, so a unit that has been failed longer than its backoff is
// retried immediately.
func TestCrashLoopWaitUsesLastTermination(t *testing.T) {
	policy := defaultCrashLoopBackoffPolicy
	now := time.Now()
	last := &corev1.ContainerStateTerminated{
		StartedAt:  metav1.NewTime(now.Add(-time.Minute)),
		FinishedAt: metav1.NewTime(now.Add(-30 * time.Second)),
	}
	backoff, wait := crashLoopWait(3, last, policy, now)
	if backoff != 80*time.Second {
		t.Fatalf("backoff = %v, want 80s", backoff)
	}
	if wait != 50*time.Second {
		t.Fatalf("wait = %v, want 50s", wait)
	}

	backoff, wait = crashLoopWait(3, last, policy, now.Add(2*time.Minute))
	if backoff != 80*time.Second || wait != 0 {
		t.Fatalf("expired backoff = (%v, %v), want (80s, 0)", backoff, wait)
	}
}

// TestPodShapeCrashLoopCandidatesMemberUnit proves a failed member service of
// a Podman pod is the unit that is reset and started.
func TestPodShapeCrashLoopCandidatesMemberUnit(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/demo-app:1"},
				{Name: "sidecar", Image: "example.com/demo-app:2"},
			},
		},
	}
	appUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "app")
	sidecarUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "sidecar")
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		appUnit: {Active: "failed", Result: "exit-code"},
	})
	infos := []podman.ContainerInfo{{
		State:  "running",
		Labels: map[string]string{"io.kubernetes.container.name": "sidecar"},
	}}
	candidates := podShapeCrashLoopCandidates(pod, infos, true, fake)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %+v, want the failed app member only", candidates)
	}
	if candidates[0].unit != appUnit {
		t.Fatalf("candidate unit = %s, want %s", candidates[0].unit, appUnit)
	}
	if len(candidates[0].containers) != 1 || candidates[0].containers[0] != "app" {
		t.Fatalf("candidate containers = %v, want [app]", candidates[0].containers)
	}
	if candidates[0].unit == sidecarUnit {
		t.Fatal("a running sidecar must not be a retry candidate")
	}
}

// TestPodShapeCrashLoopCandidatesPodUnit proves a failed .pod service is reset
// and started too.
func TestPodShapeCrashLoopCandidatesPodUnit(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/demo-app:1"},
				{Name: "sidecar", Image: "example.com/demo-app:2"},
			},
		},
	}
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		podUnit: {Active: "failed", Result: "start-limit-hit"},
	})
	candidates := podShapeCrashLoopCandidates(pod, nil, true, fake)
	if len(candidates) != 1 || candidates[0].unit != podUnit {
		t.Fatalf("candidates = %+v, want the failed .pod unit", candidates)
	}
	if len(candidates[0].containers) != 0 {
		t.Fatalf("pod-unit candidate containers = %v, want all app containers", candidates[0].containers)
	}
}

// TestPodShapeHealthyPodNoUnitQuery proves a Podman pod with every app
// container running costs no extra systemctl query.
func TestPodShapeHealthyPodNoUnitQuery(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/demo-app:1"},
				{Name: "sidecar", Image: "example.com/demo-app:2"},
			},
		},
	}
	infos := []podman.ContainerInfo{
		{State: "running", Labels: map[string]string{"io.kubernetes.container.name": "app"}},
		{State: "running", Labels: map[string]string{"io.kubernetes.container.name": "sidecar"}},
	}
	fake := newFakeUnitManager(nil)
	if candidates := podShapeCrashLoopCandidates(pod, infos, true, fake); len(candidates) != 0 {
		t.Fatalf("candidates = %+v, want none for a healthy pod", candidates)
	}
}

// TestCrashLoopMessageKeepsKubeletShape guards the exact wording operators
// match on in kubectl output.
func TestCrashLoopMessageKeepsKubeletShape(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "demo-app"}}
	msg := crashLoopMessage(pod, "app", 40*time.Second)
	if !strings.HasPrefix(msg, "back-off 40s restarting failed container=app pod=demo-app") {
		t.Fatalf("message = %q", msg)
	}
}

// TestCrashLoopRetrySkipsJobUnit proves a failed Job unit is not retried by
// the pod crash-loop pass. Jobs keep their own failure semantics.
func TestCrashLoopRetrySkipsJobUnit(t *testing.T) {
	st := store.New()
	job, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyOnFailure,
			Containers:    []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		}}},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	unit := names.Host(names.KindJobService, job.Namespace, job.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		unit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	close(gate)
	time.Sleep(20 * time.Millisecond)

	if got := scheduled.Load(); got != 0 {
		t.Fatalf("scheduled retries = %d, want 0 for a Job unit", got)
	}
	if resets, starts := fake.calls(); len(resets) != 0 || len(starts) != 0 {
		t.Fatalf("retry ran for a Job unit: resets=%v starts=%v", resets, starts)
	}
}

// TestCrashLoopRetrySkipsOnFailureCleanExit proves OnFailure does not retry a
// unit whose result is success.
func TestCrashLoopRetrySkipsOnFailureCleanExit(t *testing.T) {
	if restartPolicyRetries(&corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure}}, &systemd.UnitState{Result: "success"}) {
		t.Fatal("OnFailure must not retry a unit with result=success")
	}
	if !restartPolicyRetries(&corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure}}, &systemd.UnitState{Result: "exit-code"}) {
		t.Fatal("OnFailure must retry a failed exit")
	}
}

// TestCrashLoopRetryPodShapeMemberUnit drives a Podman pod through the
// reconcile pass: the failed member service is reset and started.
func TestCrashLoopRetryPodShapeMemberUnit(t *testing.T) {
	st := store.New()
	now := time.Now()
	pod := crashLoopTestPod("multi", corev1.RestartPolicyAlways, 0, now)
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "sidecar", Image: "example.com/demo-app:2"})
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name:         "sidecar",
		Image:        "example.com/demo-app:2",
		RestartCount: 0,
	})
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	appUnit := names.Host(names.KindPodContainerService, created.Namespace, created.Name, "app")
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		appUnit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	if got := scheduled.Load(); got != 1 {
		t.Fatalf("scheduled retries = %d, want 1 for the failed member", got)
	}
	close(gate)
	waitForCalls(t, fake, 1)
	resets, starts := fake.calls()
	if len(resets) != 1 || resets[0] != appUnit || len(starts) != 1 || starts[0] != appUnit {
		t.Fatalf("resets=%v starts=%v, want [%s] each", resets, starts, appUnit)
	}
}

// TestCrashLoopRetryPodShapePodUnit proves a failed .pod unit is reset and
// started itself.
func TestCrashLoopRetryPodShapePodUnit(t *testing.T) {
	st := store.New()
	pod := crashLoopTestPod("multi", corev1.RestartPolicyAlways, 0, time.Now())
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "sidecar", Image: "example.com/demo-app:2"})
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: "sidecar"})
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	podUnit := names.Host(names.KindPodUnit, created.Namespace, created.Name)
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		podUnit: {Active: "failed", Result: "start-limit-hit"},
	})
	retrier, gate, scheduled, _ := gatedRetrier(t, defaultCrashLoopBackoffPolicy)

	reconcileOnce(st, fake, nil, retrier)
	if got := scheduled.Load(); got != 1 {
		t.Fatalf("scheduled retries = %d, want 1 for the failed .pod unit", got)
	}
	close(gate)
	waitForCalls(t, fake, 1)
	resets, starts := fake.calls()
	if len(resets) != 1 || resets[0] != podUnit || len(starts) != 1 || starts[0] != podUnit {
		t.Fatalf("resets=%v starts=%v, want [%s] each", resets, starts, podUnit)
	}
}

// TestPodShapeCrashLoopCandidatesPodUnitFirst proves a failed .pod service is
// the only candidate while it is failed, so a member retry cannot race it.
func TestPodShapeCrashLoopCandidatesPodUnitFirst(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/demo-app:1"},
				{Name: "sidecar", Image: "example.com/demo-app:2"},
			},
		},
	}
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	appUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "app")
	fake := newFakeUnitManager(map[string]*systemd.UnitState{
		podUnit: {Active: "failed", Result: "start-limit-hit"},
		appUnit: {Active: "failed", Result: "start-limit-hit"},
	})
	candidates := podShapeCrashLoopCandidates(pod, nil, true, fake)
	if len(candidates) != 1 || candidates[0].unit != podUnit {
		t.Fatalf("candidates = %+v, want only the failed .pod unit", candidates)
	}
}

// TestUnitPhaseCrashLoopStaysRunning: a failed unit of a pod that restarts its
// containers is Running (CrashLoopBackOff), as with the kubelet; Never and Job
// pods still fail.
func TestUnitPhaseCrashLoopStaysRunning(t *testing.T) {
	failed := &systemd.UnitState{Active: "failed", Result: "start-limit-hit"}
	for _, tc := range []struct {
		policy corev1.RestartPolicy
		job    bool
		want   corev1.PodPhase
	}{
		{corev1.RestartPolicyAlways, false, corev1.PodRunning},
		{"", false, corev1.PodRunning},
		{corev1.RestartPolicyOnFailure, false, corev1.PodRunning},
		{corev1.RestartPolicyNever, false, corev1.PodFailed},
		{corev1.RestartPolicyAlways, true, corev1.PodFailed},
	} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: tc.policy}}
		if tc.job {
			pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "j"}}
		}
		if got := unitPhase(pod, failed, nil); got != tc.want {
			t.Errorf("policy %q job=%v: phase %s, want %s", tc.policy, tc.job, got, tc.want)
		}
	}
}
