package store_test

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

func TestUpdatePodEphemeralContainerStatuses(t *testing.T) {
	st := store.New()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx"}},
			EphemeralContainers: []corev1.EphemeralContainer{
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "first", Image: "busybox:1.36"}},
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "second", Image: "alpine:3"}},
			},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}

	started := time.Unix(1700000000, 0).UTC()
	st.UpdatePodEphemeralContainerStatuses("default", "web", map[string]store.ContainerSyncState{
		"first": {Phase: corev1.PodRunning, StartedAt: started, ImageID: "sha256:first", Seen: true},
	})
	got, err := st.GetPod("default", "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Status.EphemeralContainerStatuses) != 2 {
		t.Fatalf("statuses = %+v", got.Status.EphemeralContainerStatuses)
	}
	first := got.Status.EphemeralContainerStatuses[0]
	if first.Name != "first" || first.State.Running == nil || first.ImageID != "sha256:first" {
		t.Fatalf("first status = %+v", first)
	}
	if !first.State.Running.StartedAt.Time.Equal(started) {
		t.Fatalf("startedAt = %v, want %v", first.State.Running.StartedAt.Time, started)
	}
	if first.Ready {
		t.Fatal("ephemeral container must not be ready")
	}
	second := got.Status.EphemeralContainerStatuses[1]
	if second.Name != "second" || second.State.Waiting == nil {
		t.Fatalf("second status = %+v", second)
	}

	finished := time.Unix(1700000100, 0).UTC()
	st.UpdatePodEphemeralContainerStatuses("default", "web", map[string]store.ContainerSyncState{
		"first": {Phase: corev1.PodFailed, StartedAt: started, ExitedAt: finished, ExitCode: 2, Seen: true},
	})
	got, _ = st.GetPod("default", "web")
	first = got.Status.EphemeralContainerStatuses[0]
	if first.State.Terminated == nil || first.State.Terminated.ExitCode != 2 {
		t.Fatalf("terminated status = %+v", first)
	}
	if !first.State.Terminated.FinishedAt.Time.Equal(finished) {
		t.Fatalf("finishedAt = %v, want %v", first.State.Terminated.FinishedAt.Time, finished)
	}

	// A listing that does not mention the container must not reset it.
	st.UpdatePodEphemeralContainerStatuses("default", "web", nil)
	got, _ = st.GetPod("default", "web")
	first = got.Status.EphemeralContainerStatuses[0]
	if first.State.Terminated == nil || first.State.Terminated.ExitCode != 2 {
		t.Fatalf("missing observation reset the state: %+v", first)
	}
}

func TestUpdatePodEphemeralContainerStatusesClearsWithoutSpec(t *testing.T) {
	st := store.New()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
		Status: corev1.PodStatus{EphemeralContainerStatuses: []corev1.ContainerStatus{{
			Name: "stale",
		}}},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	st.UpdatePodEphemeralContainerStatuses("default", "web", nil)
	got, _ := st.GetPod("default", "web")
	if len(got.Status.EphemeralContainerStatuses) != 0 {
		t.Fatalf("stale statuses = %+v", got.Status.EphemeralContainerStatuses)
	}
}

func TestSyncPodTemplateKeepsEphemeralContainers(t *testing.T) {
	st := store.New()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "web", Image: "nginx:1"}},
			EphemeralContainers: []corev1.EphemeralContainer{{
				EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
			}},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	template := pod.DeepCopy()
	template.Spec.Containers = []corev1.Container{{Name: "web", Image: "nginx:2"}}
	template.Spec.EphemeralContainers = nil
	if !st.SyncPodTemplate(template) {
		t.Fatal("SyncPodTemplate did not find the pod")
	}
	got, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Containers[0].Image != "nginx:2" {
		t.Fatalf("template image not applied: %+v", got.Spec.Containers[0])
	}
	if len(got.Spec.EphemeralContainers) != 1 || got.Spec.EphemeralContainers[0].Name != "debugger" {
		t.Fatalf("template sync removed ephemeral containers: %+v", got.Spec.EphemeralContainers)
	}
}

func TestPodGettersDefaultSecurityContext(t *testing.T) {
	s := store.New()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}}
	if _, err := s.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPod("default", "web")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.SecurityContext == nil {
		t.Fatal("GetPod returned a nil spec.securityContext")
	}
	for _, p := range append(s.Pods("default"), s.AllPods()...) {
		if p.Spec.SecurityContext == nil {
			t.Fatal("a pod list returned a nil spec.securityContext")
		}
	}
}
