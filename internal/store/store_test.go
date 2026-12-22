package store_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"q8s/internal/quadlet"
	"q8s/internal/store"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// --- helpers ---

func newStore(t *testing.T) *store.Store {
	t.Helper()
	return store.New()
}

func makePod(ns, name, image string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: image}}},
	}
}

func makeJob(ns, name string) *batchv1.Job {
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		},
	}
}

func makeCronJob(ns, name, schedule string) *batchv1.CronJob {
	return &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: batchv1.CronJobSpec{
			Schedule: schedule,
			JobTemplate: batchv1.JobTemplateSpec{
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "c", Image: "img"}},
						},
					},
				},
			},
		},
	}
}

// --- Namespace ---

func TestNewHasDefaultNamespace(t *testing.T) {
	st := newStore(t)
	ns, err := st.GetNamespace("default")
	if err != nil {
		t.Fatalf("expected default namespace: %v", err)
	}
	if ns.Name != "default" {
		t.Fatalf("expected default, got %s", ns.Name)
	}
}

func TestNamespaceCRUD(t *testing.T) {
	st := newStore(t)

	// Create
	created, err := st.CreateNamespace(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "production"},
	})
	if err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	if created.Name != "production" {
		t.Fatalf("expected production, got %s", created.Name)
	}
	if created.ResourceVersion == "" {
		t.Fatal("ResourceVersion should be set")
	}

	// Get
	got, err := st.GetNamespace("production")
	if err != nil {
		t.Fatalf("GetNamespace: %v", err)
	}
	if got.Name != "production" {
		t.Fatalf("expected production, got %s", got.Name)
	}

	// List
	nss := st.Namespaces()
	if len(nss) < 2 {
		t.Fatalf("expected at least 2 namespaces (default + production), got %d", len(nss))
	}

	// Delete
	if err := st.DeleteNamespaceWithResources("production"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	if _, err := st.GetNamespace("production"); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestNamespaceDuplicate(t *testing.T) {
	st := newStore(t)
	st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns1"}})
	_, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns1"}})
	if err == nil {
		t.Fatal("expected error on duplicate namespace")
	}
}

func TestNamespaceDeleteNotFound(t *testing.T) {
	st := newStore(t)
	if err := st.DeleteNamespaceWithResources("nonexistent"); err == nil {
		t.Fatal("expected error deleting nonexistent namespace")
	}
}

// --- Pod ---

func TestPodCRUD(t *testing.T) {
	st := newStore(t)

	// Create
	pod := makePod("default", "nginx", "nginx:latest")
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if created.Name != "nginx" || created.Namespace != "default" {
		t.Fatalf("unexpected created pod: %+v", created)
	}
	if created.UID == "" {
		t.Fatal("UID should be set")
	}
	if created.ResourceVersion == "" {
		t.Fatal("ResourceVersion should be set")
	}

	// Get
	got, err := st.GetPod("default", "nginx")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Name != "nginx" {
		t.Fatalf("expected nginx, got %s", got.Name)
	}

	// Namespaced list
	pods := st.Pods("default")
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod, got %d", len(pods))
	}

	// All pods
	all := st.AllPods()
	if len(all) != 1 {
		t.Fatalf("expected 1 pod in AllPods, got %d", len(all))
	}

	// Pods in another namespace
	other := st.Pods("staging")
	if len(other) != 0 {
		t.Fatalf("expected 0 pods in staging, got %d", len(other))
	}

	// Delete
	if err := st.DeletePod("default", "nginx"); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if _, err := st.GetPod("default", "nginx"); err == nil {
		t.Fatal("expected error after delete")
	}
	if len(st.AllPods()) != 0 {
		t.Fatal("expected empty AllPods after delete")
	}
}

func TestPodRecreatedWithSameNameGetsNewUID(t *testing.T) {
	st := newStore(t)
	first, err := st.CreatePod(makePod("default", "nginx", "nginx:latest"))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if first.UID == "" {
		t.Fatal("created pod has no UID")
	}
	if err := st.DeletePod("default", "nginx"); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	second, err := st.CreatePod(makePod("default", "nginx", "nginx:latest"))
	if err != nil {
		t.Fatalf("CreatePod after delete: %v", err)
	}
	if second.UID == "" {
		t.Fatal("recreated pod has no UID")
	}
	if second.UID == first.UID {
		t.Fatalf("recreated pod reused UID %q", first.UID)
	}
}

func TestDeploymentRecreatedWithSameNameGetsNewUID(t *testing.T) {
	st := newStore(t)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}}
	first, err := st.CreateDeployment(dep)
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	if first.UID == "" {
		t.Fatal("created deployment has no UID")
	}
	if err := st.DeleteDeployment("default", "web"); err != nil {
		t.Fatalf("DeleteDeployment: %v", err)
	}
	second, err := st.CreateDeployment(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}})
	if err != nil {
		t.Fatalf("CreateDeployment after delete: %v", err)
	}
	if second.UID == "" {
		t.Fatal("recreated deployment has no UID")
	}
	if second.UID == first.UID {
		t.Fatalf("recreated deployment reused UID %q", first.UID)
	}
}

func TestCreateKeepsProvidedUID(t *testing.T) {
	st := newStore(t)
	pod := makePod("default", "nginx", "nginx:latest")
	pod.UID = types.UID("provided-uid")
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if created.UID != pod.UID {
		t.Fatalf("CreatePod changed provided UID %q to %q", pod.UID, created.UID)
	}
}

func TestPodDuplicate(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "nginx", "nginx"))
	_, err := st.CreatePod(makePod("default", "nginx", "nginx"))
	if err == nil {
		t.Fatal("expected error on duplicate pod")
	}
}

func TestPodNotFound(t *testing.T) {
	st := newStore(t)
	if _, err := st.GetPod("default", "missing"); err == nil {
		t.Fatal("expected error for missing pod")
	}
	if err := st.DeletePod("default", "missing"); err == nil {
		t.Fatal("expected error deleting missing pod")
	}
}

func TestSyncPodTemplateMissing(t *testing.T) {
	st := newStore(t)
	if st.SyncPodTemplate(makePod("default", "missing", "nginx")) {
		t.Fatal("expected false for a missing pod")
	}
	if _, err := st.GetPod("default", "missing"); err == nil {
		t.Fatal("SyncPodTemplate must not create a missing pod")
	}
}

func TestSyncPodTemplateReplacesTemplateMetadata(t *testing.T) {
	st := newStore(t)
	pod := makePod("default", "app", "old:1")
	pod.Labels = map[string]string{"app": "old"}
	pod.Annotations = map[string]string{"note": "old"}
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "Deployment", Name: "old", UID: types.UID("old-deploy"),
	}}
	createdAt := metav1.NewTime(time.Now().Add(-time.Hour))
	pod.CreationTimestamp = createdAt
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	st.UpdatePodPhase("default", "app", corev1.PodRunning, "")
	stored, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}

	incoming := makePod("default", "app", "new:2")
	incoming.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080}}
	incoming.Labels = map[string]string{"app": "new", "extra": "yes"}
	incoming.Annotations = map[string]string{"note": "new"}
	incoming.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "Deployment", Name: "new", UID: types.UID("new-deploy"),
	}}
	if !st.SyncPodTemplate(incoming) {
		t.Fatal("expected true for an existing pod")
	}

	updated, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod after sync: %v", err)
	}
	if got := updated.Spec.Containers[0].Image; got != "new:2" {
		t.Errorf("spec image = %q, want new:2", got)
	}
	if got := updated.Spec.Containers[0].Ports; len(got) != 1 || got[0].ContainerPort != 8080 {
		t.Errorf("spec ports = %v, want containerPort 8080", got)
	}
	if got := updated.Labels; len(got) != 2 || got["app"] != "new" || got["extra"] != "yes" {
		t.Errorf("labels = %v, want the incoming labels", got)
	}
	if got := updated.Annotations; len(got) != 1 || got["note"] != "new" {
		t.Errorf("annotations = %v, want the incoming annotations", got)
	}
	if got := updated.OwnerReferences; len(got) != 1 || got[0].Name != "new" || got[0].UID != types.UID("new-deploy") {
		t.Errorf("ownerReferences = %v, want the incoming owner", got)
	}
	if updated.UID != created.UID {
		t.Errorf("UID changed from %q to %q", created.UID, updated.UID)
	}
	// A template change alone keeps the pod's status and creation time;
	// ResetPodForRestart resets them when the unit is really restarted.
	if !updated.CreationTimestamp.Equal(&createdAt) {
		t.Errorf("CreationTimestamp = %v, want the old %v", updated.CreationTimestamp, createdAt)
	}
	if updated.Status.Phase != corev1.PodRunning {
		t.Errorf("status phase = %s, want Running kept", updated.Status.Phase)
	}
	if updated.ResourceVersion == stored.ResourceVersion {
		t.Fatalf("expected ResourceVersion to change, still %s", updated.ResourceVersion)
	}

	rv := updated.ResourceVersion
	if !st.SyncPodTemplate(incoming) {
		t.Fatal("expected true for identical input")
	}
	again, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod after identical sync: %v", err)
	}
	if again.ResourceVersion != rv {
		t.Errorf("identical sync bumped ResourceVersion from %s to %s", rv, again.ResourceVersion)
	}
}

func TestSyncPodTemplateMetadataOnlyKeepsStatus(t *testing.T) {
	st := newStore(t)
	pod := makePod("default", "app", "img:1")
	pod.Labels = map[string]string{"app": "old"}
	createdAt := metav1.NewTime(time.Now().Add(-time.Hour))
	pod.CreationTimestamp = createdAt
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	st.UpdatePodPhase("default", "app", corev1.PodRunning, "")
	stored, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}

	incoming := makePod("default", "app", "img:1")
	incoming.Labels = map[string]string{"app": "new"}
	incoming.Annotations = map[string]string{"note": "changed"}
	if !st.SyncPodTemplate(incoming) {
		t.Fatal("expected true for an existing pod")
	}

	updated, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod after sync: %v", err)
	}
	if got := updated.Labels["app"]; got != "new" {
		t.Errorf("labels = %v, want the incoming labels", updated.Labels)
	}
	if updated.UID != created.UID {
		t.Errorf("UID changed from %q to %q", created.UID, updated.UID)
	}
	if !updated.CreationTimestamp.Equal(&createdAt) {
		t.Errorf("CreationTimestamp changed from %v to %v for a metadata-only sync", createdAt, updated.CreationTimestamp)
	}
	if updated.Status.Phase != corev1.PodRunning {
		t.Errorf("status phase = %s, want Running kept for a metadata-only sync", updated.Status.Phase)
	}
	if len(updated.Status.ContainerStatuses) != len(stored.Status.ContainerStatuses) {
		t.Errorf("container statuses changed from %v to %v", stored.Status.ContainerStatuses, updated.Status.ContainerStatuses)
	}
	if updated.Status.StartTime == nil || !updated.Status.StartTime.Equal(stored.Status.StartTime) {
		t.Errorf("status.startTime changed from %v to %v", stored.Status.StartTime, updated.Status.StartTime)
	}
	if updated.ResourceVersion == stored.ResourceVersion {
		t.Fatal("expected ResourceVersion to change for a metadata sync")
	}
}

func TestUpdatePodPhase(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "nginx", "nginx"))

	st.UpdatePodPhase("default", "nginx", corev1.PodRunning, "")
	got, _ := st.GetPod("default", "nginx")
	if got.Status.Phase != corev1.PodRunning {
		t.Fatalf("expected Running, got %s", got.Status.Phase)
	}

	st.UpdatePodPhase("default", "nginx", corev1.PodFailed, "")
	got, _ = st.GetPod("default", "nginx")
	if got.Status.Phase != corev1.PodFailed {
		t.Fatalf("expected Failed, got %s", got.Status.Phase)
	}
}

func TestUpdatePodPhaseContainerReady(t *testing.T) {
	st := newStore(t)
	pod := makePod("default", "app", "img")
	st.CreatePod(pod)

	st.UpdatePodPhase("default", "app", corev1.PodRunning, "")
	got, _ := st.GetPod("default", "app")
	if len(got.Status.ContainerStatuses) == 0 {
		t.Fatal("expected container statuses to be populated")
	}
	if !got.Status.ContainerStatuses[0].Ready {
		t.Fatal("expected container to be ready when Running")
	}

	st.UpdatePodPhase("default", "app", corev1.PodFailed, "")
	got, _ = st.GetPod("default", "app")
	if got.Status.ContainerStatuses[0].Ready {
		t.Fatal("expected container NOT to be ready when Failed")
	}
}

func TestUpdatePodPhaseMissing(t *testing.T) {
	st := newStore(t)
	// Should not panic on missing pod
	st.UpdatePodPhase("default", "ghost", corev1.PodRunning, "")
}

func TestUpdatePodPhaseHealth(t *testing.T) {
	tests := []struct {
		health string
		ready  bool
	}{
		{"", true},
		{"starting", false},
		{"unhealthy", false},
		{"healthy", true},
	}
	for _, tt := range tests {
		st := newStore(t)
		st.CreatePod(makePod("default", "app", "img"))

		st.UpdatePodPhase("default", "app", corev1.PodRunning, tt.health)
		got, _ := st.GetPod("default", "app")
		if len(got.Status.ContainerStatuses) == 0 {
			t.Fatal("expected container statuses to be populated")
		}
		if got.Status.ContainerStatuses[0].Ready != tt.ready {
			t.Errorf("health %q: Ready = %v, want %v", tt.health, got.Status.ContainerStatuses[0].Ready, tt.ready)
		}
	}
}

func TestUpdatePodContainerPhases(t *testing.T) {
	st := newStore(t)
	_, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "healthy", Image: "img-a"},
			{Name: "starting", Image: "img-b"},
		}},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	st.UpdatePodContainerPhases("default", "multi", corev1.PodRunning, map[string]store.ContainerSyncState{
		"healthy":  {Phase: corev1.PodRunning, Health: "healthy"},
		"starting": {Phase: corev1.PodRunning, Health: "starting"},
	})

	got, err := st.GetPod("default", "multi")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Status.Phase != corev1.PodRunning {
		t.Fatalf("expected phase Running, got %q", got.Status.Phase)
	}
	if len(got.Status.ContainerStatuses) != 2 {
		t.Fatalf("expected 2 container statuses, got %d", len(got.Status.ContainerStatuses))
	}
	ready := map[string]bool{}
	for _, cs := range got.Status.ContainerStatuses {
		ready[cs.Name] = cs.Ready
	}
	if !ready["healthy"] {
		t.Errorf("expected healthy container Ready=true")
	}
	if ready["starting"] {
		t.Errorf("expected starting container Ready=false")
	}
}

func TestUpdatePodPhaseHealthBumpsResourceVersion(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "app", "img"))

	st.UpdatePodPhase("default", "app", corev1.PodRunning, "starting")
	shown, _ := st.GetPod("default", "app")
	if shown.Status.ContainerStatuses[0].Ready {
		t.Fatal("expected container NOT to be ready while health is starting")
	}

	st.UpdatePodPhase("default", "app", corev1.PodRunning, "healthy")
	got, _ := st.GetPod("default", "app")
	if !got.Status.ContainerStatuses[0].Ready {
		t.Fatal("expected container to be ready when health is healthy")
	}
	if got.Status.Phase != shown.Status.Phase {
		t.Fatalf("expected phase to stay Running, got %s", got.Status.Phase)
	}
	if got.ResourceVersion == shown.ResourceVersion {
		t.Fatalf("expected ResourceVersion to change on Ready transition, still %s", got.ResourceVersion)
	}
}

func TestUpdatePodPhaseStateContainerLifecycle(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "app", "img")); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	// After the pod's creation: an earlier start is a previous container.
	started := time.Now().Add(2 * time.Second).Truncate(time.Second).UTC()
	exited := started.Add(5 * time.Minute)

	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{
		Phase: corev1.PodRunning, StartedAt: started, Seen: true,
	})
	pod, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	cs := pod.Status.ContainerStatuses[0]
	if cs.State.Running == nil {
		t.Fatalf("state = %+v, want Running", cs.State)
	}
	if got := cs.State.Running.StartedAt.Time; !got.Equal(started) {
		t.Errorf("running startedAt = %v, want %v", got, started)
	}
	if cs.Started == nil || !*cs.Started {
		t.Errorf("Started = %v, want true", cs.Started)
	}
	if pod.Status.StartTime == nil || !pod.Status.StartTime.Time.Equal(started) {
		t.Fatalf("status.startTime = %v, want %v", pod.Status.StartTime, started)
	}

	// A repeated observation of the same running container must not bump
	// the resourceVersion.
	rv := pod.ResourceVersion
	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{
		Phase: corev1.PodRunning, StartedAt: started, Seen: true,
	})
	polled, _ := st.GetPod("default", "app")
	if polled.ResourceVersion != rv {
		t.Errorf("unchanged running observation bumped ResourceVersion from %s to %s", rv, polled.ResourceVersion)
	}

	// Exit 0 is Completed, with the Podman timestamps on the state.
	st.UpdatePodPhaseState("default", "app", corev1.PodSucceeded, store.ContainerSyncState{
		Phase: corev1.PodSucceeded, StartedAt: started, ExitedAt: exited, ExitCode: 0, Seen: true,
	})
	pod, _ = st.GetPod("default", "app")
	cs = pod.Status.ContainerStatuses[0]
	if cs.State.Terminated == nil {
		t.Fatalf("state = %+v, want Terminated", cs.State)
	}
	if got := cs.State.Terminated.ExitCode; got != 0 {
		t.Errorf("exit code = %d, want 0", got)
	}
	if got := cs.State.Terminated.Reason; got != "Completed" {
		t.Errorf("reason = %q, want Completed", got)
	}
	if got := cs.State.Terminated.FinishedAt.Time; !got.Equal(exited) {
		t.Errorf("finishedAt = %v, want %v", got, exited)
	}
	if got := cs.State.Terminated.StartedAt.Time; !got.Equal(started) {
		t.Errorf("startedAt = %v, want %v", got, started)
	}

	// A restart with a later start time does not move status.startTime.
	restarted := started.Add(10 * time.Minute)
	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{
		Phase: corev1.PodRunning, StartedAt: restarted, Seen: true,
	})
	pod, _ = st.GetPod("default", "app")
	if got := pod.Status.StartTime.Time; !got.Equal(started) {
		t.Errorf("status.startTime moved to %v after restart, want %v", got, started)
	}
}

func TestUpdatePodPhaseStateWaitingWithoutContainer(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "app", "img")); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	st.UpdatePodPhaseState("default", "app", corev1.PodPending, store.ContainerSyncState{Seen: false})
	pod, _ := st.GetPod("default", "app")
	cs := pod.Status.ContainerStatuses[0]
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != "ContainerCreating" {
		t.Fatalf("state = %+v, want Waiting ContainerCreating", cs.State)
	}
	if cs.Started != nil && *cs.Started {
		t.Errorf("Started = %v, want unset or false before the first start", cs.Started)
	}

	// While the unit is active but Podman lists no container yet, a
	// container that already crash-looped is reported as CrashLoopBackOff.
	st.UpdatePodRestartInfo("default", "app", 1, "", 1, true)
	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{Seen: false})
	pod, _ = st.GetPod("default", "app")
	cs = pod.Status.ContainerStatuses[0]
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != "CrashLoopBackOff" {
		t.Fatalf("state = %+v, want Waiting CrashLoopBackOff", cs.State)
	}
	if cs.Ready {
		t.Errorf("Ready = true while waiting in CrashLoopBackOff")
	}

	// The restarted container runs again: it is ready (no readiness probe),
	// although its last run ended with an error and systemd still reports
	// that run's exit status.
	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, Seen: true})
	st.UpdatePodRestartInfo("default", "app", 1, "", 137, false)
	st.UpdatePodPhaseState("default", "app", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, Seen: true})
	pod, _ = st.GetPod("default", "app")
	cs = pod.Status.ContainerStatuses[0]
	if cs.State.Running == nil || !cs.Ready {
		t.Fatalf("restarted running container: state = %+v ready = %v, want running and ready", cs.State, cs.Ready)
	}
	if !store.PodReady(pod) {
		t.Errorf("pod not Ready after its container runs again")
	}
}

func TestUpdatePodRestartInfo(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "app", "img"))

	st.UpdatePodRestartInfo("default", "app", 3, "", 1, true)
	pod, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(pod.Status.ContainerStatuses) != 1 {
		t.Fatalf("expected 1 container status, got %d", len(pod.Status.ContainerStatuses))
	}
	cs := pod.Status.ContainerStatuses[0]
	if cs.RestartCount != 3 {
		t.Errorf("expected RestartCount 3, got %d", cs.RestartCount)
	}
	if cs.LastTerminationState.Terminated == nil {
		t.Fatal("expected LastTerminationState.Terminated to be set")
	}
	if cs.LastTerminationState.Terminated.ExitCode != 1 {
		t.Errorf("expected exit code 1, got %d", cs.LastTerminationState.Terminated.ExitCode)
	}
	if cs.LastTerminationState.Terminated.Reason != "Error" {
		t.Errorf("expected reason Error, got %q", cs.LastTerminationState.Terminated.Reason)
	}
}

func TestUpdatePodRestartInfoCleanExit(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "app", "img"))
	st.UpdatePodRestartInfo("default", "app", 0, "", 0, true)
	pod, _ := st.GetPod("default", "app")
	if pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason != "Completed" {
		t.Errorf("expected reason Completed for exit code 0, got %q",
			pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason)
	}
}

func TestUpdatePodRestartInfoNotExitedYet(t *testing.T) {
	st := newStore(t)
	st.CreatePod(makePod("default", "app", "img"))
	// hasExited=false (unit still on its first, still-running attempt) — no
	// termination info should be recorded, only the restart count.
	st.UpdatePodRestartInfo("default", "app", 0, "", 0, false)
	pod, _ := st.GetPod("default", "app")
	if pod.Status.ContainerStatuses[0].LastTerminationState.Terminated != nil {
		t.Error("expected no LastTerminationState before the unit has exited once")
	}
}

func TestUpdatePodRestartInfoMissing(t *testing.T) {
	st := newStore(t)
	// Should not panic on missing pod
	st.UpdatePodRestartInfo("default", "ghost", 1, "", 1, true)
}

// systemd resets NRestarts on a manual restart. restartCount counts new
// container instances, never decreases, and does not count one automatic
// restart twice when NRestarts and the new container are seen in different
// passes.
func TestUpdatePodRestartInfoCountsManualRestart(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "manual", "img")); err != nil {
		t.Fatal(err)
	}
	count := func() int32 {
		pod, err := st.GetPod("default", "manual")
		if err != nil {
			t.Fatal(err)
		}
		return pod.Status.ContainerStatuses[0].RestartCount
	}
	step := func(what string, nRestarts int32, id string, want int32) {
		t.Helper()
		st.UpdatePodRestartInfo("default", "manual", nRestarts, id, 0, false)
		if got := count(); got != want {
			t.Fatalf("%s: restartCount = %d, want %d", what, got, want)
		}
	}
	step("first start", 0, "aaa", 0)
	step("same container again", 0, "aaa", 0)
	step("manual restart", 0, "bbb", 1)
	step("replay", 0, "bbb", 1)
	step("automatic restart in one pass", 1, "ccc", 2)
	step("automatic restart, no container listed yet", 2, "", 3)
	step("its container appears", 2, "ddd", 3)
	step("manual restart resets NRestarts", 0, "eee", 4)
	step("lower NRestarts, same container", 0, "eee", 4)
	step("crash loop not listed", 3, "", 7)
	step("next listed container", 3, "fff", 7)

	pod, _ := st.GetPod("default", "manual")
	if got := pod.Status.ContainerStatuses[0].ContainerID; got != "podman://fff" {
		t.Fatalf("containerID = %q", got)
	}
}

// TestUpdatePodRestartInfoAfterServerRestart: a new store (q8s restarted)
// keeps the stored count and does not add restarts on its first pass.
func TestUpdatePodRestartInfoAfterServerRestart(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "keep", "img")); err != nil {
		t.Fatal(err)
	}
	st.UpdatePodRestartInfo("default", "keep", 0, "aaa", 0, false)
	st.UpdatePodRestartInfo("default", "keep", 0, "bbb", 0, false)
	st.UpdatePodRestartInfo("default", "keep", 2, "ccc", 0, false)
	st.ForgetRestartSeenForTest()
	st.UpdatePodRestartInfo("default", "keep", 2, "ccc", 0, false)
	pod, _ := st.GetPod("default", "keep")
	if got := pod.Status.ContainerStatuses[0].RestartCount; got != 3 {
		t.Fatalf("restartCount after server restart = %d, want 3", got)
	}
}

// --- Service ---

func TestServiceCRUD(t *testing.T) {
	st := newStore(t)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "mysvc", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}

	created, err := st.CreateService(svc)
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	if created.Name != "mysvc" {
		t.Fatalf("unexpected name: %s", created.Name)
	}

	got, err := st.GetService("default", "mysvc")
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if got.Name != "mysvc" {
		t.Fatalf("expected mysvc, got %s", got.Name)
	}

	svcs := st.Services("default")
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}

	if err := st.DeleteService("default", "mysvc"); err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	if _, err := st.GetService("default", "mysvc"); err == nil {
		t.Fatal("expected error after delete")
	}
}

// TestServiceDefaultFields pins tic-e014: CreateService must populate the
// standard fields a real k8s API server would, so kubectl renders CLUSTER-IP,
// AGE, and PORT(S) instead of blanks. creationTimestamp set, an allocated
// ClusterIP, port protocol defaulted to TCP. Explicit values are kept.
func TestServiceDefaultFields(t *testing.T) {
	st := newStore(t)
	if err := st.SetServiceCIDR("192.0.2.0/24"); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Port: 5432, NodePort: 30543}},
		},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	if created.CreationTimestamp.IsZero() {
		t.Error("creationTimestamp not set")
	}
	if created.Spec.ClusterIP != "192.0.2.2" {
		t.Errorf("clusterIP = %q, want 192.0.2.2", created.Spec.ClusterIP)
	}
	if len(created.Spec.Ports) != 1 || created.Spec.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("port protocol = %q, want TCP", created.Spec.Ports[0].Protocol)
	}

	// Explicit values must be preserved, not overwritten.
	explicit, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc2", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "192.0.2.5",
			Ports:     []corev1.ServicePort{{Port: 53, Protocol: corev1.ProtocolUDP}},
		},
	})
	if err != nil {
		t.Fatalf("CreateService svc2: %v", err)
	}
	if explicit.Spec.ClusterIP != "192.0.2.5" {
		t.Errorf("explicit clusterIP overwritten: %q", explicit.Spec.ClusterIP)
	}
	if explicit.Spec.Ports[0].Protocol != corev1.ProtocolUDP {
		t.Errorf("explicit protocol overwritten: %q", explicit.Spec.Ports[0].Protocol)
	}
}

// TestServiceUpdatePreservesCreationTimestamp pins that an update (e.g. the
// post-create NodePort re-store, or kubectl apply) doesn't blank the
// creationTimestamp — which would make AGE render <unknown> again. tic-e014.
func TestServiceUpdatePreservesCreationTimestamp(t *testing.T) {
	st := newStore(t)
	created, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	orig := created.CreationTimestamp

	// Simulate a full-object update that carries no creationTimestamp.
	updated := created.DeepCopy()
	updated.CreationTimestamp = metav1.Time{}
	updated.Spec.Ports = append(updated.Spec.Ports, corev1.ServicePort{Port: 443})
	got, err := st.UpdateService(updated)
	if err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	if got.CreationTimestamp.IsZero() || !got.CreationTimestamp.Equal(&orig) {
		t.Errorf("creationTimestamp not preserved: got %v want %v", got.CreationTimestamp, orig)
	}
	if got.Spec.Ports[1].Protocol != corev1.ProtocolTCP {
		t.Errorf("added port protocol not defaulted: %q", got.Spec.Ports[1].Protocol)
	}
}

func TestServiceDuplicate(t *testing.T) {
	st := newStore(t)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"}}
	st.CreateService(svc)
	_, err := st.CreateService(svc)
	if err == nil {
		t.Fatal("expected duplicate error")
	}
}

// --- PVC ---

func TestPVCCRUD(t *testing.T) {
	st := newStore(t)

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "mydata", Namespace: "default"},
	}

	created, err := st.CreatePVC(pvc)
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	if created.Name != "mydata" {
		t.Fatalf("unexpected name: %s", created.Name)
	}
	if created.Status.Phase != corev1.ClaimBound {
		t.Fatalf("expected phase %q, got %q", corev1.ClaimBound, created.Status.Phase)
	}
	if created.Spec.StorageClassName == nil || *created.Spec.StorageClassName != quadlet.StorageClassStandard {
		t.Fatalf("expected defaulted storageClassName %q, got %v", quadlet.StorageClassStandard, created.Spec.StorageClassName)
	}
	if want := quadlet.PVCVolumeNameWithUID("default", "mydata", string(created.UID)); created.Spec.VolumeName != want {
		t.Fatalf("expected volumeName %q, got %q", want, created.Spec.VolumeName)
	}

	got, err := st.GetPVC("default", "mydata")
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	if got.Name != "mydata" {
		t.Fatalf("expected mydata, got %s", got.Name)
	}

	pvcs := st.PVCs("default")
	if len(pvcs) != 1 {
		t.Fatalf("expected 1 PVC, got %d", len(pvcs))
	}
	if len(st.AllPVCs()) != 1 {
		t.Fatalf("expected 1 in AllPVCs, got %d", len(st.AllPVCs()))
	}

	if err := st.DeletePVC("default", "mydata"); err != nil {
		t.Fatalf("DeletePVC: %v", err)
	}
	if _, err := st.GetPVC("default", "mydata"); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestPVCCreateBindsAndRecordsEvent(t *testing.T) {
	st := newStore(t)

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: strPtr(quadlet.StorageClassHostPath),
		},
	}
	created, err := st.CreatePVC(pvc)
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	// hostpath claims bind too, but have no named volume to point at.
	if created.Status.Phase != corev1.ClaimBound {
		t.Fatalf("expected phase %q, got %q", corev1.ClaimBound, created.Status.Phase)
	}
	if created.Spec.VolumeName != "" {
		t.Fatalf("expected empty volumeName for hostpath, got %q", created.Spec.VolumeName)
	}

	events := st.AllEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.Reason != "ProvisioningSucceeded" || ev.Type != corev1.EventTypeNormal {
		t.Fatalf("unexpected event: reason=%q type=%q", ev.Reason, ev.Type)
	}
	if ev.InvolvedObject.Kind != "PersistentVolumeClaim" || ev.InvolvedObject.Name != "data" {
		t.Fatalf("unexpected involved object: %+v", ev.InvolvedObject)
	}
}

func strPtr(s string) *string { return &s }

// --- ConfigMap ---

func TestConfigMapCRUD(t *testing.T) {
	st := newStore(t)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "myconfig", Namespace: "default"},
		Data:       map[string]string{"key1": "value1"},
	}

	created, err := st.CreateConfigMap(cm)
	if err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	if created.Data["key1"] != "value1" {
		t.Fatalf("expected key1=value1, got %s", created.Data["key1"])
	}

	got, err := st.GetConfigMap("default", "myconfig")
	if err != nil {
		t.Fatalf("GetConfigMap: %v", err)
	}
	if got.Data["key1"] != "value1" {
		t.Fatalf("expected key1=value1, got %s", got.Data["key1"])
	}

	// Update
	updated, err := st.UpdateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "myconfig", Namespace: "default"},
		Data:       map[string]string{"key1": "newvalue"},
	})
	if err != nil {
		t.Fatalf("UpdateConfigMap: %v", err)
	}
	if updated.Data["key1"] != "newvalue" {
		t.Fatalf("expected newvalue, got %s", updated.Data["key1"])
	}

	// UID preserved on update
	if updated.UID != created.UID {
		t.Fatalf("UID should be preserved on update")
	}

	cms := st.ConfigMaps("default")
	if len(cms) != 1 {
		t.Fatalf("expected 1 configmap, got %d", len(cms))
	}

	if err := st.DeleteConfigMap("default", "myconfig"); err != nil {
		t.Fatalf("DeleteConfigMap: %v", err)
	}
	if _, err := st.GetConfigMap("default", "myconfig"); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestConfigMapUpdateNotFound(t *testing.T) {
	st := newStore(t)
	_, err := st.UpdateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default"},
	})
	if err == nil {
		t.Fatal("expected error updating nonexistent configmap")
	}
}

func TestConfigMapFiles(t *testing.T) {
	st := newStore(t)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
		Data:       map[string]string{"a": "1"},
	}
	st.CreateConfigMap(cm)

	files := st.ConfigMapFiles()
	if len(files) != 1 {
		t.Fatalf("expected 1 configmap file entry, got %d", len(files))
	}
	if files[0].Name != "cfg" {
		t.Fatalf("expected cfg, got %s", files[0].Name)
	}
}

// --- Secret ---

func TestSecretCRUD(t *testing.T) {
	st := newStore(t)

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mysecret", Namespace: "default"},
		Data:       map[string][]byte{"password": []byte("s3cr3t")},
	}

	created, err := st.CreateSecret(sec)
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	got, err := st.GetSecret("default", "mysecret")
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if string(got.Data["password"]) != "s3cr3t" {
		t.Fatalf("unexpected secret data")
	}

	secs := st.Secrets("default")
	if len(secs) != 1 {
		t.Fatalf("expected 1 secret, got %d", len(secs))
	}
	if len(st.AllSecrets()) != 1 {
		t.Fatalf("expected 1 in AllSecrets, got %d", len(st.AllSecrets()))
	}

	_ = created
	if err := st.DeleteSecret("default", "mysecret"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}
}

// --- Job ---

func TestJobCRUD(t *testing.T) {
	st := newStore(t)

	job := makeJob("default", "myjob")
	created, err := st.CreateJob(job)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if created.Name != "myjob" {
		t.Fatalf("unexpected name: %s", created.Name)
	}

	got, err := st.GetJob("default", "myjob")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.Name != "myjob" {
		t.Fatalf("expected myjob, got %s", got.Name)
	}

	jobs := st.Jobs("default")
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	if len(st.AllJobs()) != 1 {
		t.Fatalf("expected 1 in AllJobs, got %d", len(st.AllJobs()))
	}

	if err := st.DeleteJob("default", "myjob"); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if _, err := st.GetJob("default", "myjob"); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestUpdateJobStatus(t *testing.T) {
	st := newStore(t)
	st.CreateJob(makeJob("default", "j"))

	st.UpdateJobStatus("default", "j", 1, 0, 0)
	got, _ := st.GetJob("default", "j")
	if got.Status.Active != 1 {
		t.Fatalf("expected Active=1, got %d", got.Status.Active)
	}

	st.UpdateJobStatus("default", "j", 0, 1, 0)
	got, _ = st.GetJob("default", "j")
	if got.Status.Succeeded != 1 {
		t.Fatalf("expected Succeeded=1, got %d", got.Status.Succeeded)
	}

	st.UpdateJobStatus("default", "j", 0, 0, 1)
	got, _ = st.GetJob("default", "j")
	if got.Status.Failed != 1 {
		t.Fatalf("expected Failed=1, got %d", got.Status.Failed)
	}
}

func TestUpdateJobStatusMissing(t *testing.T) {
	st := newStore(t)
	// Should not panic on missing job
	st.UpdateJobStatus("default", "ghost", 1, 0, 0)
}
func TestUpdateJobTimes(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreateJob(makeJob("default", "j")); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	start := time.Unix(1700000100, 0).UTC()
	completion := time.Unix(1700000400, 0).UTC()

	st.UpdateJobTimes("default", "j", start, time.Time{})
	job, _ := st.GetJob("default", "j")
	if job.Status.StartTime == nil || !job.Status.StartTime.Time.Equal(start) {
		t.Fatalf("startTime = %v, want %v", job.Status.StartTime, start)
	}
	if job.Status.CompletionTime != nil {
		t.Fatalf("completionTime = %v, want unset on a running Job", job.Status.CompletionTime)
	}
	rv := job.ResourceVersion

	// The same times do not bump the resourceVersion.
	st.UpdateJobTimes("default", "j", start, time.Time{})
	job, _ = st.GetJob("default", "j")
	if job.ResourceVersion != rv {
		t.Fatalf("unchanged times bumped resourceVersion from %s to %s", rv, job.ResourceVersion)
	}

	// startTime is never moved, completionTime is set once on success.
	later := start.Add(time.Hour)
	st.UpdateJobTimes("default", "j", later, completion)
	job, _ = st.GetJob("default", "j")
	if !job.Status.StartTime.Time.Equal(start) {
		t.Fatalf("startTime moved to %v, want %v", job.Status.StartTime, start)
	}
	if job.Status.CompletionTime == nil || !job.Status.CompletionTime.Time.Equal(completion) {
		t.Fatalf("completionTime = %v, want %v", job.Status.CompletionTime, completion)
	}
	rv = job.ResourceVersion

	st.UpdateJobTimes("default", "j", later, completion.Add(time.Hour))
	job, _ = st.GetJob("default", "j")
	if job.ResourceVersion != rv {
		t.Fatalf("completionTime was overwritten and bumped resourceVersion")
	}
	if !job.Status.CompletionTime.Time.Equal(completion) {
		t.Fatalf("completionTime moved to %v, want %v", job.Status.CompletionTime, completion)
	}
}

func TestUpdateJobTimesMissing(t *testing.T) {
	st := newStore(t)
	st.UpdateJobTimes("default", "ghost", time.Now(), time.Now())
}

// --- CronJob ---

func TestCronJobCRUD(t *testing.T) {
	st := newStore(t)

	cj := makeCronJob("default", "mycron", "0 * * * *")
	created, err := st.CreateCronJob(cj)
	if err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	if created.Name != "mycron" {
		t.Fatalf("unexpected name: %s", created.Name)
	}

	got, err := st.GetCronJob("default", "mycron")
	if err != nil {
		t.Fatalf("GetCronJob: %v", err)
	}
	if got.Spec.Schedule != "0 * * * *" {
		t.Fatalf("unexpected schedule: %s", got.Spec.Schedule)
	}

	cjs := st.CronJobs("default")
	if len(cjs) != 1 {
		t.Fatalf("expected 1 cronjob, got %d", len(cjs))
	}
	if len(st.AllCronJobs()) != 1 {
		t.Fatalf("expected 1 in AllCronJobs, got %d", len(st.AllCronJobs()))
	}

	if err := st.DeleteCronJob("default", "mycron"); err != nil {
		t.Fatalf("DeleteCronJob: %v", err)
	}
	if _, err := st.GetCronJob("default", "mycron"); err == nil {
		t.Fatal("expected error after delete")
	}
}

// --- ResourceVersion ---

func TestResourceVersionIncrements(t *testing.T) {
	st := newStore(t)
	rv0 := st.ResourceVersion()

	st.CreatePod(makePod("default", "p1", "img"))
	rv1 := st.ResourceVersion()
	if rv1 <= rv0 {
		t.Fatalf("ResourceVersion should increment after create: %d -> %d", rv0, rv1)
	}

	st.CreatePod(makePod("default", "p2", "img"))
	rv2 := st.ResourceVersion()
	if rv2 <= rv1 {
		t.Fatalf("ResourceVersion should increment after second create: %d -> %d", rv1, rv2)
	}
}

// --- Persistence ---

func TestPersistence(t *testing.T) {
	dir := settledTempDir(t)
	file := filepath.Join(dir, "store.json")

	// Write
	st1, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load (new file): %v", err)
	}
	t.Cleanup(st1.Close)
	created, err := st1.CreatePod(makePod("default", "nginx", "nginx:latest"))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if _, err := st1.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "staging"}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}

	// The store saves asynchronously; reload until the objects are on disk
	// (a fixed sleep is flaky on slower CI runners).
	st2 := reloadUntil(t, file, func(st *store.Store) bool {
		_, errPod := st.GetPod("default", "nginx")
		_, errNS := st.GetNamespace("staging")
		return errPod == nil && errNS == nil
	})

	pod, err := st2.GetPod("default", "nginx")
	if err != nil {
		t.Fatalf("pod not found after reload: %v", err)
	}
	if pod.Spec.Containers[0].Image != "nginx:latest" {
		t.Fatalf("unexpected image: %s", pod.Spec.Containers[0].Image)
	}
	if pod.UID != created.UID {
		t.Fatalf("pod UID after reload = %q, want the persisted %q", pod.UID, created.UID)
	}

	if _, err := st2.GetNamespace("staging"); err != nil {
		t.Fatalf("namespace not found after reload: %v", err)
	}

	// Default namespace always present
	if _, err := st2.GetNamespace("default"); err != nil {
		t.Fatalf("default namespace missing after reload: %v", err)
	}
}

func TestLoadNonExistentFile(t *testing.T) {
	dir := settledTempDir(t)
	file := filepath.Join(dir, "nosuchfile.json")
	st, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load of missing file should return empty store: %v", err)
	}
	t.Cleanup(st.Close)
	// Should have default namespace
	if _, err := st.GetNamespace("default"); err != nil {
		t.Fatalf("default namespace missing in new store: %v", err)
	}
}

func TestLoadCorruptedFile(t *testing.T) {
	dir := settledTempDir(t)
	file := filepath.Join(dir, "store.json")
	if err := os.WriteFile(file, []byte("not valid json"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := store.Load(file)
	if err == nil {
		t.Fatal("expected error loading corrupted store file")
	}
}

// TestLoadNormalizesLegacySecrets is the tic-c627 regression: a secret
// persisted before the tic-b31a fix keeps its real content only in
// stringData (or in a dual data+stringData map). store.Load must fold
// stringData into Data at load time so a bare restart's restoreSecretFiles
// (which writes from Data alone) rewrites real content, not empty files.
func TestLoadNormalizesLegacySecrets(t *testing.T) {
	dir := settledTempDir(t)
	file := filepath.Join(dir, "store.json")

	// stringData-only legacy secret (content nowhere in data) + a dual-map
	// secret where stringData must win on the conflicting key.
	legacy := `{
	  "secrets": [
	    {
	      "apiVersion": "v1", "kind": "Secret",
	      "metadata": {"name": "tls-only", "namespace": "default"},
	      "stringData": {"cert.pem": "PEMDATA", "key.pem": "KEYDATA"}
	    },
	    {
	      "apiVersion": "v1", "kind": "Secret",
	      "metadata": {"name": "dual", "namespace": "default"},
	      "data": {"a": "b2xk", "b": "a2VwdA=="},
	      "stringData": {"a": "new"}
	    }
	  ]
	}`
	if err := os.WriteFile(file, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(st.Close)

	tlsOnly, err := st.GetSecret("default", "tls-only")
	if err != nil {
		t.Fatalf("GetSecret tls-only: %v", err)
	}
	if tlsOnly.StringData != nil {
		t.Errorf("StringData should be cleared after load, got %v", tlsOnly.StringData)
	}
	if got := string(tlsOnly.Data["cert.pem"]); got != "PEMDATA" {
		t.Errorf("cert.pem not folded into Data: got %q", got)
	}
	if got := string(tlsOnly.Data["key.pem"]); got != "KEYDATA" {
		t.Errorf("key.pem not folded into Data: got %q", got)
	}

	dual, err := st.GetSecret("default", "dual")
	if err != nil {
		t.Fatalf("GetSecret dual: %v", err)
	}
	if dual.StringData != nil {
		t.Errorf("StringData should be cleared after load, got %v", dual.StringData)
	}
	// stringData wins on the conflicting key "a"; the data-only key "b" (base64
	// "kept") survives untouched.
	if got := string(dual.Data["a"]); got != "new" {
		t.Errorf("stringData should win on key a: got %q", got)
	}
	if got := string(dual.Data["b"]); got != "kept" {
		t.Errorf("data-only key b should survive: got %q", got)
	}
}

// TestLoadIgnoresLegacyReplicaPorts: snapshots written by an older q8s carry
// a replicaPorts map. The allocator is gone, but such a snapshot must still
// load (the field is ignored) so an upgrade keeps its existing objects.
func TestLoadIgnoresLegacyReplicaPorts(t *testing.T) {
	file := filepath.Join(settledTempDir(t), "store.json")
	legacy := `{
		"resourceVersion": 7,
		"pods": [{"metadata":{"name":"nginx","namespace":"default"},"spec":{"containers":[{"name":"nginx","image":"nginx:latest"}]}}],
		"deployments": [{"metadata":{"name":"web","namespace":"default"},"spec":{"replicas":1,"template":{"metadata":{"labels":{"app":"web"}},"spec":{"containers":[{"name":"web","image":"nginx:latest"}]}}}}],
		"replicaPorts": {"default/web/0/8080": 20001}
	}`
	if err := os.WriteFile(file, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load of legacy snapshot: %v", err)
	}
	t.Cleanup(st.Close)
	if _, err := st.GetPod("default", "nginx"); err != nil {
		t.Errorf("legacy snapshot pod not loaded: %v", err)
	}
	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Errorf("legacy snapshot deployment not loaded: %v", err)
	}
}

// --- NodePort allocation ---

// TestAllocateNodePortInRange: an allocated node port lands in the k8s
// service-node-port range and is stable/skippable.
func TestAllocateNodePortInRange(t *testing.T) {
	s := store.New()
	key := types.NamespacedName{Namespace: "default", Name: "svc"}
	p := s.AllocateNodePort(key)
	if p < store.NodePortMin || p > store.NodePortMax {
		t.Fatalf("nodePort %d out of range %d-%d", p, store.NodePortMin, store.NodePortMax)
	}
}

// TestAllocateNodePortSkipsUsed: allocation avoids a node port another
// Service already holds.
func TestAllocateNodePortSkipsUsed(t *testing.T) {
	s := store.New()
	sc := corev1.ServiceTypeNodePort
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "taken", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type:  sc,
			Ports: []corev1.ServicePort{{Port: 80, NodePort: store.NodePortMin}},
		},
	}
	if _, err := s.CreateService(svc); err != nil {
		t.Fatal(err)
	}
	other := types.NamespacedName{Namespace: "default", Name: "other"}
	if got := s.AllocateNodePort(other); got == store.NodePortMin {
		t.Errorf("allocator handed out an already-used nodePort %d", got)
	}
}

// TestNodePortAvailable: range and collision checks for an explicit request.
func TestNodePortAvailable(t *testing.T) {
	s := store.New()
	svc := types.NamespacedName{Namespace: "default", Name: "svc"}
	if s.NodePortAvailable(80, svc) {
		t.Error("port 80 is below the nodePort range but reported available")
	}
	if s.NodePortAvailable(store.NodePortMax+1, svc) {
		t.Error("port above the range reported available")
	}
	if !s.NodePortAvailable(store.NodePortMin, svc) {
		t.Error("a free in-range nodePort should be available")
	}
}

// TestNodePortConflictsWithHostPort: a pod's published hostPort blocks the
// same number being handed out as a nodePort (both bind the host).
func TestNodePortConflictsWithHostPort(t *testing.T) {
	s := store.New()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Ports: []corev1.ContainerPort{{ContainerPort: 80, HostPort: store.NodePortMin}},
		}}},
	}
	if _, err := s.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	svc := types.NamespacedName{Namespace: "default", Name: "svc"}
	if s.NodePortAvailable(store.NodePortMin, svc) {
		t.Error("nodePort colliding with a pod hostPort should be unavailable")
	}
}

// reloadUntil loads the store file until ready reports the expected state or
// five seconds pass. The store persists from a background goroutine, so a
// test cannot know when the file is written.
func reloadUntil(t *testing.T, file string, ready func(*store.Store) bool) *store.Store {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := store.Load(file)
		if err == nil && ready(st) {
			t.Cleanup(st.Close)
			return st
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("Load %s: %v", file, err)
			}
			t.Fatalf("store file %s did not reach the expected state within 5s", file)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// settledTempDir is t.TempDir. Saves used to run on background goroutines
// that could still be writing when a test returned; they are synchronous now,
// so plain t.TempDir cleans up reliably.
func settledTempDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// kubectl run --attach waits for the Ready condition, so the conditions must
// follow the containers' readiness.
func TestPodConditionsFollowReadiness(t *testing.T) {
	s := store.New()
	if _, err := s.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
	}); err != nil {
		t.Fatal(err)
	}
	cond := func() map[corev1.PodConditionType]corev1.ConditionStatus {
		p, _ := s.GetPod("default", "c")
		m := map[corev1.PodConditionType]corev1.ConditionStatus{}
		for _, c := range p.Status.Conditions {
			m[c.Type] = c.Status
		}
		return m
	}
	s.UpdatePodPhase("default", "c", corev1.PodPending, "")
	if got := cond(); got[corev1.PodReady] != corev1.ConditionFalse || got[corev1.PodScheduled] != corev1.ConditionTrue {
		t.Fatalf("pending: %v", got)
	}
	s.UpdatePodPhase("default", "c", corev1.PodRunning, "")
	if got := cond(); got[corev1.PodReady] != corev1.ConditionTrue || got[corev1.ContainersReady] != corev1.ConditionTrue {
		t.Fatalf("running: %v", got)
	}
	s.UpdatePodPhase("default", "c", corev1.PodRunning, "down")
	if got := cond(); got[corev1.PodReady] != corev1.ConditionFalse {
		t.Fatalf("down: %v", got)
	}
}

// The phase pass runs before the restart-info pass in the same reconcile, so
// the waiting reason must be refreshed when the restart is recorded.
func TestWaitingReasonFollowsRestartInfo(t *testing.T) {
	s := store.New()
	if _, err := s.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cl", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "cl", Image: "busybox"}}},
	}); err != nil {
		t.Fatal(err)
	}
	s.UpdatePodPhaseState("default", "cl", corev1.PodRunning, store.ContainerSyncState{})
	s.UpdatePodRestartInfo("default", "cl", 1, "", 3, true)
	p, _ := s.GetPod("default", "cl")
	w := p.Status.ContainerStatuses[0].State.Waiting
	if w == nil || w.Reason != "CrashLoopBackOff" {
		t.Fatalf("state = %+v, want waiting CrashLoopBackOff", p.Status.ContainerStatuses[0].State)
	}
}

// A restart for a new template resets the pod; until podman reports a
// container that started after the reset, the old one is ignored and the
// pod is not Ready, so kubectl rollout status keeps waiting.
func TestResetPodForRestartIgnoresPreviousContainer(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "web-0", "img")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	st.UpdatePodPhaseState("default", "web-0", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: old, Seen: true})
	if p, _ := st.GetPod("default", "web-0"); store.PodReady(p) {
		t.Fatal("old container: pod should not be Ready, it started before the pod existed")
	}

	st.ResetPodForRestart("default", "web-0")
	p, _ := st.GetPod("default", "web-0")
	if p.Status.Phase != corev1.PodPending || store.PodReady(p) || time.Since(p.CreationTimestamp.Time) > 5*time.Second {
		t.Fatalf("after reset: phase=%s ready=%v created=%v", p.Status.Phase, store.PodReady(p), p.CreationTimestamp)
	}
	st.UpdatePodPhaseState("default", "web-0", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: old, Seen: true})
	if p, _ := st.GetPod("default", "web-0"); p.Status.Phase != corev1.PodPending || store.PodReady(p) {
		t.Fatalf("previous container still counted: phase=%s ready=%v", p.Status.Phase, store.PodReady(p))
	}
	fresh := time.Now().Add(time.Second).Truncate(time.Second)
	st.UpdatePodPhaseState("default", "web-0", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: fresh, Seen: true})
	if p, _ := st.GetPod("default", "web-0"); p.Status.Phase != corev1.PodRunning || !store.PodReady(p) {
		t.Fatalf("new container: phase=%s ready=%v", p.Status.Phase, store.PodReady(p))
	}
}

// A rollout replaces the pod in place (same name and UID): the old container,
// still stopping after the reset, must not have its ID recorded, or the new
// container would count as a restart of the new pod.
func TestResetPodForRestartKeepsRestartCountZero(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "roll-0", "img")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	st.UpdatePodRestartInfoStarted("default", "roll-0", 0, "aaa", old, 0, false)
	st.ResetPodForRestart("default", "roll-0")
	st.UpdatePodRestartInfoStarted("default", "roll-0", 0, "aaa", old, 0, false)
	fresh := time.Now().Add(time.Second).Truncate(time.Second)
	st.UpdatePodRestartInfoStarted("default", "roll-0", 0, "bbb", fresh, 0, false)
	p, _ := st.GetPod("default", "roll-0")
	cs := p.Status.ContainerStatuses[0]
	if cs.RestartCount != 0 || cs.ContainerID != "podman://bbb" {
		t.Fatalf("after rollout: restartCount=%d containerID=%q, want 0 podman://bbb", cs.RestartCount, cs.ContainerID)
	}
	st.UpdatePodRestartInfoStarted("default", "roll-0", 0, "ccc", fresh.Add(time.Minute), 0, false)
	if p, _ := st.GetPod("default", "roll-0"); p.Status.ContainerStatuses[0].RestartCount != 1 {
		t.Fatalf("a later manual restart must still count: %d", p.Status.ContainerStatuses[0].RestartCount)
	}
}

// kubectl describe prints Last State's Started unconditionally, so a restart
// must carry the start of the run that ended, not null or an older run's.
func TestLastStateStartedAtIsTheEndedRun(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "r", "img")); err != nil {
		t.Fatal(err)
	}
	run1 := time.Now().Add(2 * time.Second).Truncate(time.Second)
	st.UpdatePodPhaseState("default", "r", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: run1, Seen: true})
	// The container exits and is removed (--rm): podman lists nothing.
	st.UpdatePodPhaseState("default", "r", corev1.PodRunning, store.ContainerSyncState{})
	st.UpdatePodRestartInfo("default", "r", 1, "", 3, true)
	p, _ := st.GetPod("default", "r")
	if got := p.Status.ContainerStatuses[0].LastTerminationState.Terminated.StartedAt.Time; !got.Equal(run1) {
		t.Fatalf("restart 1 startedAt = %v, want %v", got, run1)
	}

	run2 := run1.Add(10 * time.Second)
	st.UpdatePodPhaseState("default", "r", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: run2, Seen: true})
	st.UpdatePodPhaseState("default", "r", corev1.PodRunning, store.ContainerSyncState{})
	st.UpdatePodRestartInfo("default", "r", 2, "", 3, true)
	p, _ = st.GetPod("default", "r")
	if got := p.Status.ContainerStatuses[0].LastTerminationState.Terminated.StartedAt.Time; !got.Equal(run2) {
		t.Fatalf("restart 2 startedAt = %v, want %v (not the older run)", got, run2)
	}
}

// Once the restarted container runs again systemd reports exit status 0 for
// the new run; that must not overwrite the ended run's exit code, and the
// ended run's start must not be replaced by the new run's.
func TestLastStateSurvivesTheNextRun(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "n", "img")); err != nil {
		t.Fatal(err)
	}
	run1 := time.Now().Add(2 * time.Second).Truncate(time.Second)
	run2 := run1.Add(10 * time.Second)
	st.UpdatePodPhaseState("default", "n", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: run1, Seen: true})
	// Auto-restart window: container gone, systemd reports exit 3.
	st.UpdatePodPhaseState("default", "n", corev1.PodRunning, store.ContainerSyncState{})
	st.UpdatePodRestartInfo("default", "n", 0, "", 3, true)
	st.UpdatePodRestartInfo("default", "n", 0, "", 3, true) // same window again: no change
	// Next run: counter up, status 0, not exited.
	st.UpdatePodPhaseState("default", "n", corev1.PodRunning, store.ContainerSyncState{Phase: corev1.PodRunning, StartedAt: run2, Seen: true})
	st.UpdatePodRestartInfo("default", "n", 1, "", 0, false)
	p, _ := st.GetPod("default", "n")
	cs := p.Status.ContainerStatuses[0]
	last := cs.LastTerminationState.Terminated
	if cs.RestartCount != 1 || last == nil || last.ExitCode != 3 || last.Reason != "Error" {
		t.Fatalf("restarts=%d lastState=%+v, want 1 and exit 3 Error", cs.RestartCount, last)
	}
	if !last.StartedAt.Time.Equal(run1) || last.FinishedAt.IsZero() {
		t.Fatalf("lastState started=%v finished=%v, want started %v and a finish time", last.StartedAt, last.FinishedAt, run1)
	}
}

func TestUpdatePodContainerPhasesInitContainers(t *testing.T) {
	st := newStore(t)
	_, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{
				{Name: "first", Image: "busybox:1.36"},
				{Name: "second", Image: "busybox:1.36"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	st.UpdatePodContainerPhases("default", "demo", corev1.PodPending,
		map[string]store.ContainerSyncState{"demo-app": {Phase: corev1.PodPending}},
		map[string]store.ContainerSyncState{
			"first":  {Phase: corev1.PodSucceeded, Seen: true, StartedAt: time.Now()},
			"second": {Phase: corev1.PodRunning, Seen: true, StartedAt: time.Now()},
		})
	got, err := st.GetPod("default", "demo")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if len(got.Status.InitContainerStatuses) != 2 {
		t.Fatalf("initContainerStatuses = %d, want 2", len(got.Status.InitContainerStatuses))
	}
	if got.Status.InitContainerStatuses[0].Name != "first" || got.Status.InitContainerStatuses[1].Name != "second" {
		t.Fatalf("init statuses not in spec order: %+v", got.Status.InitContainerStatuses)
	}
	if got.Status.InitContainerStatuses[0].State.Terminated == nil ||
		got.Status.InitContainerStatuses[0].State.Terminated.ExitCode != 0 {
		t.Errorf("first init status = %+v, want terminated exit 0", got.Status.InitContainerStatuses[0].State)
	}
	if got.Status.InitContainerStatuses[1].State.Running == nil {
		t.Errorf("second init status = %+v, want running", got.Status.InitContainerStatuses[1].State)
	}
	if conditionTrue(got, corev1.PodInitialized) {
		t.Error("Initialized must stay False while an init container has not completed")
	}

	st.UpdatePodContainerPhases("default", "demo", corev1.PodRunning,
		map[string]store.ContainerSyncState{"demo-app": {Phase: corev1.PodRunning, Seen: true}},
		map[string]store.ContainerSyncState{
			"first":  {Phase: corev1.PodSucceeded, Seen: true},
			"second": {Phase: corev1.PodSucceeded, Seen: true},
		})
	got, _ = st.GetPod("default", "demo")
	if !conditionTrue(got, corev1.PodInitialized) {
		t.Error("Initialized must be True once every plain init container completed")
	}
	for _, cs := range got.Status.InitContainerStatuses {
		if !cs.Ready {
			t.Errorf("init container %s Ready = false after completion", cs.Name)
		}
	}
}

func TestUpdatePodContainerPhasesInitFinishedAt(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0))},
		Spec: corev1.PodSpec{
			Containers:     []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}},
		},
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	start := time.Unix(1700000100, 0).UTC()
	exit := time.Unix(1700000160, 0).UTC()
	st.UpdatePodContainerPhases("default", "demo", corev1.PodRunning,
		map[string]store.ContainerSyncState{"demo-app": {Phase: corev1.PodRunning, Seen: true}},
		map[string]store.ContainerSyncState{
			"prepare": {Phase: corev1.PodSucceeded, Seen: true, StartedAt: start, ExitedAt: exit},
		})
	pod, _ := st.GetPod("default", "demo")
	if len(pod.Status.InitContainerStatuses) != 1 {
		t.Fatalf("initContainerStatuses = %+v", pod.Status.InitContainerStatuses)
	}
	terminated := pod.Status.InitContainerStatuses[0].State.Terminated
	if terminated == nil {
		t.Fatalf("init state = %+v, want terminated", pod.Status.InitContainerStatuses[0].State)
	}
	if !terminated.StartedAt.Time.Equal(start) {
		t.Errorf("startedAt = %v, want %v", terminated.StartedAt, start)
	}
	if !terminated.FinishedAt.Time.Equal(exit) {
		t.Errorf("finishedAt = %v, want %v", terminated.FinishedAt, exit)
	}
}

func TestUpdatePodContainerPhasesInitializing(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreatePod(makePod("default", "app", "img")); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	st.UpdatePodContainerPhases("default", "app", corev1.PodRunning, map[string]store.ContainerSyncState{
		"app": {Phase: corev1.PodRunning, Seen: true},
	})
	pod, _ := st.GetPod("default", "app")
	if !pod.Status.ContainerStatuses[0].Ready {
		t.Fatal("app container should be ready before it starts initializing")
	}

	st.UpdatePodContainerPhases("default", "app", corev1.PodPending, map[string]store.ContainerSyncState{
		"app": {Phase: corev1.PodPending, Initializing: true},
	})
	pod, _ = st.GetPod("default", "app")
	cs := pod.Status.ContainerStatuses[0]
	if cs.Ready {
		t.Error("Ready = true, want false while the pod initializes")
	}
	if cs.Started == nil || *cs.Started {
		t.Errorf("Started = %v, want false while the pod initializes", cs.Started)
	}
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != "PodInitializing" {
		t.Errorf("state = %+v, want waiting PodInitializing", cs.State)
	}
	if conditionTrue(pod, corev1.PodReady) || conditionTrue(pod, corev1.ContainersReady) {
		t.Errorf("Ready/ContainersReady conditions = %+v, want both False", pod.Status.Conditions)
	}

	rv := pod.ResourceVersion
	st.UpdatePodContainerPhases("default", "app", corev1.PodPending, map[string]store.ContainerSyncState{
		"app": {Phase: corev1.PodPending, Initializing: true},
	})
	pod, _ = st.GetPod("default", "app")
	if pod.ResourceVersion != rv {
		t.Fatalf("unchanged initializing observation bumped resourceVersion from %s to %s", rv, pod.ResourceVersion)
	}
}

func conditionTrue(pod *corev1.Pod, kind corev1.PodConditionType) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == kind {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// TestServiceTypeDefaultsToClusterIP: kubectl expose sends no type; like
// Kubernetes the stored Service is ClusterIP, an explicit type is kept.
func TestServiceTypeDefaultsToClusterIP(t *testing.T) {
	st := newStore(t)
	for name, typ := range map[string]corev1.ServiceType{"plain": "", "np": corev1.ServiceTypeNodePort} {
		svc, err := st.CreateService(&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       corev1.ServiceSpec{Type: typ, Ports: []corev1.ServicePort{{Port: 80}}},
		})
		if err != nil {
			t.Fatalf("CreateService %s: %v", name, err)
		}
		want := typ
		if want == "" {
			want = corev1.ServiceTypeClusterIP
		}
		if svc.Spec.Type != want {
			t.Errorf("%s: type = %q, want %q", name, svc.Spec.Type, want)
		}
	}
}
