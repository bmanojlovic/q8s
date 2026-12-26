package main

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/podman"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

type orphanCall struct {
	isPod  bool
	target string
}

// stubOrphanSeams replaces the Podman-facing package variables for one test.
func stubOrphanSeams(t *testing.T, containers []podman.ContainerInfo, remove func(context.Context, bool, string) error) {
	t.Helper()
	oldList, oldIPs, oldRemove := listOwnedContainers, containerNetworkIPs, removeOrphan
	listOwnedContainers = func() ([]podman.ContainerInfo, error) { return containers, nil }
	containerNetworkIPs = func([]string) (map[string]map[string]string, error) {
		return map[string]map[string]string{}, nil
	}
	if remove != nil {
		removeOrphan = remove
	}
	t.Cleanup(func() {
		listOwnedContainers = oldList
		containerNetworkIPs = oldIPs
		removeOrphan = oldRemove
	})
}

// recordingRemover records removal calls and signals each one on started.
func recordingRemover(started chan<- orphanCall) func(context.Context, bool, string) error {
	return func(_ context.Context, isPod bool, target string) error {
		started <- orphanCall{isPod: isPod, target: target}
		return nil
	}
}

func waitOrphanCall(t *testing.T, started <-chan orphanCall) orphanCall {
	t.Helper()
	select {
	case call := <-started:
		return call
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an orphan removal")
		return orphanCall{}
	}
}

// assertNoOrphanCall gives a wrongly started removal goroutine time to reach
// the fake remover before failing.
func assertNoOrphanCall(t *testing.T, started <-chan orphanCall) {
	t.Helper()
	select {
	case call := <-started:
		t.Errorf("container removed as orphan: %+v", call)
	case <-time.After(100 * time.Millisecond):
	}
}

// waitOrphanIdle waits until the completion of the removal for target has
// cleared the in-flight entry, so tests cannot interfere through the shared
// package-level map.
func waitOrphanIdle(t *testing.T, target string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if _, busy := orphanRemovals.Load(target); !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("orphan removal %s still marked in flight", target)
}

func orphanTestStore(t *testing.T) *store.Store {
	t.Helper()
	st := store.New()
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	return st
}

// deploymentPodContainer is the container the tests below classify: a
// Deployment instance pod x-0 in namespace ns owned by deployment x.
func deploymentPodContainer(unit string) podman.ContainerInfo {
	return podman.ContainerInfo{
		ID:    "0123456789abcdef",
		Image: "example.com/demo:1",
		State: "exited",
		Labels: map[string]string{
			"io.kubernetes.pod.name":       "x-0",
			"io.kubernetes.pod.namespace":  "ns",
			"io.kubernetes.pod.deployment": "x",
			"PODMAN_SYSTEMD_UNIT":          unit,
		},
	}
}

func assertDeploymentAndPodRestored(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.GetDeployment("ns", "x"); err != nil {
		t.Errorf("Deployment ns/x not restored: %v", err)
	}
	if _, err := st.GetPod("ns", "x-0"); err != nil {
		t.Errorf("Pod ns/x-0 not imported: %v", err)
	}
}

// TestOrphanInfraContainerRemovedWithPod is the regression test for the
// deleted Deployment that came back: the unit file is gone, so the infra
// container that was left behind must be removed as a podman pod and must
// not import a Pod or restore the Deployment.
func TestOrphanInfraContainerRemovedWithPod(t *testing.T) {
	st := orphanTestStore(t)
	started := make(chan orphanCall, 1)
	stubOrphanSeams(t, []podman.ContainerInfo{deploymentPodContainer("ns_x-0-pod.service")}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "not-found", Active: "inactive"},
	})

	live := reconcilePodmanPods(st, mgr)

	call := waitOrphanCall(t, started)
	if !call.isPod || call.target != "ns_x-0" {
		t.Errorf("removal call = %+v, want pod ns_x-0", call)
	}
	waitOrphanIdle(t, "ns_x-0")
	if _, err := st.GetDeployment("ns", "x"); err == nil {
		t.Error("Deployment ns/x was restored from an orphaned container")
	}
	if _, err := st.GetPod("ns", "x-0"); err == nil {
		t.Error("Pod ns/x-0 was imported from an orphaned container")
	}
	if _, ok := live["ns/x-0"]; ok {
		t.Errorf("orphan counted as live container: %v", live["ns/x-0"])
	}
}

// TestLoadedUnitContainerImported covers the normal case: the unit is still
// loaded, so the container is imported and its Deployment restored.
func TestLoadedUnitContainerImported(t *testing.T) {
	st := orphanTestStore(t)
	started := make(chan orphanCall, 1)
	stubOrphanSeams(t, []podman.ContainerInfo{deploymentPodContainer("ns_x-0-pod.service")}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "loaded", Active: "inactive", Sub: "dead"},
	})

	reconcilePodmanPods(st, mgr)

	assertNoOrphanCall(t, started)
	assertDeploymentAndPodRestored(t, st)
}

// TestOrphanNeedsInactiveOrFailedUnit ensures a unit whose file vanished but
// is still active is not treated as an orphan.
func TestOrphanNeedsInactiveOrFailedUnit(t *testing.T) {
	st := orphanTestStore(t)
	started := make(chan orphanCall, 1)
	stubOrphanSeams(t, []podman.ContainerInfo{deploymentPodContainer("ns_x-0-pod.service")}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "not-found", Active: "active"},
	})

	reconcilePodmanPods(st, mgr)

	assertNoOrphanCall(t, started)
	assertDeploymentAndPodRestored(t, st)
}

// TestContainerWithoutSystemdUnitLabelImported keeps the historical import
// behaviour for containers started by hand with q8s labels.
func TestContainerWithoutSystemdUnitLabelImported(t *testing.T) {
	st := orphanTestStore(t)
	c := deploymentPodContainer("")
	delete(c.Labels, "PODMAN_SYSTEMD_UNIT")
	started := make(chan orphanCall, 1)
	stubOrphanSeams(t, []podman.ContainerInfo{c}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{})

	reconcilePodmanPods(st, mgr)

	assertNoOrphanCall(t, started)
	assertDeploymentAndPodRestored(t, st)
}

// TestOrphanMemberContainerRemovedByID removes a pod member container that is
// not the infra container by its container ID.
func TestOrphanMemberContainerRemovedByID(t *testing.T) {
	st := orphanTestStore(t)
	c := deploymentPodContainer("ns_x-0_web.service")
	c.Labels["io.kubernetes.container.name"] = "web"
	started := make(chan orphanCall, 1)
	stubOrphanSeams(t, []podman.ContainerInfo{c}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0_web.service": {Load: "not-found", Active: "inactive"},
	})

	live := reconcilePodmanPods(st, mgr)

	call := waitOrphanCall(t, started)
	if call.isPod || call.target != c.ID {
		t.Errorf("removal call = %+v, want container %s", call, c.ID)
	}
	waitOrphanIdle(t, c.ID)
	if _, err := st.GetPod("ns", "x-0"); err == nil {
		t.Error("Pod ns/x-0 was imported from an orphaned member container")
	}
	if _, ok := live["ns/x-0"]; ok {
		t.Errorf("orphan counted as live container: %v", live["ns/x-0"])
	}
}

// TestOrphanRemovalNotRepeatedWhileInFlight runs two reconcile passes while
// the first removal is blocked and asserts that only one command is started.
func TestOrphanRemovalNotRepeatedWhileInFlight(t *testing.T) {
	st := orphanTestStore(t)
	started := make(chan orphanCall, 2)
	release := make(chan struct{})
	done := make(chan struct{}, 2)
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	remove := func(context.Context, bool, string) error {
		started <- orphanCall{isPod: true, target: "ns_x-0"}
		<-release
		done <- struct{}{}
		return nil
	}
	stubOrphanSeams(t, []podman.ContainerInfo{deploymentPodContainer("ns_x-0-pod.service")}, remove)
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "not-found", Active: "inactive"},
	})

	reconcilePodmanPods(st, mgr)
	waitOrphanCall(t, started)
	reconcilePodmanPods(st, mgr)

	select {
	case call := <-started:
		t.Errorf("second removal started while the first was in flight: %+v", call)
	case <-time.After(100 * time.Millisecond):
	}

	unblock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the orphan removal to finish")
	}
	waitOrphanIdle(t, "ns_x-0")
}

// TestRunningContainerIsNeverOrphan: a running container keeps today's
// import even when its unit file is gone, and its unit is not even looked up.
func TestRunningContainerIsNeverOrphan(t *testing.T) {
	c := deploymentPodContainer("ns_x-0-pod.service")
	c.State = "running"
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "not-found", Active: "inactive"},
	})
	if orphan, _, _ := isOrphanContainer(c, mgr); orphan {
		t.Error("running container classified as orphan")
	}
}

// TestOrphanInfraUsesPodID: the pod ID from podman ps is the removal target
// when present, so a pod whose name differs from the labels is still removed.
func TestOrphanInfraUsesPodID(t *testing.T) {
	c := deploymentPodContainer("ns_x-0-pod.service")
	c.Pod = "58b4ae4abc92"
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "not-found", Active: "inactive"},
	})
	orphan, isPod, target := isOrphanContainer(c, mgr)
	if !orphan || !isPod || target != "58b4ae4abc92" {
		t.Errorf("isOrphanContainer = %v %v %q, want pod by ID", orphan, isPod, target)
	}
}

// TestStoppingContainerRestoresNothing: a delete stops the units before it
// removes the Deployment, and the stop can take the whole termination grace
// period. A container still stopping in that window must not bring back the
// Deployment or Pod that was just deleted.
func TestStoppingContainerRestoresNothing(t *testing.T) {
	for _, state := range []string{"stopping", "stopped"} {
		st := orphanTestStore(t)
		started := make(chan orphanCall, 1)
		c := deploymentPodContainer("ns_x-0-pod.service")
		c.State = state
		stubOrphanSeams(t, []podman.ContainerInfo{c}, recordingRemover(started))
		mgr := newFakeUnitManager(map[string]*systemd.UnitState{
			"ns_x-0-pod.service": {Load: "loaded", Active: "deactivating", Sub: "stop"},
		})

		reconcilePodmanPods(st, mgr)

		assertNoOrphanCall(t, started)
		if _, err := st.GetDeployment("ns", "x"); err == nil {
			t.Errorf("Deployment ns/x was restored from a %s container", state)
		}
		if _, err := st.GetPod("ns", "x-0"); err == nil {
			t.Errorf("Pod ns/x-0 was imported from a %s container", state)
		}
	}
}

// TestRunningContainerOfDeactivatingUnitRestoresNothing: podman lists a
// container as running while its unit waits out the termination grace
// period, so the unit state decides. An active unit still restores.
func TestRunningContainerOfDeactivatingUnitRestoresNothing(t *testing.T) {
	for _, tc := range []struct {
		active  string
		restore bool
	}{{"deactivating", false}, {"active", true}} {
		st := orphanTestStore(t)
		started := make(chan orphanCall, 1)
		c := deploymentPodContainer("ns_x-0.service")
		c.State = "running"
		stubOrphanSeams(t, []podman.ContainerInfo{c}, recordingRemover(started))
		mgr := newFakeUnitManager(map[string]*systemd.UnitState{
			"ns_x-0.service": {Load: "loaded", Active: tc.active},
		})

		reconcilePodmanPods(st, mgr)

		assertNoOrphanCall(t, started)
		_, depErr := st.GetDeployment("ns", "x")
		_, podErr := st.GetPod("ns", "x-0")
		if (depErr == nil) != tc.restore || (podErr == nil) != tc.restore {
			t.Errorf("unit %s: deployment restored=%v pod imported=%v, want %v", tc.active, depErr == nil, podErr == nil, tc.restore)
		}
	}
}

// TestInfraContainerRestoresNothing: a pod's infra container stays running
// with an active unit while the app containers of a deleted Deployment wait
// out the grace period; it must not bring the Deployment back.
func TestInfraContainerRestoresNothing(t *testing.T) {
	st := orphanTestStore(t)
	started := make(chan orphanCall, 1)
	c := deploymentPodContainer("ns_x-0-pod.service")
	c.State = "running"
	c.IsInfra = true
	stubOrphanSeams(t, []podman.ContainerInfo{c}, recordingRemover(started))
	mgr := newFakeUnitManager(map[string]*systemd.UnitState{
		"ns_x-0-pod.service": {Load: "loaded", Active: "active"},
	})

	reconcilePodmanPods(st, mgr)

	assertNoOrphanCall(t, started)
	if _, err := st.GetDeployment("ns", "x"); err == nil {
		t.Error("Deployment ns/x was restored from an infra container")
	}
	if _, err := st.GetPod("ns", "x-0"); err == nil {
		t.Error("Pod ns/x-0 was imported from an infra container")
	}
}
