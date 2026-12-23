package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

// unitManager is the part of systemd.Manager the reconcile loop uses. It is
// an interface so tests can drive the loop with a fake manager.
type unitManager interface {
	UnitState(name string) (*systemd.UnitState, error)
	ResetFailedUnit(name string) error
	StartUnit(name string) error
}

// crashLoopBackoffPolicy is kubelet's crash-loop backoff: 10 s for the first
// failed start, doubling per consecutive failure, capped at 5 min. A container
// that ran for at least 10 min before failing starts the sequence again.
type crashLoopBackoffPolicy struct {
	base       time.Duration
	max        time.Duration
	resetAfter time.Duration
}

var defaultCrashLoopBackoffPolicy = crashLoopBackoffPolicy{
	base:       10 * time.Second,
	max:        5 * time.Minute,
	resetAfter: 10 * time.Minute,
}

// crashLoopBackoff returns the wait for restartCount consecutive failed starts.
// last is the container's last termination, if the status has one.
func crashLoopBackoff(restartCount int32, last *corev1.ContainerStateTerminated, policy crashLoopBackoffPolicy) time.Duration {
	// restartCount counts the restarts that already happened, so the current
	// failed start is one more. The first failure (or a run that lasted long
	// enough to reset the sequence) therefore waits the base backoff.
	n := int(restartCount) + 1
	if n < 1 {
		n = 1
	}
	if last != nil && !last.StartedAt.IsZero() && !last.FinishedAt.IsZero() &&
		last.FinishedAt.Sub(last.StartedAt.Time) >= policy.resetAfter {
		// The container ran long enough that its failure starts a new
		// backoff sequence.
		n = 1
	}
	d := policy.base
	for i := 1; i < n; i++ {
		if d >= policy.max || d > policy.max/2 {
			return policy.max
		}
		d *= 2
	}
	if d > policy.max {
		return policy.max
	}
	return d
}

// crashLoopWait returns the backoff that applies to the container and how long
// is left of it. kubelet starts the wait when the previous run ended, so a unit
// that has been failed for longer than its backoff is retried immediately.
func crashLoopWait(restartCount int32, last *corev1.ContainerStateTerminated, policy crashLoopBackoffPolicy, now time.Time) (backoff, wait time.Duration) {
	backoff = crashLoopBackoff(restartCount, last, policy)
	if last == nil || last.FinishedAt.IsZero() {
		return backoff, backoff
	}
	wait = last.FinishedAt.Add(backoff).Sub(now)
	if wait < 0 {
		wait = 0
	}
	if wait > backoff {
		// A clock skew or a timestamp in the future must not delay the retry
		// beyond the backoff itself.
		wait = backoff
	}
	return backoff, wait
}

// crashLoopCandidate is one failed unit that should be started again.
type crashLoopCandidate struct {
	unit string
	// containers names the affected app containers. Their status carries the
	// restart count and last termination that decide the backoff, and they
	// show the CrashLoopBackOff waiting state while the retry waits.
	containers []string
	state      *systemd.UnitState
}

// unitRetrier owns the pending retry goroutines, keyed by unit name. A unit
// has at most one pending retry, however many reconcile passes see it failed.
type unitRetrier struct {
	ctx    context.Context
	policy crashLoopBackoffPolicy
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time

	mu         sync.Mutex
	active     map[string]struct{}
	startRetry map[startRetryKey]startRetryRecord
}

func newUnitRetrier(ctx context.Context) *unitRetrier {
	return &unitRetrier{
		ctx:    ctx,
		policy: defaultCrashLoopBackoffPolicy,
		now:    time.Now,
		after:  time.After,
		active: make(map[string]struct{}),
	}
}

// schedule starts one retry goroutine for unit after wait. It reports false
// when a retry for the unit is already pending.
func (r *unitRetrier) schedule(unit string, wait time.Duration, retry func()) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if _, ok := r.active[unit]; ok {
		r.mu.Unlock()
		return false
	}
	r.active[unit] = struct{}{}
	r.mu.Unlock()

	if wait < 0 {
		wait = 0
	}
	after := r.after
	if after == nil {
		after = time.After
	}
	timer := after(wait)
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.active, unit)
			r.mu.Unlock()
		}()
		select {
		case <-r.ctx.Done():
			return
		case <-timer:
			retry()
		}
	}()
	return true
}

// crashLoopMessage is kubelet's waiting message for a container whose next
// start is being backed off.
func crashLoopMessage(pod *corev1.Pod, container string, backoff time.Duration) string {
	return fmt.Sprintf("back-off %s restarting failed container=%s pod=%s", backoff, container, pod.Name)
}

// restartPolicyRetries reports whether the pod's restartPolicy says a failed
// container should be started again.
func restartPolicyRetries(pod *corev1.Pod, state *systemd.UnitState) bool {
	switch pod.Spec.RestartPolicy {
	case corev1.RestartPolicyNever:
		return false
	case corev1.RestartPolicyOnFailure:
		// OnFailure retries failed exits only. A unit that result=success
		// ended cleanly, so there is nothing to retry.
		return state == nil || state.Result != "success"
	default:
		// Always and the empty value (API defaulting) restart every exit.
		return true
	}
}

// jobOwnedPod reports whether the pod belongs to a Job or CronJob. Their
// failure semantics are theirs, so the crash-loop retry leaves them alone.
func jobOwnedPod(pod *corev1.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		switch owner.Kind {
		case "Job", "CronJob":
			return true
		}
	}
	return false
}

// crashLoopContainerStatus returns the stored status of one app container.
func crashLoopContainerStatus(pod *corev1.Pod, name string) (corev1.ContainerStatus, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == name {
			return cs, true
		}
	}
	return corev1.ContainerStatus{}, false
}

// lastTermination returns the container's last termination. The status sync
// writes lastState on the transition through systemd's auto-restart window;
// the current terminated state is the fallback for a unit that failed before
// that window was observed.
func lastTermination(cs corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	if cs.LastTerminationState.Terminated != nil {
		return cs.LastTerminationState.Terminated
	}
	return cs.State.Terminated
}

// crashLoopWaitForContainers returns the backoff used for the status message
// and how long until the unit may be started. With several affected
// containers, the one with the longest backoff decides.
func crashLoopWaitForContainers(pod *corev1.Pod, containers []string, policy crashLoopBackoffPolicy, now time.Time) (backoff, wait time.Duration) {
	found := false
	for _, name := range containers {
		cs, ok := crashLoopContainerStatus(pod, name)
		if !ok {
			continue
		}
		b, w := crashLoopWait(cs.RestartCount, lastTermination(cs), policy, now)
		if !found || b > backoff {
			backoff, wait = b, w
			found = true
		}
	}
	if !found {
		backoff = policy.base
		if backoff > policy.max {
			backoff = policy.max
		}
		return backoff, backoff
	}
	return backoff, wait
}

// applyCrashLoopBackoff records the waiting status and schedules a retry for
// every candidate that systemd reports failed and whose pod should run the
// container again.
func applyCrashLoopBackoff(st *store.Store, mgr unitManager, retrier *unitRetrier, pod *corev1.Pod, candidates []crashLoopCandidate) {
	for _, candidate := range candidates {
		if candidate.state == nil || candidate.state.Active != "failed" {
			continue
		}
		current, err := st.GetPod(pod.Namespace, pod.Name)
		if err != nil || current.UID != pod.UID || current.DeletionTimestamp != nil {
			// The object was deleted or replaced while this pass ran.
			continue
		}
		if len(current.Spec.Containers) == 0 || jobOwnedPod(current) {
			continue
		}
		if !restartPolicyRetries(current, candidate.state) {
			continue
		}
		containers := candidate.containers
		if len(containers) == 0 {
			for _, c := range current.Spec.Containers {
				containers = append(containers, c.Name)
			}
		}
		backoff, wait := crashLoopWaitForContainers(current, containers, retrier.policy, retrier.now())
		waiting := make(map[string]corev1.ContainerStateWaiting, len(containers))
		for _, name := range containers {
			waiting[name] = corev1.ContainerStateWaiting{
				Reason:  "CrashLoopBackOff",
				Message: crashLoopMessage(current, name, backoff),
			}
		}
		st.UpdatePodContainerWaiting(current.Namespace, current.Name, waiting)

		uid := current.UID
		namespace, name := current.Namespace, current.Name
		unit := candidate.unit
		retrier.schedule(unit, wait, func() {
			retryFailedUnit(st, mgr, uid, namespace, name, unit)
		})
	}
}

// retryFailedUnit clears the unit's failed state and starts it again. It
// re-reads the pod and the unit first: the object may have been deleted, its
// restartPolicy may have changed, or the unit may have been started by hand
// while the backoff was running.
func retryFailedUnit(st *store.Store, mgr unitManager, uid types.UID, namespace, name, unit string) {
	pod, err := st.GetPod(namespace, name)
	if err != nil || pod.UID != uid || pod.DeletionTimestamp != nil {
		return
	}
	state, err := mgr.UnitState(unit)
	if err != nil || state == nil || state.Active != "failed" {
		return
	}
	if !restartPolicyRetries(pod, state) {
		return
	}
	if err := mgr.ResetFailedUnit(unit); err != nil {
		fmt.Printf("crash-loop retry %s/%s: reset failed for %s: %v\n", namespace, name, unit, err)
	}
	if err := mgr.StartUnit(unit); err != nil {
		fmt.Printf("crash-loop retry %s/%s: start %s: %v\n", namespace, name, unit, err)
	}
}

// podShapeCrashLoopCandidates lists the failed member services of a Podman pod,
// or its failed .pod service. It returns nothing when every app container is
// running, so a healthy pod costs no extra systemctl call.
func podShapeCrashLoopCandidates(pod *corev1.Pod, infos []podman.ContainerInfo, initComplete bool, mgr unitManager) []crashLoopCandidate {
	if mgr == nil {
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

	// A failed .pod service blocks every member service. Retry it first and
	// leave the members for the next pass, so a member start cannot race the
	// pod service it depends on.
	podUnit := names.Host(names.KindPodUnit, pod.Namespace, pod.Name)
	if state, err := mgr.UnitState(podUnit); err == nil && state != nil && state.Active == "failed" {
		return []crashLoopCandidate{{unit: podUnit, state: state}}
	}

	if !initComplete {
		return nil
	}
	var out []crashLoopCandidate
	for _, c := range pod.Spec.Containers {
		if running[c.Name] {
			continue
		}
		unit := names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, c.Name)
		state, err := mgr.UnitState(unit)
		if err != nil || state == nil || state.Active != "failed" {
			continue
		}
		out = append(out, crashLoopCandidate{unit: unit, containers: []string{c.Name}, state: state})
	}
	return out
}

// podShapeInitComplete reports whether every plain init container of the pod
// finished. A native sidecar only has to have started, as in Kubernetes.
func podShapeInitComplete(pod *corev1.Pod, initStates map[string]store.ContainerSyncState) bool {
	complete, _ := initProgress(pod, initStates)
	return complete
}

// crashLoopCandidatesForUnit builds the candidate list for a pod that is not
// a Podman pod. Its one app container is the whole pod.
func crashLoopCandidatesForUnit(pod *corev1.Pod, unit string, state *systemd.UnitState) []crashLoopCandidate {
	if state == nil || state.Active != "failed" || len(pod.Spec.Containers) != 1 {
		return nil
	}
	return []crashLoopCandidate{{
		unit:       unit,
		containers: []string{pod.Spec.Containers[0].Name},
		state:      state,
	}}
}
