package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func createServiceBody(name, clusterIP string) map[string]interface{} {
	body := svcWithPortBody("default", name, "ClusterIP", 80, map[string]string{"app": "demo-app"})
	if clusterIP != "" {
		spec := body["spec"].(map[string]interface{})
		spec["clusterIP"] = clusterIP
	}
	return body
}

func TestServiceCreateAllocatesClusterIP(t *testing.T) {
	ts, st := newTestServer(t)
	if err := st.SetServiceCIDR("192.0.2.0/24"); err != nil {
		t.Fatalf("SetServiceCIDR: %v", err)
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", createServiceBody("demo-app", ""))
	assertStatus(t, resp, http.StatusCreated)
	var created corev1.Service
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		resp.Body.Close()
		t.Fatalf("decode created Service: %v", err)
	}
	resp.Body.Close()
	if created.Spec.ClusterIP != "192.0.2.2" {
		t.Fatalf("created clusterIP = %q, want 192.0.2.2", created.Spec.ClusterIP)
	}
	if len(created.Spec.ClusterIPs) != 1 || created.Spec.ClusterIPs[0] != "192.0.2.2" {
		t.Errorf("created clusterIPs = %v, want [192.0.2.2]", created.Spec.ClusterIPs)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/services/demo-app")
	assertStatus(t, resp, http.StatusOK)
	var fetched corev1.Service
	if err := json.NewDecoder(resp.Body).Decode(&fetched); err != nil {
		resp.Body.Close()
		t.Fatalf("decode fetched Service: %v", err)
	}
	resp.Body.Close()
	if fetched.Spec.ClusterIP != "192.0.2.2" {
		t.Errorf("fetched clusterIP = %q, want 192.0.2.2", fetched.Spec.ClusterIP)
	}
}

func TestServiceCreateClusterIPConflictsAre422(t *testing.T) {
	ts, st := newTestServer(t)
	if err := st.SetServiceCIDR("192.0.2.0/24"); err != nil {
		t.Fatalf("SetServiceCIDR: %v", err)
	}
	assertStatus(t, post(t, ts.URL+"/api/v1/namespaces/default/services", createServiceBody("demo-app", "")), http.StatusCreated)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", createServiceBody("taken", "192.0.2.2"))
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	status := decodeBody(t, resp)
	if got := status["reason"]; got != "Invalid" {
		t.Errorf("reason = %v, want Invalid", got)
	}
	message, _ := status["message"].(string)
	if !strings.Contains(message, "provided IP is already allocated") {
		t.Errorf("message = %q, want the allocation conflict", message)
	}

	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", createServiceBody("outside", "198.51.100.20"))
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	status = decodeBody(t, resp)
	message, _ = status["message"].(string)
	if !strings.Contains(message, "not in the valid range. The range of valid IPs is 192.0.2.0/24") {
		t.Errorf("message = %q, want the range error", message)
	}
}
