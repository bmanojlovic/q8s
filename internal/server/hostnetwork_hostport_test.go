package server_test

import (
	"net/http"
	"strings"
	"testing"
)

func hostNetworkPodBody(name string, port map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": name, "namespace": "default"},
		"spec": map[string]interface{}{
			"hostNetwork": true,
			"containers": []interface{}{map[string]interface{}{
				"name": "c", "image": "nginx",
				"ports": []interface{}{port},
			}},
		},
	}
}

func TestHostNetworkHostPortDefaultsToContainerPort(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", hostNetworkPodBody("llm", map[string]interface{}{"containerPort": 8080}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/llm")
	m := decodeBody(t, resp)
	ports := m["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["ports"].([]interface{})
	if got := ports[0].(map[string]interface{})["hostPort"]; got != float64(8080) {
		t.Fatalf("hostPort = %v, want 8080", got)
	}

	dep := map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "cat", "namespace": "default"},
		"spec": map[string]interface{}{
			"replicas": 0,
			"selector": map[string]interface{}{"matchLabels": map[string]string{"app": "cat"}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]string{"app": "cat"}},
				"spec":     hostNetworkPodBody("x", map[string]interface{}{"containerPort": 8080})["spec"],
			},
		},
	}
	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", dep)
	assertStatus(t, resp, http.StatusCreated)
	m = decodeBody(t, resp)
	tmpl := m["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	ports = tmpl["containers"].([]interface{})[0].(map[string]interface{})["ports"].([]interface{})
	if got := ports[0].(map[string]interface{})["hostPort"]; got != float64(8080) {
		t.Fatalf("deployment template hostPort = %v, want 8080", got)
	}
}

func TestHostNetworkHostPortMustMatchContainerPort(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods",
		hostNetworkPodBody("bad", map[string]interface{}{"containerPort": 8080, "hostPort": 9090}))
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	m := decodeBody(t, resp)
	if msg, _ := m["message"].(string); !strings.Contains(msg, "must match `containerPort` when `hostNetwork` is true") {
		t.Fatalf("message = %q", msg)
	}
}
