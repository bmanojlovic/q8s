package main

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

// startRetryDelays is the bounded retry schedule for a unit whose start job
// never ran. After the last delay the container is given up for this pod UID.
var startRetryDelays = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
}

const startRetryGiveUpDelay = 16 * time.Second

// startRetryKey identifies the start-retry bookkeeping of one unit in one pod
// incarnation. A replacement pod has a new UID and starts fresh.
type startRetryKey struct {
	uid  types.UID
	unit string
}

// startRetryRecord carries the pod coordinates needed to prune a key once its
// pod UID no longer exists in the store.
type startRetryRecord struct {
	namespace string
	name      string
}

type startRetryCandidate struct {
	unit       string
	containers []string
	state      *systemd.UnitState
}

// stuckStartState reports whether the unit has not started for this pod and
// has no start job pending. Any restartPolicy qualifies: starting it is its
// first run, not a restart after a failure.
// A unit that is not loaded is not stuck: systemctl show reports a missing
// unit as inactive too, and a pod held back by q8s (a missing claim, Secret
// or ConfigMap) has no unit file yet. Its waiting status must stay.
func stuckStartState(pod *corev1.Pod, state *systemd.UnitState) bool {
	return state != nil && state.Load == "loaded" && state.Active == "inactive" && !state.JobQueued && !unitRanForPod(pod, state)
}

// podShapeStartRetryCandidates lists the app container units of a Podman pod
// that never started, once the pod unit is active and every init container
// finished. A running container is not a candidate, using the same running
// map logic as podShapeCrashLoopCandidates.
func podShapeStartRetryCandidates(pod *corev1.Pod, infos []podman.ContainerInfo, initComplete bool, mgr unitManager) []startRetryCandidate {
	if mgr == nil || !initComplete {
		return nil
	}
	running := make(map[string]bool, len(infos))
	for _, ci := range infos {
		if ci.IsEphemeral() || ci.State != "running" {
			continue
		}
		if name := ci.ContainerName(); name != "" {
			running[name] = true
		}
	}
	allRunning := true
	for _, c := range pod.Spec.Containers {
		if !running[c.Name] {
			allRunning = false
			break
		}
	}
	if allRunning {
		return nil
	}
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	podState, err := mgr.UnitState(podUnit)
	if err != nil || podState == nil || podState.Active != "active" {
		return nil
	}
	var out []startRetryCandidate
	for _, c := range pod.Spec.Containers {
		if running[c.Name] {
			continue
		}
		unit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, c.Name)
		state, err := mgr.UnitState(unit)
		if err != nil || !stuckStartState(pod, state) {
			continue
		}
		out = append(out, startRetryCandidate{
			unit:       unit,
			containers: []string{c.Name},
			state:      state,
		})
	}
	return out
}

// startRetryCandidatesForUnit builds the single-unit candidate once the pod
// is stored as Pending and its one service unit never started.
func startRetryCandidatesForUnit(pod *corev1.Pod, unit string, state *systemd.UnitState) []startRetryCandidate {
	if len(pod.Spec.Containers) == 0 || quadlet.IsPodShape(&pod.Spec) || pod.Status.Phase != corev1.PodPending {
		return nil
	}
	if !stuckStartState(pod, state) {
		return nil
	}
	return []startRetryCandidate{{
		unit:       unit,
		containers: []string{pod.Spec.Containers[0].Name},
		state:      state,
	}}
}

// applyStartRetry records and schedules the bounded retry for every app unit
// that is inactive with no queued job and never ran for this pod.
func applyStartRetry(st *store.Store, mgr unitManager, retrier *unitRetrier, pod *corev1.Pod, candidates []startRetryCandidate) {
	if retrier == nil || mgr == nil {
		return
	}
	retrier.pruneStartRetry(st)
	for _, candidate := range candidates {
		if !stuckStartState(pod, candidate.state) {
			continue
		}
		current, err := st.GetPod(pod.Namespace, pod.Name)
		if err != nil || current.UID != pod.UID || current.DeletionTimestamp != nil {
			continue
		}
		if jobOwnedPod(current) || !stuckStartState(current, candidate.state) {
			continue
		}
		podShape := quadlet.IsPodShape(&current.Spec)
		if !podShape && current.Status.Phase != corev1.PodPending {
			continue
		}
		containers := append([]string(nil), candidate.containers...)
		if len(containers) == 0 {
			continue
		}
		key := startRetryKey{uid: current.UID, unit: candidate.unit}
		if retrier.startRetryGivenUp(key) {
			continue
		}
		uid := current.UID
		namespace, name := current.Namespace, current.Name
		unit := candidate.unit
		record := startRetryRecord{namespace: namespace, name: name}
		retrier.scheduleImmediate(unit, func() {
			runStartRetrySequence(st, mgr, retrier, uid, namespace, name, unit, containers, key, record)
		})
	}
}

// scheduleImmediate starts one goroutine for unit without an initial timer.
// It shares the active set with schedule, so there is still at most one
// pending goroutine per unit name.
func (r *unitRetrier) scheduleImmediate(unit string, run func()) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if _, ok := r.active[unit]; ok {
		r.mu.Unlock()
		return false
	}
	if r.active == nil {
		r.active = make(map[string]struct{})
	}
	r.active[unit] = struct{}{}
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.active, unit)
			r.mu.Unlock()
		}()
		run()
	}()
	return true
}

func (r *unitRetrier) startRetryGivenUp(key startRetryKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.startRetry[key]
	return ok
}

func (r *unitRetrier) markStartRetryGivenUp(key startRetryKey, record startRetryRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startRetry == nil {
		r.startRetry = make(map[startRetryKey]startRetryRecord)
	}
	r.startRetry[key] = record
}

func (r *unitRetrier) pruneStartRetry(st *store.Store) {
	if r == nil || st == nil {
		return
	}
	r.mu.Lock()
	if len(r.startRetry) == 0 {
		r.mu.Unlock()
		return
	}
	records := make(map[startRetryKey]startRetryRecord, len(r.startRetry))
	for key, record := range r.startRetry {
		records[key] = record
	}
	r.mu.Unlock()

	var stale []startRetryKey
	for key, record := range records {
		pod, err := st.GetPod(record.namespace, record.name)
		if err != nil || pod.UID != key.uid {
			stale = append(stale, key)
		}
	}
	if len(stale) == 0 {
		return
	}
	r.mu.Lock()
	for _, key := range stale {
		delete(r.startRetry, key)
	}
	r.mu.Unlock()
}

func startRetryWait(r *unitRetrier, d time.Duration) bool {
	after := r.after
	if after == nil {
		after = time.After
	}
	select {
	case <-r.ctx.Done():
		return false
	case <-after(d):
		return true
	}
}

// startRetryStillNeeded re-reads the pod and unit state before each attempt.
// A replaced or deleted pod, a queued or finished start, or a unit that is no
// longer inactive all end the sequence without giving up.
func startRetryStillNeeded(st *store.Store, mgr unitManager, uid types.UID, namespace, name, unit string) bool {
	pod, err := st.GetPod(namespace, name)
	if err != nil || pod.UID != uid || pod.DeletionTimestamp != nil {
		return false
	}
	if jobOwnedPod(pod) {
		return false
	}
	state, err := mgr.UnitState(unit)
	if err != nil || state == nil {
		return false
	}
	return stuckStartState(pod, state)
}

func runStartRetrySequence(st *store.Store, mgr unitManager, retrier *unitRetrier, uid types.UID, namespace, name, unit string, containers []string, key startRetryKey, record startRetryRecord) {
	for i, d := range startRetryDelays {
		if !startRetryWait(retrier, d) {
			return
		}
		if !startRetryStillNeeded(st, mgr, uid, namespace, name, unit) {
			return
		}
		if err := mgr.StartUnit(unit); err != nil {
			fmt.Printf("start retry %s/%s: attempt %d: start %s: %v\n", namespace, name, i+1, unit, err)
		}
	}
	if !startRetryWait(retrier, startRetryGiveUpDelay) {
		return
	}
	if !startRetryStillNeeded(st, mgr, uid, namespace, name, unit) {
		return
	}
	retrier.markStartRetryGivenUp(key, record)
	waiting := make(map[string]corev1.ContainerStateWaiting, len(containers))
	message := fmt.Sprintf("start of %s did not happen after 5 retries (systemd start job failed, e.g. a dependency); delete the pod to retry", unit)
	for _, container := range containers {
		waiting[container] = corev1.ContainerStateWaiting{
			Reason:  "RunContainerError",
			Message: message,
		}
	}
	st.UpdatePodContainerWaiting(namespace, name, waiting)
	fmt.Printf("start retry %s/%s: gave up on %s after 5 retries\n", namespace, name, unit)
}
