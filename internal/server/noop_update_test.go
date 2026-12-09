package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// noopAssertNoWatchEvent fails when the watch delivers an event. The wait is short
// because a store notification is synchronous with the write that caused it.
func noopAssertNoWatchEvent(t *testing.T, events <-chan watchTestEvent) {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("watch stream closed early")
		}
		t.Fatalf("unexpected watch event: %s %v", ev.Type, ev.Object["metadata"])
	case <-time.After(150 * time.Millisecond):
	}
}

func noopObjectRV(t *testing.T, obj map[string]interface{}) string {
	t.Helper()
	meta, _ := obj["metadata"].(map[string]interface{})
	rv, _ := meta["resourceVersion"].(string)
	if rv == "" {
		t.Fatalf("object has no resourceVersion: %v", obj)
	}
	return rv
}

func noopAssertResponseRV(t *testing.T, resp *http.Response, want string) map[string]interface{} {
	t.Helper()
	assertStatus(t, resp, http.StatusOK)
	obj := decodeBody(t, resp)
	if got := noopObjectRV(t, obj); got != want {
		t.Fatalf("resourceVersion = %q, want the stored %q", got, want)
	}
	return obj
}

func noopApplyBody(t *testing.T, obj map[string]interface{}) string {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestConfigMapAndSecretNoOpWrites(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "noop", "namespace": "default"},
		"data":       map[string]interface{}{"a": "1"},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	url := ts.URL + "/api/v1/namespaces/default/configmaps/noop"
	current := decodeBody(t, get(t, url))
	rv := noopObjectRV(t, current)

	events := startWatch(t, ts.URL+"/api/v1/namespaces/default/configmaps?watch=true&resourceVersion=0", "")
	// The replay carries the stored ConfigMap and the virtual
	// kube-root-ca.crt ConfigMap as ADDED events.
	var ev watchTestEvent
	for i := 0; i < 2; i++ {
		ev = nextWatchEvent(t, events)
		if ev.Type != "ADDED" {
			t.Fatalf("initial watch event %d = %q, want ADDED", i, ev.Type)
		}
	}

	resp = do(t, http.MethodPut, url, current)
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"data": map[string]interface{}{"a": "1"},
	})
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = applyPatch(t, url, noopApplyBody(t, current))
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"data": map[string]interface{}{"a": "2"},
	})
	assertStatus(t, resp, http.StatusOK)
	changed := decodeBody(t, resp)
	if noopObjectRV(t, changed) == rv {
		t.Fatal("real ConfigMap change kept resourceVersion")
	}
	if ev = nextWatchEvent(t, events); ev.Type != "MODIFIED" {
		t.Fatalf("real change event = %q, want MODIFIED", ev.Type)
	}

	// A Secret has no PUT handler; patch and apply go through the same store
	// update, and a real change must still produce exactly one event.
	resp = post(t, ts.URL+"/api/v1/namespaces/default/secrets", map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "noop-sec", "namespace": "default"},
		"data":       map[string]interface{}{"a": "MQ=="},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	secretURL := ts.URL + "/api/v1/namespaces/default/secrets/noop-sec"
	secret := decodeBody(t, get(t, secretURL))
	secretRV := noopObjectRV(t, secret)
	secretEvents := startWatch(t, ts.URL+"/api/v1/namespaces/default/secrets?watch=true&resourceVersion=0", "")
	ev = nextWatchEvent(t, secretEvents)
	if ev.Type != "ADDED" {
		t.Fatalf("first Secret event = %q, want ADDED", ev.Type)
	}

	resp = do(t, http.MethodPatch, secretURL, map[string]interface{}{
		"data": map[string]interface{}{"a": "MQ=="},
	})
	noopAssertResponseRV(t, resp, secretRV)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, secretEvents)

	resp = applyPatch(t, secretURL, noopApplyBody(t, secret))
	noopAssertResponseRV(t, resp, secretRV)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, secretEvents)

	resp = do(t, http.MethodPatch, secretURL, map[string]interface{}{
		"data": map[string]interface{}{"a": "Mg=="},
	})
	assertStatus(t, resp, http.StatusOK)
	if noopObjectRV(t, decodeBody(t, resp)) == secretRV {
		t.Fatal("real Secret change kept resourceVersion")
	}
	if ev = nextWatchEvent(t, secretEvents); ev.Type != "MODIFIED" {
		t.Fatalf("real Secret change event = %q, want MODIFIED", ev.Type)
	}
}

func TestServiceNoOpWrites(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svcBody("default", "noop-svc"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	url := ts.URL + "/api/v1/namespaces/default/services/noop-svc"
	current := decodeBody(t, get(t, url))
	rv := noopObjectRV(t, current)

	events := startWatch(t, ts.URL+"/api/v1/namespaces/default/services?watch=true&resourceVersion=0", "")
	if ev := nextWatchEvent(t, events); ev.Type != "ADDED" {
		t.Fatalf("first watch event = %q, want ADDED", ev.Type)
	}

	resp = do(t, http.MethodPut, url, current)
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{"spec": current["spec"]})
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = applyPatch(t, url, noopApplyBody(t, current))
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"spec": map[string]interface{}{
			"ports": []interface{}{
				map[string]interface{}{"port": 8080, "protocol": "TCP"},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	if noopObjectRV(t, decodeBody(t, resp)) == rv {
		t.Fatal("real Service change kept resourceVersion")
	}
	if ev := nextWatchEvent(t, events); ev.Type != "MODIFIED" {
		t.Fatalf("real Service change event = %q, want MODIFIED", ev.Type)
	}
}

func TestDeploymentNoOpWritesKeepGeneration(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "noop-dep", "demo-app:1"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	url := ts.URL + "/apis/apps/v1/namespaces/default/deployments/noop-dep"
	current := decodeBody(t, get(t, url))
	rv := noopObjectRV(t, current)
	generation, _ := current["metadata"].(map[string]interface{})["generation"].(float64)

	events := startWatch(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments?watch=true&resourceVersion=0", "")
	if ev := nextWatchEvent(t, events); ev.Type != "ADDED" {
		t.Fatalf("first watch event = %q, want ADDED", ev.Type)
	}

	resp = do(t, http.MethodPut, url, current)
	put := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := put["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("PUT changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{"spec": current["spec"]})
	patched := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := patched["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("patch changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	resp = applyPatch(t, url, noopApplyBody(t, current))
	applied := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := applied["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("apply changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "noop-dep", "image": "demo-app:2"},
					},
				},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	changed := decodeBody(t, resp)
	if noopObjectRV(t, changed) == rv {
		t.Fatal("real Deployment change kept resourceVersion")
	}
	if got := changed["metadata"].(map[string]interface{})["generation"]; got != generation+1 {
		t.Fatalf("generation after spec change = %v, want %v", got, generation+1)
	}
	if ev := nextWatchEvent(t, events); ev.Type != "MODIFIED" {
		t.Fatalf("real Deployment change event = %q, want MODIFIED", ev.Type)
	}
}

func TestCustomResourceNoOpWrites(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))

	resp := post(t, customResourceURL(ts, "default"), widgetBody("noop", nil, map[string]interface{}{"replicas": float64(1)}, map[string]interface{}{"state": "new"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	url := customObjectURL(ts, "default", "noop")
	current := decodeBody(t, get(t, url))
	rv := noopObjectRV(t, current)
	generation, _ := current["metadata"].(map[string]interface{})["generation"].(float64)

	events := startWatch(t, customResourceURL(ts, "default")+"?watch=true&resourceVersion=0", "")
	if ev := nextWatchEvent(t, events); ev.Type != "ADDED" {
		t.Fatalf("first watch event = %q, want ADDED", ev.Type)
	}

	resp = do(t, http.MethodPut, url, current)
	put := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := put["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("PUT changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	resp = do(t, http.MethodPatch, url, map[string]interface{}{"spec": current["spec"]})
	patched := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := patched["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("patch changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	resp = applyPatch(t, url, noopApplyBody(t, current))
	applied := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := applied["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("apply changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, events)

	// An identical status write is a no-op.
	statusEvents := startWatch(t, customResourceURL(ts, "default")+"?watch=true&resourceVersion=0", "")
	if ev := nextWatchEvent(t, statusEvents); ev.Type != "ADDED" {
		t.Fatalf("first status watch event = %q, want ADDED", ev.Type)
	}
	resp = do(t, http.MethodPut, url+"/status", current)
	statusPut := noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()
	if got := statusPut["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("status write changed generation to %v, want %v", got, generation)
	}
	noopAssertNoWatchEvent(t, statusEvents)

	// A real status change still bumps the resourceVersion and emits once.
	realStatus := decodeBody(t, get(t, url))
	realStatus["status"] = map[string]interface{}{"state": "ready"}
	resp = do(t, http.MethodPut, url+"/status", realStatus)
	assertStatus(t, resp, http.StatusOK)
	changed := decodeBody(t, resp)
	if noopObjectRV(t, changed) == rv {
		t.Fatal("real status change kept resourceVersion")
	}
	if got := changed["metadata"].(map[string]interface{})["generation"]; got != generation {
		t.Fatalf("real status change changed generation to %v, want %v", got, generation)
	}
	if ev := nextWatchEvent(t, statusEvents); ev.Type != "MODIFIED" {
		t.Fatalf("real status change event = %q, want MODIFIED", ev.Type)
	}

	// A real spec change bumps generation and resourceVersion once.
	specChange := decodeBody(t, get(t, url))
	specChange["spec"] = map[string]interface{}{"replicas": float64(2)}
	resp = do(t, http.MethodPut, url, specChange)
	assertStatus(t, resp, http.StatusOK)
	specChanged := decodeBody(t, resp)
	if got := specChanged["metadata"].(map[string]interface{})["generation"]; got != generation+1 {
		t.Fatalf("generation after spec change = %v, want %v", got, generation+1)
	}
	if ev := nextWatchEvent(t, events); ev.Type != "MODIFIED" {
		t.Fatalf("real spec change event = %q, want MODIFIED", ev.Type)
	}
}

// TestSecretPut: controllers update Secrets they own with PUT. An identical
// PUT keeps the resourceVersion, a changed one updates data, an omitted type
// stays Opaque and a type change is refused.
func TestSecretPut(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "tok", "namespace": "default"},
		"stringData": map[string]interface{}{"token": "a"},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	url := ts.URL + "/api/v1/namespaces/default/secrets/tok"
	current := decodeBody(t, get(t, url))
	rv := noopObjectRV(t, current)

	resp = do(t, http.MethodPut, url, current)
	noopAssertResponseRV(t, resp, rv)
	resp.Body.Close()

	delete(current, "type")
	current["data"] = map[string]interface{}{"token": "Yg=="}
	resp = do(t, http.MethodPut, url, current)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	if noopObjectRV(t, updated) == rv {
		t.Fatal("changed Secret kept its resourceVersion")
	}
	if data, _ := updated["data"].(map[string]interface{}); data["token"] != "Yg==" {
		t.Fatalf("data after PUT = %v", updated["data"])
	}
	if updated["type"] != "Opaque" {
		t.Fatalf("type after PUT without type = %v, want Opaque", updated["type"])
	}

	updated["type"] = "kubernetes.io/tls"
	resp = do(t, http.MethodPut, url, updated)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}
