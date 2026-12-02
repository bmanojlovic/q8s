package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"q8s/internal/server"
	"q8s/internal/store"
)

const (
	customGroup   = "ha.k6s.io"
	customVersion = "v1alpha1"
	customPlural  = "widgets"
	customKind    = "Widget"
	customCRD     = "widgets.ha.k6s.io"
)

func newCustomTestServer(t *testing.T, dataDir string) (*httptest.Server, *store.Store) {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	st := store.New()
	srv, err := server.New(server.Config{
		Store:   st,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
		DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

func customCRDBody(columns []interface{}) map[string]interface{} {
	version := map[string]interface{}{
		"name":    customVersion,
		"served":  true,
		"storage": true,
		"schema": map[string]interface{}{
			"openAPIV3Schema": map[string]interface{}{
				"type":                                 "object",
				"x-kubernetes-preserve-unknown-fields": true,
			},
		},
	}
	if columns != nil {
		version["additionalPrinterColumns"] = columns
	}
	version["subresources"] = map[string]interface{}{"status": map[string]interface{}{}}
	return map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": customCRD},
		"spec": map[string]interface{}{
			"group": customGroup,
			"scope": "Namespaced",
			"names": map[string]interface{}{
				"plural":     customPlural,
				"singular":   "widget",
				"kind":       customKind,
				"listKind":   "WidgetList",
				"shortNames": []interface{}{"wdg"},
				"categories": []interface{}{"all"},
			},
			"versions": []interface{}{version},
		},
	}
}

func widgetBody(name string, labels map[string]interface{}, spec, status map[string]interface{}) map[string]interface{} {
	metadata := map[string]interface{}{"name": name, "namespace": "default"}
	if labels != nil {
		metadata["labels"] = labels
	}
	obj := map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       customKind,
		"metadata":   metadata,
		"spec":       spec,
	}
	if status != nil {
		obj["status"] = status
	}
	return obj
}

func createCustomCRD(t *testing.T, ts *httptest.Server, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	resp := post(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	return created
}

func customResourceURL(ts *httptest.Server, ns string) string {
	if ns == "" {
		return ts.URL + "/apis/" + customGroup + "/" + customVersion + "/" + customPlural
	}
	return ts.URL + "/apis/" + customGroup + "/" + customVersion + "/namespaces/" + ns + "/" + customPlural
}

func customObjectURL(ts *httptest.Server, ns, name string) string {
	return customResourceURL(ts, ns) + "/" + name
}

func waitCustomCRDEstablished(t *testing.T, ts *httptest.Server, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp := get(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+name)
		assertStatus(t, resp, http.StatusOK)
		obj := decodeBody(t, resp)
		status, _ := obj["status"].(map[string]interface{})
		conditions, _ := status["conditions"].([]interface{})
		for _, condition := range conditions {
			entry, _ := condition.(map[string]interface{})
			if entry["type"] == "Established" && entry["status"] == "True" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("CRD %s never became Established: %v", name, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCustomResourceCRUD(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))
	waitCustomCRDEstablished(t, ts, customCRD)

	// CRD status carries the names clients wait for.
	resp := get(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+customCRD)
	crd := decodeBody(t, resp)
	accepted, _ := crd["status"].(map[string]interface{})["acceptedNames"].(map[string]interface{})
	if accepted["plural"] != customPlural || accepted["kind"] != customKind {
		t.Fatalf("acceptedNames = %v", accepted)
	}

	// Discovery advertises the group and both resource and status subresource.
	resp = get(t, ts.URL+"/apis")
	apis := decodeBody(t, resp)
	foundGroup := false
	for _, raw := range apis["groups"].([]interface{}) {
		group, _ := raw.(map[string]interface{})
		if group["name"] == customGroup {
			foundGroup = true
		}
	}
	if !foundGroup {
		t.Fatalf("/apis does not list %s: %v", customGroup, apis["groups"])
	}
	resp = get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion)
	resources := decodeBody(t, resp)
	foundWidget, foundStatus := false, false
	for _, raw := range resources["resources"].([]interface{}) {
		entry, _ := raw.(map[string]interface{})
		switch entry["name"] {
		case customPlural:
			foundWidget = true
			if entry["kind"] != customKind || entry["singularName"] != "widget" || entry["namespaced"] != true {
				t.Fatalf("widget discovery = %v", entry)
			}
			if shorts, _ := entry["shortNames"].([]interface{}); len(shorts) != 1 || shorts[0] != "wdg" {
				t.Fatalf("shortNames = %v", entry["shortNames"])
			}
		case customPlural + "/status":
			foundStatus = true
		}
	}
	if !foundWidget || !foundStatus {
		t.Fatalf("discovery resources = %v", resources["resources"])
	}

	// Create sets the server-owned fields.
	resp = post(t, customResourceURL(ts, "default"), widgetBody("demo", map[string]interface{}{"app": "demo"}, map[string]interface{}{"replicas": float64(1)}, map[string]interface{}{"state": "new"}))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	meta := created["metadata"].(map[string]interface{})
	if meta["uid"] == nil || meta["creationTimestamp"] == nil || meta["resourceVersion"] == nil {
		t.Fatalf("server metadata missing: %v", meta)
	}
	if meta["generation"] != float64(1) {
		t.Fatalf("generation = %v", meta["generation"])
	}
	rv1 := meta["resourceVersion"].(string)
	url := customObjectURL(ts, "default", "demo")

	// A stale PUT is a 409 Conflict.
	stale := widgetBody("demo", nil, map[string]interface{}{"replicas": float64(2)}, nil)
	stale["metadata"].(map[string]interface{})["resourceVersion"] = "1"
	resp = do(t, http.MethodPut, url, stale)
	assertStatus(t, resp, http.StatusConflict)
	resp.Body.Close()

	// A current PUT that changes spec increments generation.
	update := widgetBody("demo", nil, map[string]interface{}{"replicas": float64(2)}, nil)
	update["metadata"].(map[string]interface{})["resourceVersion"] = rv1
	resp = do(t, http.MethodPut, url, update)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	if updated["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("generation after spec change = %v", updated["metadata"].(map[string]interface{})["generation"])
	}
	rv2 := updated["metadata"].(map[string]interface{})["resourceVersion"].(string)

	// A PUT that only changes metadata keeps the generation.
	metaOnly := widgetBody("demo", map[string]interface{}{"tier": "gold"}, map[string]interface{}{"replicas": float64(2)}, nil)
	metaOnly["metadata"].(map[string]interface{})["resourceVersion"] = rv2
	resp = do(t, http.MethodPut, url, metaOnly)
	assertStatus(t, resp, http.StatusOK)
	metaOnlyObj := decodeBody(t, resp)
	if metaOnlyObj["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("generation after metadata change = %v", metaOnlyObj["metadata"].(map[string]interface{})["generation"])
	}
	rv3 := metaOnlyObj["metadata"].(map[string]interface{})["resourceVersion"].(string)

	// Status only changes status, never spec, and keeps the generation.
	statusBody := metaOnlyObj
	statusBody["status"] = map[string]interface{}{"state": "ready"}
	statusBody["spec"] = map[string]interface{}{"replicas": float64(99)}
	statusBody["metadata"].(map[string]interface{})["resourceVersion"] = rv3
	resp = do(t, http.MethodPut, url+"/status", statusBody)
	assertStatus(t, resp, http.StatusOK)
	statusUpdated := decodeBody(t, resp)
	if statusUpdated["spec"].(map[string]interface{})["replicas"] != float64(2) {
		t.Fatalf("status update changed spec: %v", statusUpdated["spec"])
	}
	if statusUpdated["status"].(map[string]interface{})["state"] != "ready" {
		t.Fatalf("status update did not change status: %v", statusUpdated["status"])
	}
	if statusUpdated["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("status update changed generation")
	}
	rv4 := statusUpdated["metadata"].(map[string]interface{})["resourceVersion"].(string)

	// A main-resource PUT keeps the stored status.
	mainUpdate := widgetBody("demo", map[string]interface{}{"tier": "gold"}, map[string]interface{}{"replicas": float64(3)}, map[string]interface{}{"state": "lost"})
	mainUpdate["metadata"].(map[string]interface{})["resourceVersion"] = rv4
	resp = do(t, http.MethodPut, url, mainUpdate)
	assertStatus(t, resp, http.StatusOK)
	mainUpdated := decodeBody(t, resp)
	if mainUpdated["status"].(map[string]interface{})["state"] != "ready" {
		t.Fatalf("main update overwrote status: %v", mainUpdated["status"])
	}
	if mainUpdated["metadata"].(map[string]interface{})["generation"] != float64(3) {
		t.Fatalf("generation after main spec change = %v", mainUpdated["metadata"].(map[string]interface{})["generation"])
	}

	// Merge patch changes spec and keeps status.
	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"spec": map[string]interface{}{"replicas": float64(4)},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	if patched["spec"].(map[string]interface{})["replicas"] != float64(4) ||
		patched["status"].(map[string]interface{})["state"] != "ready" {
		t.Fatalf("merge patch = %v / %v", patched["spec"], patched["status"])
	}

	// A label selector filters the list.
	resp = post(t, customResourceURL(ts, "default"), widgetBody("other", map[string]interface{}{"app": "other"}, map[string]interface{}{"replicas": float64(1)}, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, customResourceURL(ts, "default")+"?labelSelector=tier%3Dgold")
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	if len(list["items"].([]interface{})) != 1 {
		t.Fatalf("label selector list = %v", list["items"])
	}
	resp = get(t, customResourceURL(ts, "default")+"?fieldSelector=metadata.name%3Dother")
	assertStatus(t, resp, http.StatusOK)
	list = decodeBody(t, resp)
	if len(list["items"].([]interface{})) != 1 ||
		list["items"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})["name"] != "other" {
		t.Fatalf("field selector list = %v", list["items"])
	}

	// Delete returns the object and the object is gone.
	resp = do(t, http.MethodDelete, url, nil)
	assertStatus(t, resp, http.StatusOK)
	deleted := decodeBody(t, resp)
	if deleted["metadata"].(map[string]interface{})["name"] != "demo" {
		t.Fatalf("deleted object = %v", deleted)
	}
	resp = get(t, url)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}

func TestCustomResourceValidationAndCRDValidation(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())

	reserved := customCRDBody(nil)
	reserved["metadata"].(map[string]interface{})["name"] = "pods.apps"
	reserved["spec"].(map[string]interface{})["group"] = "apps"
	reserved["spec"].(map[string]interface{})["names"].(map[string]interface{})["plural"] = "pods"
	resp := post(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", reserved)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	invalidScope := customCRDBody(nil)
	invalidScope["spec"].(map[string]interface{})["scope"] = "Both"
	resp = post(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", invalidScope)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	created := createCustomCRD(t, ts, customCRDBody(nil))
	_ = created
	// Built-in CRDs stay read-only.
	resp = do(t, http.MethodDelete, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/middlewares.traefik.io", nil)
	assertStatus(t, resp, http.StatusForbidden)
	resp.Body.Close()

	// A custom resource with the wrong kind is refused.
	resp = post(t, customResourceURL(ts, "default"), map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       "NotWidget",
		"metadata":   map[string]interface{}{"name": "bad", "namespace": "default"},
	})
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	// A missing namespace is a 404, not a silent create.
	missing := widgetBody("bad", nil, nil, nil)
	missing["metadata"].(map[string]interface{})["namespace"] = "missing"
	resp = post(t, customResourceURL(ts, "missing"), missing)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Objects over 1.5 MiB are refused.
	large := widgetBody("large", nil, map[string]interface{}{"payload": strings.Repeat("x", 1600*1024)}, nil)
	resp = post(t, customResourceURL(ts, "default"), large)
	assertStatus(t, resp, http.StatusRequestEntityTooLarge)
	resp.Body.Close()
}

func TestCustomResourceServerSideApply(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))
	url := customObjectURL(ts, "default", "applied")

	apply := func(replicas int) *http.Response {
		body := "apiVersion: ha.k6s.io/v1alpha1\nkind: Widget\nmetadata:\n  name: applied\n  namespace: default\nspec:\n  replicas: " + strconv.Itoa(replicas) + "\n"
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
	resp.Body.Close()
	resp = apply(3)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	obj := decodeBody(t, resp)
	if obj["spec"].(map[string]interface{})["replicas"] != float64(3) {
		t.Fatalf("apply spec = %v", obj["spec"])
	}
}

func TestCustomResourceWatch(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customCRDBody(nil))

	resp := post(t, customResourceURL(ts, "default"), widgetBody("watched", nil, map[string]interface{}{"replicas": float64(1)}, nil))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	rv1 := created["metadata"].(map[string]interface{})["resourceVersion"].(string)
	url := customObjectURL(ts, "default", "watched")

	// resourceVersion=0 replays the current state as ADDED.
	events := startWatch(t, customResourceURL(ts, "default")+"?watch=true&resourceVersion=0", "")
	ev := nextWatchEvent(t, events)
	if ev.Type != "ADDED" || ev.Object["kind"] != customKind {
		t.Fatalf("rv=0 first event = %+v", ev)
	}
	if ev.Object["metadata"].(map[string]interface{})["name"] != "watched" {
		t.Fatalf("rv=0 replay object = %v", ev.Object)
	}

	// A later change arrives as MODIFIED.
	resp = do(t, http.MethodPatch, url, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"watched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	resp.Body.Close()
	ev = nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" || ev.Object["metadata"].(map[string]interface{})["labels"].(map[string]interface{})["watched"] != "yes" {
		t.Fatalf("MODIFIED event = %+v", ev)
	}

	// A watch from an earlier resourceVersion replays the change.
	replayed := startWatch(t, customResourceURL(ts, "default")+"?watch=true&resourceVersion="+rv1, "")
	ev = nextWatchEvent(t, replayed)
	if ev.Type != "MODIFIED" {
		t.Fatalf("resume event = %+v", ev)
	}
	_ = patched

	// sendInitialEvents ends the initial state with a BOOKMARK.
	initial := startWatch(t, customResourceURL(ts, "default")+"?watch=true&sendInitialEvents=true&allowWatchBookmarks=true", "")
	ev = nextWatchEvent(t, initial)
	if ev.Type != "ADDED" {
		t.Fatalf("sendInitialEvents first event = %+v", ev)
	}
	ev = nextWatchEvent(t, initial)
	if ev.Type != "BOOKMARK" {
		t.Fatalf("sendInitialEvents second event = %+v", ev)
	}
	annotations, _ := ev.Object["metadata"].(map[string]interface{})["annotations"].(map[string]interface{})
	if annotations["k8s.io/initial-events-end"] != "true" {
		t.Fatalf("bookmark annotations = %v", annotations)
	}
}

func TestCustomResourceFinalizerAndCleanup(t *testing.T) {
	dataDir := t.TempDir()
	ts, _ := newCustomTestServer(t, dataDir)
	createCustomCRD(t, ts, customCRDBody(nil))

	body := widgetBody("guarded", nil, map[string]interface{}{"replicas": float64(1)}, nil)
	body["metadata"].(map[string]interface{})["finalizers"] = []interface{}{"example.com/hold"}
	resp := post(t, customResourceURL(ts, "default"), body)
	assertStatus(t, resp, http.StatusCreated)
	decodeBody(t, resp)
	url := customObjectURL(ts, "default", "guarded")

	resp = do(t, http.MethodDelete, url, nil)
	assertStatus(t, resp, http.StatusOK)
	deleting := decodeBody(t, resp)
	if deleting["metadata"].(map[string]interface{})["deletionTimestamp"] == nil {
		t.Fatalf("delete did not set deletionTimestamp: %v", deleting["metadata"])
	}
	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	stillThere := decodeBody(t, resp)
	rv := stillThere["metadata"].(map[string]interface{})["resourceVersion"].(string)

	// Removing the last finalizer completes the delete.
	stillThere["metadata"].(map[string]interface{})["finalizers"] = []interface{}{}
	stillThere["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = do(t, http.MethodPut, url, stillThere)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, url)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Namespace deletion removes its custom resources.
	resp = post(t, ts.URL+"/api/v1/namespaces", nsBody("demo"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	inDemo := widgetBody("in-demo", nil, nil, nil)
	inDemo["metadata"].(map[string]interface{})["namespace"] = "demo"
	resp = post(t, customResourceURL(ts, "demo"), inDemo)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/demo", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, customObjectURL(ts, "demo", "in-demo"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Deleting the CRD deletes every object of the kind.
	resp = post(t, customResourceURL(ts, "default"), widgetBody("doomed", nil, nil, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = do(t, http.MethodDelete, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+customCRD, nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, customObjectURL(ts, "default", "doomed"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
	resp = get(t, ts.URL+"/apis/"+customGroup+"/"+customVersion)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
}

func TestCustomResourceTable(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	columns := []interface{}{
		map[string]interface{}{"name": "Replicas", "type": "integer", "jsonPath": ".spec.replicas"},
		map[string]interface{}{"name": "First", "type": "string", "jsonPath": ".spec.items[0].name"},
		map[string]interface{}{"name": "Ready", "type": "boolean", "jsonPath": ".status.ready"},
	}
	createCustomCRD(t, ts, customCRDBody(columns))
	resp := post(t, customResourceURL(ts, "default"), widgetBody("tabled", nil,
		map[string]interface{}{"replicas": float64(3), "items": []interface{}{map[string]interface{}{"name": "first"}}},
		map[string]interface{}{"ready": true}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = getWithAccept(t, customResourceURL(ts, "default"), "application/json;as=Table;v=v1;g=meta.k8s.io")
	assertStatus(t, resp, http.StatusOK)
	table := decodeBody(t, resp)
	assertKind(t, table, "Table")
	cols := tableColumnNames(t, table)
	want := []string{"Name", "Replicas", "First", "Ready", "Age"}
	if strings.Join(cols, ",") != strings.Join(want, ",") {
		t.Fatalf("columns = %v, want %v", cols, want)
	}
	cells := table["rows"].([]interface{})[0].(map[string]interface{})["cells"].([]interface{})
	if cells[0] != "tabled" || cells[1] != float64(3) || cells[2] != "first" || cells[3] != true {
		t.Fatalf("cells = %v", cells)
	}
}

func TestCustomResourcePersistsAcrossRestart(t *testing.T) {
	dataDir := t.TempDir()
	ts, _ := newCustomTestServer(t, dataDir)
	createCustomCRD(t, ts, customCRDBody(nil))
	resp := post(t, customResourceURL(ts, "default"), widgetBody("persisted", nil, map[string]interface{}{"replicas": float64(1)}, nil))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	rvBefore := created["metadata"].(map[string]interface{})["resourceVersion"].(string)
	created["spec"] = map[string]interface{}{"replicas": float64(2)}
	created["metadata"].(map[string]interface{})["resourceVersion"] = rvBefore
	resp = do(t, http.MethodPut, customObjectURL(ts, "default", "persisted"), created)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	ts.Close()

	ts2, _ := newCustomTestServer(t, dataDir)
	resp = get(t, customObjectURL(ts2, "default", "persisted"))
	assertStatus(t, resp, http.StatusOK)
	loaded := decodeBody(t, resp)
	if loaded["metadata"].(map[string]interface{})["name"] != "persisted" {
		t.Fatalf("loaded object = %v", loaded)
	}
	if loaded["metadata"].(map[string]interface{})["generation"] != float64(2) {
		t.Fatalf("generation did not survive restart: %v", loaded["metadata"].(map[string]interface{})["generation"])
	}
	// Generation keeps counting after the object has been loaded from disk.
	loaded["spec"] = map[string]interface{}{"replicas": float64(3)}
	resp = do(t, http.MethodPut, customObjectURL(ts2, "default", "persisted"), loaded)
	assertStatus(t, resp, http.StatusOK)
	afterRestart := decodeBody(t, resp)
	if afterRestart["metadata"].(map[string]interface{})["generation"] != float64(3) {
		t.Fatalf("generation after restart update = %v", afterRestart["metadata"].(map[string]interface{})["generation"])
	}
	resp = get(t, ts2.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+customCRD)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	// A new write after restart grows the persisted resourceVersion.
	resp = post(t, customResourceURL(ts2, "default"), widgetBody("after", nil, nil, nil))
	assertStatus(t, resp, http.StatusCreated)
	after := decodeBody(t, resp)
	rvAfter := after["metadata"].(map[string]interface{})["resourceVersion"].(string)
	if rvAfter == rvBefore {
		t.Fatalf("resourceVersion did not grow: before=%s after=%s", rvBefore, rvAfter)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "crs", "crds", customCRD+".json")); err != nil {
		t.Fatalf("CRD file missing: %v", err)
	}

	// The in-memory watch history is gone after a restart, so an old
	// resourceVersion is 410 Gone.
	resp = get(t, customResourceURL(ts2, "default")+"?watch=true&resourceVersion=1")
	assertStatus(t, resp, http.StatusGone)
	resp.Body.Close()
}

func TestCustomResourceJSONPatchAndStatusSubresourceAbsent(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	body := customCRDBody(nil)
	version := body["spec"].(map[string]interface{})["versions"].([]interface{})[0].(map[string]interface{})
	delete(version, "subresources")
	createCustomCRD(t, ts, body)

	resp := post(t, customResourceURL(ts, "default"), widgetBody("nostatus", nil, map[string]interface{}{"replicas": float64(1)}, nil))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	url := customObjectURL(ts, "default", "nostatus")
	rv := created["metadata"].(map[string]interface{})["resourceVersion"].(string)

	resp = do(t, http.MethodPatch, url+"/status", map[string]interface{}{"status": map[string]interface{}{"ready": true}})
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	patch := []map[string]interface{}{
		{"op": "replace", "path": "/spec/replicas", "value": float64(5)},
	}
	b, _ := json.Marshal(patch)
	req, err := http.NewRequest(http.MethodPatch, url, strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	if patched["spec"].(map[string]interface{})["replicas"] != float64(5) {
		t.Fatalf("JSON patch = %v", patched["spec"])
	}
	_ = rv
}
