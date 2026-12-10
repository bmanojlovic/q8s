package server_test

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func fieldSelectorListNames(t *testing.T, resp *http.Response) []string {
	t.Helper()
	m := decodeBody(t, resp)
	items, _ := m["items"].([]interface{})
	names := make([]string, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]interface{})
		meta, _ := item["metadata"].(map[string]interface{})
		name, _ := meta["name"].(string)
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func fieldSelectorStatusMessage(t *testing.T, resp *http.Response) string {
	t.Helper()
	m := decodeBody(t, resp)
	message, _ := m["message"].(string)
	return message
}

func TestPodFieldSelector(t *testing.T) {
	ts, st := newTestServer(t)
	pods := []struct {
		name  string
		phase corev1.PodPhase
		node  string
	}{
		{"pod-failed", corev1.PodFailed, "node-b"},
		{"pod-pending", corev1.PodPending, "node-a"},
		{"pod-running", corev1.PodRunning, "node-a"},
	}
	for _, p := range pods {
		body := podBody("default", p.name, "nginx:latest")
		body["spec"].(map[string]interface{})["nodeName"] = p.node
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		st.UpdatePodPhase("default", p.name, p.phase, "")
	}

	tests := []struct {
		name     string
		selector string
		want     []string
	}{
		{"phase equal", "status.phase=Running", []string{"pod-running"}},
		{"phase not equal", "status.phase!=Running", []string{"pod-failed", "pod-pending"}},
		{"node name", "spec.nodeName=node-a", []string{"pod-pending", "pod-running"}},
		{"name and phase", "metadata.name=pod-running,status.phase=Running", []string{"pod-running"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := get(t, ts.URL+"/api/v1/namespaces/default/pods?fieldSelector="+url.QueryEscape(tc.selector))
			assertStatus(t, resp, http.StatusOK)
			if got := fieldSelectorListNames(t, resp); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("fieldSelector %q returned %v, want %v", tc.selector, got, tc.want)
			}
		})
	}

	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods?fieldSelector="+url.QueryEscape("spec.foo=bar"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: spec.foo" {
		t.Fatalf("unsupported field message = %q", message)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods?fieldSelector="+url.QueryEscape("status.phase"))
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

func TestFieldSelectorUnsupportedForOtherKind(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/namespaces/default/configmaps?fieldSelector="+url.QueryEscape("status.phase=Running"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: status.phase" {
		t.Fatalf("unsupported field message = %q", message)
	}
}

func TestNodeFieldSelector(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/nodes?fieldSelector="+url.QueryEscape("spec.unschedulable=false"))
	assertStatus(t, resp, http.StatusOK)
	if got := fieldSelectorListNames(t, resp); len(got) != 1 {
		t.Fatalf("spec.unschedulable=false returned %v, want the node", got)
	}

	resp = get(t, ts.URL+"/api/v1/nodes?fieldSelector="+url.QueryEscape("spec.unschedulable=true"))
	assertStatus(t, resp, http.StatusOK)
	if got := fieldSelectorListNames(t, resp); len(got) != 0 {
		t.Fatalf("spec.unschedulable=true returned %v, want no node", got)
	}

	resp = get(t, ts.URL+"/api/v1/nodes?fieldSelector="+url.QueryEscape("spec.foo=bar"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: spec.foo" {
		t.Fatalf("unsupported field message = %q", message)
	}
}

func TestEventFieldSelector(t *testing.T) {
	ts, st := newTestServer(t)
	for _, name := range []string{"evented", "other"} {
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", name, "nginx:latest"))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		st.UpdatePodPhase("default", name, corev1.PodRunning, "")
	}

	// kubectl describe sends involvedObject.uid, which q8s ignores, plus the
	// name, namespace and kind that identify the events.
	selector := "involvedObject.name=evented,involvedObject.namespace=default," +
		"involvedObject.kind=Pod,involvedObject.uid=00000000-0000-0000-0000-000000000000"
	resp := get(t, ts.URL+"/api/v1/namespaces/default/events?fieldSelector="+url.QueryEscape(selector))
	assertStatus(t, resp, http.StatusOK)
	m := decodeBody(t, resp)
	items, _ := m["items"].([]interface{})
	if len(items) == 0 {
		t.Fatal("event selector returned no events")
	}
	for _, raw := range items {
		ev, _ := raw.(map[string]interface{})
		obj, _ := ev["involvedObject"].(map[string]interface{})
		if obj["name"] != "evented" {
			t.Fatalf("event selector returned an event for %v", obj["name"])
		}
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/events?fieldSelector="+url.QueryEscape("reason=Created,involvedObject.name=other"))
	assertStatus(t, resp, http.StatusOK)
	m = decodeBody(t, resp)
	items, _ = m["items"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("reason selector returned %d events, want 1", len(items))
	}
	if ev, _ := items[0].(map[string]interface{}); ev["reason"] != "Created" {
		t.Fatalf("reason selector returned reason %v", ev["reason"])
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/events?fieldSelector="+url.QueryEscape("involvedObject.foo=bar"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: involvedObject.foo" {
		t.Fatalf("unsupported event field message = %q", message)
	}
}

func TestCustomResourceFieldSelector(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))
	waitCustomCRDEstablished(t, ts, customCRD)
	for _, name := range []string{"alpha", "beta"} {
		resp := post(t, customResourceURL(ts, "default"), widgetBody(name, nil, map[string]interface{}{"replicas": float64(1)}, nil))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}

	resp := get(t, customResourceURL(ts, "default")+"?fieldSelector="+url.QueryEscape("metadata.name=beta"))
	assertStatus(t, resp, http.StatusOK)
	if got := fieldSelectorListNames(t, resp); len(got) != 1 || got[0] != "beta" {
		t.Fatalf("metadata.name selector returned %v", got)
	}

	resp = get(t, customResourceURL(ts, "default")+"?fieldSelector="+url.QueryEscape("spec.color=red"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: spec.color" {
		t.Fatalf("unsupported custom field message = %q", message)
	}

	events := startWatch(t, customResourceURL(ts, "default")+"?watch=true&resourceVersion=0&fieldSelector="+url.QueryEscape("metadata.name=beta"), "")
	ev := nextWatchEvent(t, events)
	if ev.Type != "ADDED" || watchObjectName(ev) != "beta" {
		t.Fatalf("filtered watch first event = %s %s", ev.Type, watchObjectName(ev))
	}

	resp = do(t, http.MethodPatch, customObjectURL(ts, "default", "beta"), map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"watched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	ev = nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" || watchObjectName(ev) != "beta" {
		t.Fatalf("filtered watch update = %s %s", ev.Type, watchObjectName(ev))
	}
	resp = do(t, http.MethodPatch, customObjectURL(ts, "default", "alpha"), map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"watched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	expectNoWatchEvent(t, events, 300*time.Millisecond)

	resp = get(t, customResourceURL(ts, "default")+"?watch=true&fieldSelector="+url.QueryEscape("spec.color=red"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: spec.color" {
		t.Fatalf("unsupported custom watch field message = %q", message)
	}

	resp = get(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions?fieldSelector="+url.QueryEscape("spec.scope=Namespaced"))
	assertStatus(t, resp, http.StatusBadRequest)
	if message := fieldSelectorStatusMessage(t, resp); message != "field label not supported: spec.scope" {
		t.Fatalf("unsupported CRD field message = %q", message)
	}
}
