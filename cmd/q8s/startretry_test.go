package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

type scriptedUnitManager struct {
	mu      sync.Mutex
	states  map[string]*systemd.UnitState
	starts  []string
	onStart func(unit string, call int)
}

func newScriptedUnitManager(states map[string]*systemd.UnitState) *scriptedUnitManager {
	return &scriptedUnitManager{states: states}
}

func (m *scriptedUnitManager) UnitState(name string) (*systemd.UnitState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, ok := m.states[name]
	if !ok || state == nil {
		return nil, nil
	}
	copied := *state
	return &copied, nil
}

func (m *scriptedUnitManager) ResetFailedUnit(name string) error {
	return nil
}

func (m *scriptedUnitManager) StartUnit(name string) error {
	m.mu.Lock()
	m.starts = append(m.starts, name)
	call := len(m.starts)
	cb := m.onStart
	m.mu.Unlock()
	if cb != nil {
		cb(name, call)
	}
	return nil
}

func (m *scriptedUnitManager) setState(name string, state *systemd.UnitState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[name] = state
}

func (m *scriptedUnitManager) startCalls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.starts...)
}

type fakeTimer struct {
	due time.Time
	ch  chan time.Time
}

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1700000000, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, &fakeTimer{due: c.now.Add(d), ch: ch})
	return ch
}

func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func (c *fakeClock) waitPending(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if c.pending() >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d pending timer(s), got %d", n, c.pending())
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *fakeClock) Advance(t *testing.T, d time.Duration) {
	t.Helper()
	c.mu.Lock()
	c.now = c.now.Add(d)
	var fire []*fakeTimer
	remaining := c.timers[:0]
	for _, timer := range c.timers {
		if !timer.due.After(c.now) {
			fire = append(fire, timer)
		} else {
			remaining = append(remaining, timer)
		}
	}
	c.timers = remaining
	now := c.now
	c.mu.Unlock()
	for _, timer := range fire {
		timer.ch <- now
	}
}

func newStartRetryRetrier(t *testing.T, clock *fakeClock) (*unitRetrier, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	retrier := newUnitRetrier(ctx)
	retrier.after = clock.After
	retrier.now = clock.Now
	return retrier, cancel
}

func stubNoPodmanListing(t *testing.T) {
	t.Helper()
	old := listOwnedContainers
	listOwnedContainers = func() ([]podman.ContainerInfo, error) {
		return nil, errors.New("test: no podman listing")
	}
	t.Cleanup(func() {
		listOwnedContainers = old
	})
}

func createPodShapeStartRetryPod(t *testing.T, st *store.Store, name string, jobOwned bool) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second)),
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			InitContainers: []corev1.Container{
				{Name: "prepare", Image: "example.com/init:1"},
			},
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/app:1"},
			},
		},
	}
	if jobOwned {
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "batch/v1",
			Kind:       "Job",
			Name:       "batch",
		}}
	}
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return created
}

func createSingleStartRetryPod(t *testing.T, st *store.Store, name string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second)),
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers: []corev1.Container{
				{Name: "app", Image: "example.com/app:1"},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return created
}

func waitStartCalls(t *testing.T, fake *scriptedUnitManager, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if len(fake.startCalls()) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d start(s), got %v", want, fake.startCalls())
		}
		time.Sleep(time.Millisecond)
	}
}

func waitRetrierIdle(t *testing.T, retrier *unitRetrier) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		retrier.mu.Lock()
		active := len(retrier.active)
		retrier.mu.Unlock()
		if active == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for retrier to become idle, active=%d", active)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitContainerWaitingReason(t *testing.T, st *store.Store, ns, name, container, reason string) corev1.ContainerStateWaiting {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		pod, err := st.GetPod(ns, name)
		if err == nil {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == container && cs.State.Waiting != nil && cs.State.Waiting.Reason == reason {
					return *cs.State.Waiting
				}
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("timed out waiting for %s waiting reason %q: GetPod: %v", container, reason, err)
			}
			t.Fatalf("timed out waiting for %s waiting reason %q, pod status: %+v", container, reason, pod.Status)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStartRetryGivesUpAfterFiveAttempts(t *testing.T) {
	st := store.New()
	stubNoPodmanListing(t)
	pod := createPodShapeStartRetryPod(t, st, "stuck-app", false)
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	initUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "prepare")
	appUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "app")
	fake := newScriptedUnitManager(map[string]*systemd.UnitState{
		podUnit:  {Active: "active", Sub: "running"},
		initUnit: {Active: "active", Sub: "exited", Result: "success"},
		appUnit:  {Load: "loaded", Active: "inactive", Sub: "dead"},
	})
	clock := newFakeClock()
	retrier, _ := newStartRetryRetrier(t, clock)

	reconcileOnce(st, fake, nil, retrier)

	delays := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
	}
	for i, delay := range delays {
		clock.waitPending(t, 1)
		clock.Advance(t, delay)
		waitStartCalls(t, fake, i+1)
	}
	clock.waitPending(t, 1)
	clock.Advance(t, 16*time.Second)

	waiting := waitContainerWaitingReason(t, st, pod.Namespace, pod.Name, "app", "RunContainerError")
	wantMessage := "start of " + appUnit + " did not happen after 5 retries (systemd start job failed, e.g. a dependency); delete the pod to retry"
	if waiting.Message != wantMessage {
		t.Fatalf("waiting message = %q, want %q", waiting.Message, wantMessage)
	}
	starts := fake.startCalls()
	if len(starts) != 5 {
		t.Fatalf("StartUnit calls = %d (%v), want 5", len(starts), starts)
	}
	for _, unit := range starts {
		if unit != appUnit {
			t.Fatalf("StartUnit called for %s, want %s", unit, appUnit)
		}
	}

	reconcileOnce(st, fake, nil, retrier)
	time.Sleep(20 * time.Millisecond)
	if got := len(fake.startCalls()); got != 5 {
		t.Fatalf("a further reconcile started a new sequence: starts = %d, want 5", got)
	}
	if got := clock.pending(); got != 0 {
		t.Fatalf("a further reconcile scheduled %d timer(s), want 0", got)
	}
	got, err := st.GetPod(pod.Namespace, pod.Name)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	cs := got.Status.ContainerStatuses[0]
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != "RunContainerError" {
		t.Fatalf("waiting state after further reconcile = %+v, want RunContainerError", cs.State)
	}
}

func TestStartRetryStopsWhenUnitBecomesActive(t *testing.T) {
	st := store.New()
	stubNoPodmanListing(t)
	pod := createPodShapeStartRetryPod(t, st, "starts-ok", false)
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	initUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "prepare")
	appUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "app")
	fake := newScriptedUnitManager(map[string]*systemd.UnitState{
		podUnit:  {Active: "active", Sub: "running"},
		initUnit: {Active: "active", Sub: "exited", Result: "success"},
		appUnit:  {Load: "loaded", Active: "inactive", Sub: "dead"},
	})
	fake.onStart = func(unit string, call int) {
		if unit == appUnit && call == 2 {
			fake.setState(appUnit, &systemd.UnitState{Active: "active", Sub: "running"})
		}
	}
	clock := newFakeClock()
	retrier, _ := newStartRetryRetrier(t, clock)

	reconcileOnce(st, fake, nil, retrier)

	delays := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
	}
	for i := 0; i < 2; i++ {
		clock.waitPending(t, 1)
		clock.Advance(t, delays[i])
		waitStartCalls(t, fake, i+1)
	}
	clock.waitPending(t, 1)
	clock.Advance(t, delays[2])
	waitRetrierIdle(t, retrier)

	starts := fake.startCalls()
	if len(starts) != 2 {
		t.Fatalf("StartUnit calls = %d (%v), want exactly 2", len(starts), starts)
	}
	if got := clock.pending(); got != 0 {
		t.Fatalf("pending timers after success = %d, want 0", got)
	}
	got, err := st.GetPod(pod.Namespace, pod.Name)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	for _, cs := range got.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "RunContainerError" {
			t.Fatalf("container %s got RunContainerError after the unit became active", cs.Name)
		}
	}
}

func TestStartRetrySkipsNonCandidates(t *testing.T) {
	cases := []struct {
		name        string
		jobOwned    bool
		jobQueued   bool
		initPending bool
		podInactive bool
		notLoaded   bool
	}{
		{name: "app unit not loaded", notLoaded: true},
		{name: "job queued", jobQueued: true},
		{name: "init not complete", initPending: true},
		{name: "pod unit not active", podInactive: true},
		{name: "job owned pod", jobOwned: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := store.New()
			stubNoPodmanListing(t)
			pod := createPodShapeStartRetryPod(t, st, "no-retry", tc.jobOwned)
			podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
			initUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "prepare")
			appUnit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, "app")
			podState := &systemd.UnitState{Active: "active", Sub: "running"}
			if tc.podInactive {
				podState = &systemd.UnitState{Load: "loaded", Active: "inactive", Sub: "dead"}
			}
			initState := &systemd.UnitState{Active: "active", Sub: "exited", Result: "success"}
			if tc.initPending {
				initState = &systemd.UnitState{Load: "loaded", Active: "inactive", Sub: "dead"}
			}
			appState := &systemd.UnitState{Load: "loaded", Active: "inactive", Sub: "dead", JobQueued: tc.jobQueued}
			if tc.notLoaded {
				appState.Load = "not-found"
			}
			fake := newScriptedUnitManager(map[string]*systemd.UnitState{
				podUnit:  podState,
				initUnit: initState,
				appUnit:  appState,
			})
			clock := newFakeClock()
			retrier, _ := newStartRetryRetrier(t, clock)

			reconcileOnce(st, fake, nil, retrier)
			time.Sleep(20 * time.Millisecond)

			if starts := fake.startCalls(); len(starts) != 0 {
				t.Fatalf("StartUnit calls = %v, want none", starts)
			}
			if got := clock.pending(); got != 0 {
				t.Fatalf("pending timers = %d, want 0", got)
			}
			waitRetrierIdle(t, retrier)
		})
	}
}

func TestStartRetrySkipsUnitThatRanForPod(t *testing.T) {
	st := store.New()
	stubNoPodmanListing(t)
	pod := createSingleStartRetryPod(t, st, "ran")
	unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
	fake := newScriptedUnitManager(map[string]*systemd.UnitState{
		unit: {
			Active:    "inactive",
			Sub:       "dead",
			Result:    "success",
			MainStart: pod.CreationTimestamp.Time.Add(2 * time.Second),
		},
	})
	clock := newFakeClock()
	retrier, _ := newStartRetryRetrier(t, clock)

	reconcileOnce(st, fake, nil, retrier)
	time.Sleep(20 * time.Millisecond)

	if starts := fake.startCalls(); len(starts) != 0 {
		t.Fatalf("StartUnit calls = %v, want none for a unit that ran for this pod", starts)
	}
	if got := clock.pending(); got != 0 {
		t.Fatalf("pending timers = %d, want 0", got)
	}
	waitRetrierIdle(t, retrier)
}

func TestStartRetryReplacementPodStartsFreshSequence(t *testing.T) {
	st := store.New()
	stubNoPodmanListing(t)
	oldPod := createSingleStartRetryPod(t, st, "replaced")
	unit := names.Host(names.KindPodService, oldPod.Namespace, oldPod.Name)
	fake := newScriptedUnitManager(map[string]*systemd.UnitState{
		unit: {Load: "loaded", Active: "inactive", Sub: "dead"},
	})
	clock := newFakeClock()
	retrier, _ := newStartRetryRetrier(t, clock)

	reconcileOnce(st, fake, nil, retrier)
	clock.waitPending(t, 1)
	clock.Advance(t, 1*time.Second)
	waitStartCalls(t, fake, 1)
	clock.waitPending(t, 1)

	if err := st.DeletePod(oldPod.Namespace, oldPod.Name); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	newPod := createSingleStartRetryPod(t, st, "replaced")
	if newPod.UID == oldPod.UID {
		t.Fatal("replacement pod has the same UID")
	}

	// The old goroutine wakes, sees the new UID, and exits without a start.
	clock.Advance(t, 2*time.Second)
	waitRetrierIdle(t, retrier)
	if starts := fake.startCalls(); len(starts) != 1 {
		t.Fatalf("old sequence kept starting after replacement: starts = %v", starts)
	}

	reconcileOnce(st, fake, nil, retrier)
	delays := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
	}
	for i, delay := range delays {
		clock.waitPending(t, 1)
		clock.Advance(t, delay)
		waitStartCalls(t, fake, 2+i)
	}
	clock.waitPending(t, 1)
	clock.Advance(t, 16*time.Second)
	waitContainerWaitingReason(t, st, newPod.Namespace, newPod.Name, "app", "RunContainerError")

	starts := fake.startCalls()
	if len(starts) != 6 {
		t.Fatalf("StartUnit calls = %d (%v), want 6 (1 old + 5 new)", len(starts), starts)
	}
	for _, started := range starts {
		if started != unit {
			t.Fatalf("StartUnit called for %s, want %s", started, unit)
		}
	}
}
