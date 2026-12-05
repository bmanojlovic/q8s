package server_test

import (
	"strings"
	"testing"
)

func TestCreateWithGenerateName(t *testing.T) {
	ts, _ := newTestServer(t)

	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"generateName": "gn-repro-", "namespace": "default"},
		"data":       map[string]interface{}{"key": "value"},
	}
	names := map[string]bool{}
	for i := 0; i < 2; i++ {
		resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", body)
		assertStatus(t, resp, 201)
		m := decodeBody(t, resp)
		meta, _ := m["metadata"].(map[string]interface{})
		name, _ := meta["name"].(string)
		if !strings.HasPrefix(name, "gn-repro-") || len(name) != len("gn-repro-")+5 {
			t.Fatalf("generated name = %q, want gn-repro- plus 5 characters", name)
		}
		names[name] = true
		resp = get(t, ts.URL+"/api/v1/namespaces/default/configmaps/"+name)
		assertStatus(t, resp, 200)
		resp.Body.Close()
	}
	if len(names) != 2 {
		t.Fatalf("two creates got the same name: %v", names)
	}

	// An explicit name wins over generateName.
	body["metadata"] = map[string]interface{}{"name": "fixed", "generateName": "gn-repro-", "namespace": "default"}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", body)
	assertStatus(t, resp, 201)
	m := decodeBody(t, resp)
	if got := m["metadata"].(map[string]interface{})["name"]; got != "fixed" {
		t.Fatalf("name = %v, want fixed", got)
	}
}
