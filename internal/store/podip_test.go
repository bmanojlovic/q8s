package store_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func TestUpdatePodIP(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.UpdatePodIP("default", "app", "10.89.0.4")
	got, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.PodIP != "10.89.0.4" || len(got.Status.PodIPs) != 1 || got.Status.PodIPs[0].IP != "10.89.0.4" {
		t.Fatalf("pod IP = %q / %+v, want 10.89.0.4", got.Status.PodIP, got.Status.PodIPs)
	}
	if got.ResourceVersion == pod.ResourceVersion {
		t.Fatal("setting the pod IP did not advance resourceVersion")
	}
	rv := got.ResourceVersion
	st.UpdatePodIP("default", "app", "10.89.0.4")
	got, _ = st.GetPod("default", "app")
	if got.ResourceVersion != rv {
		t.Fatalf("unchanged pod IP advanced resourceVersion from %s to %s", rv, got.ResourceVersion)
	}
	st.UpdatePodIP("default", "app", "")
	got, _ = st.GetPod("default", "app")
	if got.Status.PodIP != "10.89.0.4" {
		t.Fatalf("empty observation cleared pod IP: %q", got.Status.PodIP)
	}
}
