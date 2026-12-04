package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestPodWatchCarriesNodeBinding(t *testing.T) {
	ts, st := newTestServer(t)

	resp := get(t, ts.URL+"/api/v1/nodes")
	assertStatus(t, resp, http.StatusOK)
	defer resp.Body.Close()
	var nodes corev1.NodeList
	if err := json.NewDecoder(resp.Body).Decode(&nodes); err != nil {
		t.Fatalf("decode nodes: %v", err)
	}
	if len(nodes.Items) != 1 {
		t.Fatalf("nodes = %d, want 1", len(nodes.Items))
	}
	node := nodes.Items[0]
	var nodeIP string
	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			nodeIP = address.Address
		}
	}
	if nodeIP == "" {
		t.Fatalf("node has no InternalIP: %+v", node.Status.Addresses)
	}

	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "watched", "example.com/demo-app:1"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if err := st.SetPodIP("default", "watched", "192.0.2.10"); err != nil {
		t.Fatalf("SetPodIP: %v", err)
	}

	events := startWatch(t, ts.URL+"/api/v1/namespaces/default/pods?resourceVersion=0&watch=true", "")
	ev := nextWatchEvent(t, events)
	if ev.Type != "ADDED" {
		t.Fatalf("first event = %q, want ADDED", ev.Type)
	}
	spec, _ := ev.Object["spec"].(map[string]interface{})
	if spec["nodeName"] != node.Name {
		t.Fatalf("watch spec.nodeName = %v, want %q", spec["nodeName"], node.Name)
	}
	status, _ := ev.Object["status"].(map[string]interface{})
	if status["hostIP"] != nodeIP {
		t.Fatalf("watch status.hostIP = %v, want %q", status["hostIP"], nodeIP)
	}
	hostIPs, _ := status["hostIPs"].([]interface{})
	if len(hostIPs) != 1 || hostIPs[0].(map[string]interface{})["ip"] != nodeIP {
		t.Fatalf("watch status.hostIPs = %v, want one entry %q", status["hostIPs"], nodeIP)
	}
}
