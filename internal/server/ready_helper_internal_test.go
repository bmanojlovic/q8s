package server

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/store"
)

// markPodReady gives a stored test pod the status the sync loop would: Running
// with Ready=True, so it counts as a Service and Ingress backend.
func markPodReady(t *testing.T, st *store.Store, ns, name string) {
	t.Helper()
	pod, err := st.GetPod(ns, name)
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	if _, err := st.UpdatePod(pod); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetPod(ns, name)
	ready := false
	for _, c := range got.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if got.Status.Phase != corev1.PodRunning || !ready {
		t.Fatalf("store did not keep the ready status: %+v", got.Status)
	}
}
