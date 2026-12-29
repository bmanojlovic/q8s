package server_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"q8s/internal/store"
)

func TestPodCommandSecretReference422(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	secBody := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "demo-creds", "namespace": "default"},
		"stringData": map[string]interface{}{"TOKEN": "secret-value"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", secBody)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	container := func(command []interface{}, args []interface{}) map[string]interface{} {
		return map[string]interface{}{
			"name":    "demo-app",
			"image":   "example.com/demo:1",
			"command": command,
			"args":    args,
			"env": []interface{}{
				map[string]interface{}{
					"name": "TOKEN",
					"valueFrom": map[string]interface{}{
						"secretKeyRef": map[string]interface{}{"name": "demo-creds", "key": "TOKEN"},
					},
				},
			},
		}
	}

	t.Run("command0 secret", func(t *testing.T) {
		podB := podBody("default", "bad-command", "example.com/demo:1")
		podB["spec"].(map[string]interface{})["containers"] = []interface{}{
			container([]interface{}{"$(TOKEN)", "arg"}, nil),
		}
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podB)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		body := string(b)
		want := "spec.containers[0].command[0]: Unsupported value: the executable must not reference a Secret-derived variable on q8s"
		if !strings.Contains(body, want) {
			t.Fatalf("body %q does not contain %q", body, want)
		}
		if strings.Contains(body, "secret-value") {
			t.Fatalf("response leaked secret value: %s", body)
		}
		if _, err := st.GetPod("default", "bad-command"); err == nil {
			t.Fatal("invalid pod was stored")
		}
	})

	t.Run("command0 cannot be plain entrypoint", func(t *testing.T) {
		podB := podBody("default", "bad-entrypoint", "example.com/demo:1")
		podB["spec"].(map[string]interface{})["containers"] = []interface{}{
			container([]interface{}{"/bin/my tool", "$(TOKEN)"}, nil),
		}
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podB)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		body := string(b)
		if !strings.Contains(body, "spec.containers[0].command[0]: Unsupported value:") {
			t.Fatalf("body %q does not name command[0]", body)
		}
	})
}
