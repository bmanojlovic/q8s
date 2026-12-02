package server_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	clusterPlural = "gadgets"
	clusterKind   = "Gadget"
	clusterCRD    = "gadgets.ha.k6s.io"
)

func clusterCRDBody() map[string]interface{} {
	body := customCRDBody(nil)
	body["metadata"].(map[string]interface{})["name"] = clusterCRD
	spec := body["spec"].(map[string]interface{})
	spec["scope"] = "Cluster"
	names := spec["names"].(map[string]interface{})
	names["plural"] = clusterPlural
	names["singular"] = "gadget"
	names["kind"] = clusterKind
	names["listKind"] = "GadgetList"
	return body
}

func clusterGadgetBody(name, namespace string, spec, status map[string]interface{}) map[string]interface{} {
	metadata := map[string]interface{}{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	obj := map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       clusterKind,
		"metadata":   metadata,
	}
	if spec != nil {
		obj["spec"] = spec
	}
	if status != nil {
		obj["status"] = status
	}
	return obj
}

func clusterResourceURL(tsURL string) string {
	return tsURL + "/apis/" + customGroup + "/" + customVersion + "/" + clusterPlural
}

func clusterObjectURL(tsURL, name string) string {
	return clusterResourceURL(tsURL) + "/" + name
}

func TestClusterScopedCustomResourceCRUD(t *testing.T) {
	dataDir := t.TempDir()
	ts, _ := newCustomTestServer(t, dataDir)
	createCustomCRD(t, ts, clusterCRDBody())
	waitCustomCRDEstablished(t, ts, clusterCRD)

	// Discovery advertises the resource and its status subresource as
	// cluster-scoped.
	resp := get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion)
	resources := decodeBody(t, resp)
	foundGadget, foundStatus := false, false
	for _, raw := range resources["resources"].([]interface{}) {
		entry, _ := raw.(map[string]interface{})
		switch entry["name"] {
		case clusterPlural:
			foundGadget = true
			if entry["namespaced"] != false || entry["kind"] != clusterKind {
				t.Fatalf("gadget discovery = %v", entry)
			}
		case clusterPlural + "/status":
			foundStatus = true
			if entry["namespaced"] != false {
				t.Fatalf("gadget status discovery = %v", entry)
			}
		}
	}
	if !foundGadget || !foundStatus {
		t.Fatalf("discovery resources = %v", resources["resources"])
	}

	// A non-empty metadata.namespace on a cluster-scoped object is cleared.
	resp = post(t, clusterResourceURL(ts.URL), clusterGadgetBody("demo", "default",
		map[string]interface{}{"size": float64(1)}, map[string]interface{}{"state": "new"}))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	meta := created["metadata"].(map[string]interface{})
	if _, ok := meta["namespace"]; ok {
		t.Fatalf("cluster-scoped object kept metadata.namespace: %v", meta)
	}
	if meta["uid"] == nil || meta["resourceVersion"] == nil || meta["generation"] != float64(1) {
		t.Fatalf("server metadata missing: %v", meta)
	}
	rv1 := meta["resourceVersion"].(string)
	url := clusterObjectURL(ts.URL, "demo")

	// The storage layout uses _cluster, not a namespace directory.
	if _, err := os.Stat(filepath.Join(dataDir, "crs", "objects", customGroup, clusterPlural, "_cluster", "demo.json")); err != nil {
		t.Fatalf("cluster object file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "crs", "objects", customGroup, clusterPlural, "default")); !os.IsNotExist(err) {
		t.Fatalf("cluster object was stored in a namespace directory: %v", err)
	}

	// Get and list work without a namespace.
	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	fetched := decodeBody(t, resp)
	if _, ok := fetched["metadata"].(map[string]interface{})["namespace"]; ok {
		t.Fatalf("GET kept metadata.namespace: %v", fetched["metadata"])
	}
	resp = get(t, clusterResourceURL(ts.URL))
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	items := list["items"].([]interface{})
	if len(items) != 1 || items[0].(map[string]interface{})["metadata"].(map[string]interface{})["name"] != "demo" {
		t.Fatalf("cluster list = %v", items)
	}

	// A namespaced path for the cluster-scoped resource does not exist.
	resp = get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion+"/namespaces/default/"+clusterPlural)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
	resp = get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion+"/namespaces/default/"+clusterPlural+"/demo")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
	resp = post(t, ts.URL+"/apis/"+customGroup+"/"+customVersion+"/namespaces/default/"+clusterPlural,
		clusterGadgetBody("namespaced", "", nil, nil))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Watch the cluster collection: the current state is replayed as ADDED,
	// later writes arrive as MODIFIED, and DELETE ends it.
	events := startWatch(t, clusterResourceURL(ts.URL)+"?watch=true&resourceVersion=0", "")
	ev := nextWatchEvent(t, events)
	if ev.Type != "ADDED" || ev.Object["kind"] != clusterKind {
		t.Fatalf("watch replay = %+v", ev)
	}
	if _, ok := ev.Object["metadata"].(map[string]interface{})["namespace"]; ok {
		t.Fatalf("watch replay kept metadata.namespace: %v", ev.Object["metadata"])
	}

	// A spec update increments generation and carries no namespace.
	update := clusterGadgetBody("demo", "", map[string]interface{}{"size": float64(2)}, nil)
	update["metadata"].(map[string]interface{})["resourceVersion"] = rv1
	resp = do(t, http.MethodPut, url, update)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	if updated["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("generation after spec change = %v", updated["metadata"].(map[string]interface{})["generation"])
	}
	ev = nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" || ev.Object["spec"].(map[string]interface{})["size"] != float64(2) {
		t.Fatalf("watch MODIFIED event = %+v", ev)
	}

	// Merge patch works on the cluster path.
	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	if patched["metadata"].(map[string]interface{})["labels"].(map[string]interface{})["patched"] != "yes" {
		t.Fatalf("merge patch = %v", patched["metadata"])
	}
	ev = nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" {
		t.Fatalf("watch after patch = %+v", ev)
	}

	// Status updates only change status and keep the generation.
	statusBody := patched
	statusBody["status"] = map[string]interface{}{"state": "ready"}
	statusBody["spec"] = map[string]interface{}{"size": float64(99)}
	resp = do(t, http.MethodPut, url+"/status", statusBody)
	assertStatus(t, resp, http.StatusOK)
	statusUpdated := decodeBody(t, resp)
	if statusUpdated["spec"].(map[string]interface{})["size"] != float64(2) {
		t.Fatalf("status update changed spec: %v", statusUpdated["spec"])
	}
	if statusUpdated["status"].(map[string]interface{})["state"] != "ready" {
		t.Fatalf("status update did not change status: %v", statusUpdated["status"])
	}
	if statusUpdated["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("status update changed generation")
	}
	ev = nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" {
		t.Fatalf("watch after status = %+v", ev)
	}

	// Delete works on the cluster path.
	resp = do(t, http.MethodDelete, url, nil)
	assertStatus(t, resp, http.StatusOK)
	deleted := decodeBody(t, resp)
	if deleted["metadata"].(map[string]interface{})["name"] != "demo" {
		t.Fatalf("deleted object = %v", deleted)
	}
	ev = nextWatchEvent(t, events)
	if ev.Type != "DELETED" {
		t.Fatalf("watch after delete = %+v", ev)
	}
	resp = get(t, url)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}

func TestClusterScopedCustomResourceServerSideApply(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, clusterCRDBody())
	url := clusterObjectURL(ts.URL, "applied")

	apply := func(size int) *http.Response {
		// A namespace in the applied document is cleared, as on create.
		body := "apiVersion: ha.k6s.io/v1alpha1\nkind: Gadget\nmetadata:\n  name: applied\n  namespace: default\nspec:\n  size: " + strconv.Itoa(size) + "\n"
		req, err := http.NewRequest(http.MethodPatch, url, strings.NewReader(body))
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

	resp := apply(2)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	if _, ok := created["metadata"].(map[string]interface{})["namespace"]; ok {
		t.Fatalf("apply kept metadata.namespace: %v", created["metadata"])
	}
	resp = apply(3)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	obj := decodeBody(t, resp)
	if obj["spec"].(map[string]interface{})["size"] != float64(3) {
		t.Fatalf("apply spec = %v", obj["spec"])
	}
	if _, ok := obj["metadata"].(map[string]interface{})["namespace"]; ok {
		t.Fatalf("apply patch added metadata.namespace: %v", obj["metadata"])
	}
}

func TestClusterScopedCustomResourcePersistence(t *testing.T) {
	dataDir := t.TempDir()
	ts, _ := newCustomTestServer(t, dataDir)
	createCustomCRD(t, ts, clusterCRDBody())
	resp := post(t, clusterResourceURL(ts.URL), clusterGadgetBody("persisted", "default",
		map[string]interface{}{"size": float64(1)}, nil))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	rv := created["metadata"].(map[string]interface{})["resourceVersion"].(string)
	created["spec"] = map[string]interface{}{"size": float64(2)}
	created["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = do(t, http.MethodPut, clusterObjectURL(ts.URL, "persisted"), created)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	ts.Close()

	ts2, _ := newCustomTestServer(t, dataDir)
	resp = get(t, clusterObjectURL(ts2.URL, "persisted"))
	assertStatus(t, resp, http.StatusOK)
	loaded := decodeBody(t, resp)
	if loaded["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("generation did not survive restart: %v", loaded["metadata"])
	}
	if _, ok := loaded["metadata"].(map[string]interface{})["namespace"]; ok {
		t.Fatalf("restart added metadata.namespace: %v", loaded["metadata"])
	}
	resp = get(t, clusterResourceURL(ts2.URL))
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	if len(list["items"].([]interface{})) != 1 {
		t.Fatalf("cluster list after restart = %v", list["items"])
	}
}

func TestClusterScopedCRDScopeIsImmutable(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, clusterCRDBody())
	crdURL := ts.URL + "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/" + clusterCRD
	resp := get(t, crdURL)
	assertStatus(t, resp, http.StatusOK)
	existing := decodeBody(t, resp)
	rv := existing["metadata"].(map[string]interface{})["resourceVersion"].(string)

	existing["spec"].(map[string]interface{})["scope"] = "Namespaced"
	existing["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = do(t, http.MethodPut, crdURL, existing)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	status := decodeBody(t, resp)
	message, _ := status["message"].(string)
	if !strings.Contains(message, "spec.scope") || !strings.Contains(message, "field is immutable") {
		t.Fatalf("scope change message = %q", message)
	}

	// The rejected update left the CRD cluster-scoped.
	resp = get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion)
	resources := decodeBody(t, resp)
	for _, raw := range resources["resources"].([]interface{}) {
		entry, _ := raw.(map[string]interface{})
		if entry["name"] == clusterPlural && entry["namespaced"] != false {
			t.Fatalf("scope changed after rejected update: %v", entry)
		}
	}
}

func TestClusterScopedCustomResourcesSurviveNamespaceDelete(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, clusterCRDBody())
	resp := post(t, clusterResourceURL(ts.URL), clusterGadgetBody("survivor", "", nil, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/api/v1/namespaces", nsBody("demo"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/demo", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, clusterObjectURL(ts.URL, "survivor"))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func TestNamespacedCustomResourceRejectsClusterPath(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))
	resp := post(t, customResourceURL(ts, "default"), widgetBody("demo", nil, nil, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// The collection path stays the all-namespaces list and watch.
	resp = get(t, customResourceURL(ts, ""))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	// A named object has no cluster path.
	resp = get(t, customObjectURL(ts, "", "demo"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}
