package server_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"q8s/internal/store"
)

func daemonSetBody(ns, name, image string, nodeSelector map[string]string) map[string]interface{} {
	podSpec := map[string]interface{}{
		"containers": []interface{}{
			map[string]interface{}{"name": "main", "image": image},
		},
	}
	if nodeSelector != nil {
		spec := make(map[string]interface{}, len(nodeSelector))
		for k, v := range nodeSelector {
			spec[k] = v
		}
		podSpec["nodeSelector"] = spec
	}
	return map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"app": name},
			},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec":     podSpec,
			},
		},
	}
}

func daemonSetURL(ts *httptest.Server, ns, name string) string {
	u := ts.URL + "/apis/apps/v1/namespaces/" + ns + "/daemonsets"
	if name != "" {
		u += "/" + name
	}
	return u
}

func nodeURL(t *testing.T) string {
	t.Helper()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return "/api/v1/nodes/" + hostname
}

func patchNodeLabels(t *testing.T, ts *httptest.Server, labels map[string]interface{}) *http.Response {
	t.Helper()
	return do(t, http.MethodPatch, ts.URL+nodeURL(t), map[string]interface{}{
		"metadata": map[string]interface{}{"labels": labels},
	})
}

func daemonSetTableRow(t *testing.T, ts *httptest.Server, ns, name string) ([]string, []interface{}) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, daemonSetURL(ts, ns, name), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json;as=Table;g=meta.k8s.io;v=v1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	m := decodeBody(t, resp)
	rows, _ := m["rows"].([]interface{})
	if len(rows) != 1 {
		t.Fatalf("table rows = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]interface{})
	cells, _ := row["cells"].([]interface{})
	return tableColumnNames(t, m), cells
}

func TestDaemonSetFollowsNodeSelector(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "prep", "nginx:latest",
		map[string]string{"example.com/prep": "true"}))
	assertStatus(t, resp, http.StatusCreated)
	body := decodeBody(t, resp)
	assertKind(t, body, "DaemonSet")
	meta, _ := body["metadata"].(map[string]interface{})
	if annotations, ok := meta["annotations"].(map[string]interface{}); ok {
		if _, leaked := annotations["q8s.io/daemonset"]; leaked {
			t.Fatalf("internal daemonset annotation leaked to the client: %v", annotations)
		}
	}

	// DESIRED 0: the node does not carry the label yet.
	cols, cells := daemonSetTableRow(t, ts, "default", "prep")
	for _, want := range []string{"Name", "Desired", "Current", "Ready", "Up-to-date", "Available", "Node Selector", "Age"} {
		found := false
		for _, col := range cols {
			if col == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("table columns %v missing %q", cols, want)
		}
	}
	if cells[1] != float64(0) {
		t.Fatalf("DESIRED = %v, want 0", cells[1])
	}
	if got := cells[6]; got != "example.com/prep=true" {
		t.Fatalf("NODE SELECTOR = %v, want example.com/prep=true", got)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/prep-0")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Label the node: the pod appears.
	resp = patchNodeLabels(t, ts, map[string]interface{}{"example.com/prep": "true"})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/prep-0")
	assertStatus(t, resp, http.StatusOK)
	pod := decodeBody(t, resp)
	ownerRefs, _ := nested(pod, "metadata")["ownerReferences"].([]interface{})
	if len(ownerRefs) != 1 {
		t.Fatalf("pod ownerReferences = %v, want one", ownerRefs)
	}
	owner, _ := ownerRefs[0].(map[string]interface{})
	if owner["kind"] != "DaemonSet" || owner["name"] != "prep" {
		t.Fatalf("served pod owner = %v, want DaemonSet prep", owner)
	}

	resp = get(t, daemonSetURL(ts, "default", "prep"))
	assertStatus(t, resp, http.StatusOK)
	ds := decodeBody(t, resp)
	if got := nested(ds, "status")["desiredNumberScheduled"]; got != float64(1) {
		t.Fatalf("desiredNumberScheduled = %v, want 1", got)
	}

	// Remove the label: the pod goes away again.
	resp = patchNodeLabels(t, ts, map[string]interface{}{"example.com/prep": nil})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/prep-0")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = get(t, daemonSetURL(ts, "default", "prep"))
	assertStatus(t, resp, http.StatusOK)
	ds = decodeBody(t, resp)
	if got := nested(ds, "status")["desiredNumberScheduled"]; got != float64(0) {
		t.Fatalf("desiredNumberScheduled after unlabel = %v, want 0", got)
	}
}

func TestDaemonSetWithoutNodeSelectorCreatesPod(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "always", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/always-0")
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	_, cells := daemonSetTableRow(t, ts, "default", "always")
	if cells[1] != float64(1) {
		t.Fatalf("DESIRED = %v, want 1", cells[1])
	}
	if got := cells[6]; got != "<none>" {
		t.Fatalf("NODE SELECTOR = %v, want <none>", got)
	}
}

func TestDaemonSetTemplateChangeReplacesPod(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "roll", "nginx:1.0", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	image := func() string {
		t.Helper()
		resp := get(t, ts.URL+"/api/v1/namespaces/default/pods/roll-0")
		assertStatus(t, resp, http.StatusOK)
		pod := decodeBody(t, resp)
		containers, _ := nested(pod, "spec")["containers"].([]interface{})
		if len(containers) != 1 {
			t.Fatalf("pod containers = %v", containers)
		}
		c, _ := containers[0].(map[string]interface{})
		return c["image"].(string)
	}
	if got := image(); got != "nginx:1.0" {
		t.Fatalf("pod image = %q, want nginx:1.0", got)
	}

	resp = strategicPatch(t, daemonSetURL(ts, "default", "roll"), map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "main", "image": "nginx:2.0"},
					},
				},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	if got := image(); got != "nginx:2.0" {
		t.Fatalf("pod image after template change = %q, want nginx:2.0", got)
	}
}

func TestDaemonSetDeleteRemovesPodAndHidesFromDeployments(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "only", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// The Deployment API must behave as if the DaemonSet did not exist.
	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments")
	assertStatus(t, resp, http.StatusOK)
	if items := decodeBody(t, resp)["items"].([]interface{}); len(items) != 0 {
		t.Fatalf("deployments list shows %d DaemonSets", len(items))
	}
	resp = get(t, ts.URL+"/apis/apps/v1/deployments")
	assertStatus(t, resp, http.StatusOK)
	if items := decodeBody(t, resp)["items"].([]interface{}); len(items) != 0 {
		t.Fatalf("cluster deployments list shows %d DaemonSets", len(items))
	}
	for _, resp := range []*http.Response{
		get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/only"),
		get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/only/scale"),
		do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/only",
			map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"x": "y"}}}),
		do(t, http.MethodDelete, ts.URL+"/apis/apps/v1/namespaces/default/deployments/only", nil),
	} {
		assertStatus(t, resp, http.StatusNotFound)
		resp.Body.Close()
	}

	if _, err := st.GetPod("default", "only-0"); err != nil {
		t.Fatalf("pod missing before the DaemonSet delete: %v", err)
	}

	resp = do(t, http.MethodDelete, daemonSetURL(ts, "default", "only"), nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/only-0")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
	resp = get(t, daemonSetURL(ts, "default", "only"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}

func TestDaemonSetDeploymentNameClash(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "clash", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "clash", "nginx:latest"))
	assertStatus(t, resp, http.StatusConflict)
	body := decodeBody(t, resp)
	if msg, _ := body["message"].(string); !strings.Contains(msg, "DaemonSet") {
		t.Fatalf("clash message = %q, want it to name the DaemonSet", msg)
	}

	resp = do(t, http.MethodDelete, daemonSetURL(ts, "default", "clash"), nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "clash", "nginx:latest"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "clash", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusConflict)
	body = decodeBody(t, resp)
	if msg, _ := body["message"].(string); !strings.Contains(msg, "Deployment") {
		t.Fatalf("clash message = %q, want it to name the Deployment", msg)
	}
}

func TestDaemonSetStatusSubresource(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "status", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	generation := created["metadata"].(map[string]interface{})["generation"]

	resp = get(t, daemonSetURL(ts, "default", "status")+"/status")
	assertStatus(t, resp, http.StatusOK)
	ds := decodeBody(t, resp)
	assertKind(t, ds, "DaemonSet")
	status := ds["status"].(map[string]interface{})
	if status["desiredNumberScheduled"] != float64(1) || status["currentNumberScheduled"] != float64(1) {
		t.Fatalf("status = %v, want desired and current 1", status)
	}
	if status["numberMisscheduled"] != float64(0) {
		t.Fatalf("numberMisscheduled = %v, want 0", status["numberMisscheduled"])
	}
	if status["observedGeneration"] != generation {
		t.Fatalf("observedGeneration = %v, want %v", status["observedGeneration"], generation)
	}

	resp = do(t, http.MethodPut, daemonSetURL(ts, "default", "status")+"/status",
		daemonSetBody("default", "status", "nginx:latest", nil))
	assertStatus(t, resp, http.StatusMethodNotAllowed)
	resp.Body.Close()
}

func TestDaemonSetStartupReconcileHonoursStoredNodeLabels(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "startup", "nginx:latest",
		map[string]string{"example.com/prep": "true"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	if _, err := st.GetPod("default", "startup-0"); err == nil {
		t.Fatal("pod exists before the node label did")
	}

	// The label is written into the store while q8s is not serving: only the
	// startup reconcile can see it.
	if err := st.SetNodeMetadata(map[string]string{"example.com/prep": "true"}, nil); err != nil {
		t.Fatal(err)
	}
	srv.ReconcileQuadlets()

	if _, err := st.GetPod("default", "startup-0"); err != nil {
		t.Fatalf("startup reconcile did not create the pod: %v", err)
	}
	dep, err := st.GetDeployment("default", "startup")
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("stored replicas after reconcile = %v, want 1", dep.Spec.Replicas)
	}

	// And the reverse: the label disappears while q8s is down.
	if err := st.SetNodeMetadata(nil, nil); err != nil {
		t.Fatal(err)
	}
	srv.ReconcileQuadlets()

	if _, err := st.GetPod("default", "startup-0"); err == nil {
		t.Fatal("startup reconcile left the pod after the label was removed")
	}
	dep, err = st.GetDeployment("default", "startup")
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("stored replicas after unlabel reconcile = %v, want 0", dep.Spec.Replicas)
	}
}

func TestDaemonSetWatch(t *testing.T) {
	ts, st := newTestServer(t)

	events := startWatch(t, ts.URL+"/apis/apps/v1/namespaces/default/daemonsets?watch=true", "")
	time.Sleep(150 * time.Millisecond)

	resp := post(t, daemonSetURL(ts, "default", ""), daemonSetBody("default", "watched", "nginx:1.0", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	added := nextWatchEvent(t, events)
	if added.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", added.Type)
	}
	if got := added.Object["kind"]; got != "DaemonSet" {
		t.Fatalf("ADDED kind = %v, want DaemonSet", got)
	}

	resp = strategicPatch(t, daemonSetURL(ts, "default", "watched"), map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "main", "image": "nginx:2.0"},
					},
				},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	modified := nextWatchEvent(t, events)
	if modified.Type != "MODIFIED" {
		t.Fatalf("second event type = %q, want MODIFIED", modified.Type)
	}

	resp = do(t, http.MethodDelete, daemonSetURL(ts, "default", "watched"), nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	deleted := nextWatchEvent(t, events)
	if deleted.Type != "DELETED" {
		t.Fatalf("third event type = %q, want DELETED", deleted.Type)
	}
	if _, err := st.GetDeployment("default", "watched"); err == nil {
		t.Fatal("DaemonSet still stored after delete")
	}
}

func applyDaemonSet(t *testing.T, ts *httptest.Server, yaml string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPatch, daemonSetURL(ts, "default", "applied"), strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/apply-patch+yaml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestDaemonSetServerSideApply(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	manifest := func(image string) string {
		return `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: applied
  namespace: default
spec:
  selector:
    matchLabels:
      app: applied
  template:
    metadata:
      labels:
        app: applied
    spec:
      containers:
      - name: main
        image: ` + image + `
`
	}

	resp := applyDaemonSet(t, ts, manifest("nginx:1.0"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = applyDaemonSet(t, ts, manifest("nginx:2.0"))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	dep, err := st.GetDeployment("default", "applied")
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "nginx:2.0" {
		t.Fatalf("applied image = %q, want nginx:2.0", got)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("applied replicas = %v, want 1", dep.Spec.Replicas)
	}
}
