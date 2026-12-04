package store_test

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func nodeBindingPod(ns, name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func TestPodNodeBindingFollowsPodIP(t *testing.T) {
	st := store.New()
	st.SetNode("node-1", "192.0.2.5")

	created, err := st.CreatePod(nodeBindingPod("default", "demo-app"))
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if created.Spec.NodeName != "node-1" {
		t.Fatalf("created nodeName = %q, want node-1", created.Spec.NodeName)
	}
	if created.Status.HostIP != "" {
		t.Fatalf("created hostIP = %q before a podIP, want empty", created.Status.HostIP)
	}

	if err := st.SetPodIP("default", "demo-app", "192.0.2.10"); err != nil {
		t.Fatalf("SetPodIP: %v", err)
	}
	got, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Status.HostIP != "192.0.2.5" {
		t.Fatalf("hostIP = %q, want 192.0.2.5", got.Status.HostIP)
	}
	if len(got.Status.HostIPs) != 1 || got.Status.HostIPs[0].IP != "192.0.2.5" {
		t.Fatalf("hostIPs = %+v, want one entry 192.0.2.5", got.Status.HostIPs)
	}
}

func TestUnschedulablePodHasNoNodeBinding(t *testing.T) {
	st := store.New()
	st.SetNode("node-1", "192.0.2.5")

	pod := nodeBindingPod("default", "demo-app")
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodIP("default", "demo-app", "192.0.2.10"); err != nil {
		t.Fatalf("SetPodIP: %v", err)
	}
	got, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	got.Status.Conditions = []corev1.PodCondition{{
		Type:    corev1.PodScheduled,
		Status:  corev1.ConditionFalse,
		Reason:  "Unschedulable",
		Message: "0/1 nodes are available: 1 Insufficient example.com/device.",
	}}
	if _, err := st.UpdatePod(got); err != nil {
		t.Fatalf("UpdatePod unschedulable: %v", err)
	}
	waiting, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod unschedulable: %v", err)
	}
	if waiting.Spec.NodeName != "" || waiting.Status.HostIP != "" || len(waiting.Status.HostIPs) != 0 {
		t.Fatalf("unschedulable pod kept a node binding: nodeName=%q hostIP=%q hostIPs=%+v",
			waiting.Spec.NodeName, waiting.Status.HostIP, waiting.Status.HostIPs)
	}

	waiting.Status.Conditions = nil
	if _, err := st.UpdatePod(waiting); err != nil {
		t.Fatalf("UpdatePod scheduled again: %v", err)
	}
	scheduled, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod scheduled again: %v", err)
	}
	if scheduled.Spec.NodeName != "node-1" || scheduled.Status.HostIP != "192.0.2.5" {
		t.Fatalf("cleared pod binding = nodeName %q hostIP %q, want node-1 / 192.0.2.5",
			scheduled.Spec.NodeName, scheduled.Status.HostIP)
	}
}

func TestPodNodeNameIsImmutable(t *testing.T) {
	st := store.New()
	st.SetNode("node-1", "192.0.2.5")
	if _, err := st.CreatePod(nodeBindingPod("default", "demo-app")); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	got, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	got.Spec.NodeName = "node-2"
	updated, err := st.UpdatePod(got)
	if err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	if updated.Spec.NodeName != "node-1" {
		t.Fatalf("UpdatePod changed nodeName to %q, want the stored node-1", updated.Spec.NodeName)
	}
}

func TestLoadedPodGetsNodeBinding(t *testing.T) {
	dir := t.TempDir()
	dataFile := filepath.Join(dir, "store.json")
	raw := `{"resourceVersion":3,"pods":[{
		"apiVersion":"v1","kind":"Pod",
		"metadata":{"name":"demo-app","namespace":"default","uid":"11111111-1111-1111-1111-111111111111","resourceVersion":"3","creationTimestamp":"2024-01-01T00:00:00Z"},
		"spec":{"containers":[{"name":"app","image":"example.com/demo-app:1"}]},
		"status":{"phase":"Running","podIP":"192.0.2.10","podIPs":[{"ip":"192.0.2.10"}]}
	}]}`
	if err := os.WriteFile(dataFile, []byte(raw), 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	st, err := store.Load(dataFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	st.SetNode("node-1", "192.0.2.5")
	got, err := st.GetPod("default", "demo-app")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Spec.NodeName != "node-1" {
		t.Fatalf("loaded pod nodeName = %q, want node-1", got.Spec.NodeName)
	}
	if got.Status.HostIP != "192.0.2.5" || len(got.Status.HostIPs) != 1 || got.Status.HostIPs[0].IP != "192.0.2.5" {
		t.Fatalf("loaded pod host binding = %q / %+v, want 192.0.2.5", got.Status.HostIP, got.Status.HostIPs)
	}
}
