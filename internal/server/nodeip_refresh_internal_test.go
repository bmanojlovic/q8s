package server

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestRefreshNodeIPReplacesBootFallback: q8s started before the host had an
// address, so the store and a hostNetwork pod carry 127.0.0.1. The next
// refresh rebinds hostIP and the hostNetwork podIP to the real address.
func TestRefreshNodeIPReplacesBootFallback(t *testing.T) {
	real := getInternalIP()
	if real == "127.0.0.1" {
		t.Skip("this host has no non-loopback IPv4 address")
	}
	st, srv := newReplicaTestServer(t)
	st.SetNode(nodeName(), "127.0.0.1")
	for _, pod := range []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "hn", Namespace: "default"}, Spec: corev1.PodSpec{HostNetwork: true, Containers: []corev1.Container{{Name: "c", Image: "demo-app:1"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "net", Namespace: "default"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "demo-app:1"}}}},
	} {
		if _, err := st.CreatePod(pod); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetPodIP("default", "hn", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodIP("default", "net", "10.89.0.5"); err != nil {
		t.Fatal(err)
	}

	srv.RefreshNodeIP()

	hn, _ := st.GetPod("default", "hn")
	if hn.Status.PodIP != real || hn.Status.HostIP != real {
		t.Fatalf("hostNetwork pod podIP/hostIP = %s/%s, want %s", hn.Status.PodIP, hn.Status.HostIP, real)
	}
	net, _ := st.GetPod("default", "net")
	if net.Status.PodIP != "10.89.0.5" || net.Status.HostIP != real {
		t.Fatalf("pod podIP/hostIP = %s/%s, want 10.89.0.5/%s", net.Status.PodIP, net.Status.HostIP, real)
	}
	if st.NodeIP() != real {
		t.Fatalf("store node IP = %s", st.NodeIP())
	}
}
