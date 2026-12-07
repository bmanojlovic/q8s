package server_test

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/server"
	"q8s/internal/store"
)

// markPodReady gives a stored test pod the status the sync loop would: Running
// with Ready=True, so it counts as a Service and Ingress backend.
func markPodReady(t *testing.T, st *store.Store, ns, name string) {
	t.Helper()
	setPodReady(t, st, ns, name, true)
}

// setPodReady gives a stored test pod a Running phase and a Ready condition
// with the requested value. Ready=False is a running pod whose container
// exited and is waiting to restart: it is not an endpoint.
func setPodReady(t *testing.T, st *store.Store, ns, name string, ready bool) {
	t.Helper()
	pod, err := st.GetPod(ns, name)
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	conditions := pod.Status.Conditions[:0]
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.PodReady {
			conditions = append(conditions, cond)
		}
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = append(conditions, corev1.PodCondition{Type: corev1.PodReady, Status: status})
	if _, err := st.UpdatePod(pod); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPod(ns, name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != corev1.PodRunning {
		t.Fatalf("store did not keep the Running phase: %+v", got.Status)
	}
	gotReady := false
	for _, cond := range got.Status.Conditions {
		if cond.Type == corev1.PodReady {
			gotReady = cond.Status == corev1.ConditionTrue
		}
	}
	if gotReady != ready {
		t.Fatalf("store did not keep Ready=%v: %+v", ready, got.Status)
	}
}

// markPodReadyAndRegenerate also does what the sync loop does when the set of
// servable pods in a namespace changes: rewrite that namespace's Traefik
// files.
func markPodReadyAndRegenerate(t *testing.T, srv *server.Server, st *store.Store, ns, name string) {
	t.Helper()
	markPodReady(t, st, ns, name)
	srv.RegenerateIngressConfigs(ns)
}

// markDeploymentPodsReady marks replicas <name>-0 ... <name>-(replicas-1) of a
// test Deployment ready and regenerates the namespace once.
func markDeploymentPodsReady(t *testing.T, st *store.Store, srv *server.Server, ns, name string, replicas int) {
	t.Helper()
	for i := 0; i < replicas; i++ {
		markPodReady(t, st, ns, fmt.Sprintf("%s-%d", name, i))
	}
	srv.RegenerateIngressConfigs(ns)
}
