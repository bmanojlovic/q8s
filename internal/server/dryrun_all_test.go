package server_test

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

// dryRunEnabled is appended to URLs that exercise a write without storing it.
const dryRunEnabled = "?dryRun=All"

func objectWithLabels(body map[string]interface{}, labels map[string]string) map[string]interface{} {
	metadata, _ := body["metadata"].(map[string]interface{})
	if metadata == nil {
		metadata = map[string]interface{}{}
		body["metadata"] = metadata
	}
	value := make(map[string]interface{}, len(labels))
	for k, v := range labels {
		value[k] = v
	}
	metadata["labels"] = value
	return body
}

func bodyLabels(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	metadata, _ := body["metadata"].(map[string]interface{})
	labels, _ := metadata["labels"].(map[string]interface{})
	return labels
}

func bodyName(t *testing.T, body map[string]interface{}) string {
	t.Helper()
	metadata, _ := body["metadata"].(map[string]interface{})
	name, _ := metadata["name"].(string)
	if name == "" {
		t.Fatalf("response has no metadata.name: %v", body)
	}
	return name
}

type dryRunResource struct {
	name                     string
	collection               string
	body                     func(name string) map[string]interface{}
	supportsPut              bool
	supportsCollectionDelete bool
}

func dryRunResources() []dryRunResource {
	return []dryRunResource{
		{
			name:       "configmap",
			collection: "/api/v1/namespaces/default/configmaps",
			body: func(name string) map[string]interface{} {
				return map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
					"data":       map[string]interface{}{"key": "value"},
				}
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "secret",
			collection: "/api/v1/namespaces/default/secrets",
			body: func(name string) map[string]interface{} {
				return map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
					"stringData": map[string]interface{}{"password": "example"},
				}
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "serviceaccount",
			collection:               "/api/v1/namespaces/default/serviceaccounts",
			body:                     func(name string) map[string]interface{} { return serviceAccountBody("default", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "persistentvolumeclaim",
			collection:               "/api/v1/namespaces/default/persistentvolumeclaims",
			body:                     func(name string) map[string]interface{} { return pvcBody("default", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "namespace",
			collection: "/api/v1/namespaces",
			body:       func(name string) map[string]interface{} { return nsBody(name) },
		},
		{
			name:                     "deployment",
			collection:               "/apis/apps/v1/namespaces/default/deployments",
			body:                     func(name string) map[string]interface{} { return deployBody("default", name, "nginx:1.25") },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "daemonset",
			collection:               "/apis/apps/v1/namespaces/default/daemonsets",
			body:                     func(name string) map[string]interface{} { return daemonSetBody("default", name, "nginx:1.25", nil) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "job",
			collection:               "/apis/batch/v1/namespaces/default/jobs",
			body:                     func(name string) map[string]interface{} { return jobBody("default", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "cronjob",
			collection:               "/apis/batch/v1/namespaces/default/cronjobs",
			body:                     func(name string) map[string]interface{} { return cronJobBody("default", name, "0 * * * *") },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "ingress",
			collection: "/apis/networking.k8s.io/v1/namespaces/default/ingresses",
			body: func(name string) map[string]interface{} {
				return ingressBody("default", name, "example.com", "demo-app", 80)
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "role",
			collection:               rbacBase + "/namespaces/default/roles",
			body:                     func(name string) map[string]interface{} { return rbacObject("Role", "default", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "rolebinding",
			collection:               rbacBase + "/namespaces/default/rolebindings",
			body:                     func(name string) map[string]interface{} { return rbacObject("RoleBinding", "default", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "clusterrole",
			collection:               rbacBase + "/clusterroles",
			body:                     func(name string) map[string]interface{} { return rbacObject("ClusterRole", "", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:                     "clusterrolebinding",
			collection:               rbacBase + "/clusterrolebindings",
			body:                     func(name string) map[string]interface{} { return rbacObject("ClusterRoleBinding", "", name) },
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "middleware",
			collection: "/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
			body: func(name string) map[string]interface{} {
				return middlewareObject("default", name, map[string]interface{}{"ipAllowList": map[string]interface{}{"sourceRange": []string{"192.0.2.7/32"}}})
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "tlsoption",
			collection: "/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
			body: func(name string) map[string]interface{} {
				return tlsOptionObject("default", name, map[string]interface{}{"minVersion": "VersionTLS12"})
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
		{
			name:       "ingressroutetcp",
			collection: "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps",
			body: func(name string) map[string]interface{} {
				return ingressRouteTCPObject("default", name, tcpSpec("websecure", "demo-app", 8443))
			},
			supportsPut:              true,
			supportsCollectionDelete: true,
		},
	}
}

func TestDryRunCreateUpdatePatchDeleteAllResources(t *testing.T) {
	for _, tc := range dryRunResources() {
		t.Run(tc.name, func(t *testing.T) {
			ts, st := newTestServer(t)
			collection := ts.URL + tc.collection
			object := func(name string) string { return collection + "/" + name }
			resourcesBefore := st.ResourceVersion()

			// A dry-run create fills metadata.name from metadata.generateName
			// and stores nothing.
			generated := tc.body("unused")
			metadata := generated["metadata"].(map[string]interface{})
			delete(metadata, "name")
			metadata["generateName"] = "gen-"
			resp := post(t, collection+dryRunEnabled, generated)
			assertStatus(t, resp, http.StatusCreated)
			generatedName := bodyName(t, decodeBody(t, resp))
			if !strings.HasPrefix(generatedName, "gen-") {
				t.Fatalf("generated name %q does not use metadata.generateName", generatedName)
			}
			resp = get(t, object(generatedName))
			assertStatus(t, resp, http.StatusNotFound)
			resp.Body.Close()
			if got := st.ResourceVersion(); got != resourcesBefore {
				t.Fatalf("dry-run create changed the store resourceVersion: %d -> %d", resourcesBefore, got)
			}

			// A dry-run create of a named object answers with defaults and
			// leaves the name free for a real create.
			resp = post(t, collection+dryRunEnabled, tc.body("dry-"+tc.name))
			assertStatus(t, resp, http.StatusCreated)
			created := decodeBody(t, resp)
			assertKind(t, created, bodyKind(t, tc.body("dry-"+tc.name)))
			resp = get(t, object("dry-"+tc.name))
			assertStatus(t, resp, http.StatusNotFound)
			resp.Body.Close()

			resp = post(t, collection, tc.body("dry-"+tc.name))
			assertStatus(t, resp, http.StatusCreated)
			resp.Body.Close()
			storedRV := st.ResourceVersion()

			storedBefore := decodeBody(t, get(t, object("dry-"+tc.name)))
			if labels := bodyLabels(t, storedBefore); labels["updated"] != nil || labels["patched"] != nil {
				t.Fatalf("stored object already has test labels: %v", labels)
			}

			if tc.supportsPut {
				resp = do(t, http.MethodPut, object("dry-"+tc.name)+dryRunEnabled,
					objectWithLabels(tc.body("dry-"+tc.name), map[string]string{"updated": "dry"}))
				assertStatus(t, resp, http.StatusOK)
				if labels := bodyLabels(t, decodeBody(t, resp)); labels["updated"] != "dry" {
					t.Fatalf("dry-run PUT response labels = %v", labels)
				}
				storedAfter := decodeBody(t, get(t, object("dry-"+tc.name)))
				if labels := bodyLabels(t, storedAfter); labels["updated"] != nil {
					t.Fatalf("dry-run PUT changed the stored labels: %v", labels)
				}
			}

			resp = strategicPatch(t, object("dry-"+tc.name)+dryRunEnabled, map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "dry"}},
			})
			assertStatus(t, resp, http.StatusOK)
			if labels := bodyLabels(t, decodeBody(t, resp)); labels["patched"] != "dry" {
				t.Fatalf("dry-run PATCH response labels = %v", labels)
			}
			storedAfter := decodeBody(t, get(t, object("dry-"+tc.name)))
			if labels := bodyLabels(t, storedAfter); labels["patched"] != nil {
				t.Fatalf("dry-run PATCH changed the stored labels: %v", labels)
			}

			resp = do(t, http.MethodDelete, object("dry-"+tc.name)+dryRunEnabled, nil)
			assertStatus(t, resp, http.StatusOK)
			resp.Body.Close()
			resp = get(t, object("dry-"+tc.name))
			assertStatus(t, resp, http.StatusOK)
			resp.Body.Close()

			if tc.supportsCollectionDelete {
				resp = do(t, http.MethodDelete, collection+dryRunEnabled, nil)
				assertStatus(t, resp, http.StatusOK)
				resp.Body.Close()
				resp = get(t, object("dry-"+tc.name))
				assertStatus(t, resp, http.StatusOK)
				resp.Body.Close()
			}

			if got := st.ResourceVersion(); got != storedRV {
				t.Fatalf("dry-run writes changed the store resourceVersion: %d -> %d", storedRV, got)
			}
		})
	}
}

func bodyKind(t *testing.T, body map[string]interface{}) string {
	t.Helper()
	kind, _ := body["kind"].(string)
	if kind == "" {
		t.Fatalf("body has no kind: %v", body)
	}
	return kind
}

func TestDryRunInvalidObjectStillRejected(t *testing.T) {
	ts, st := newTestServer(t)
	before := st.ResourceVersion()
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]interface{}{
			"name":      "bad",
			"namespace": "default",
			"labels":    map[string]interface{}{"not a valid label": "x"},
		},
		"spec": map[string]interface{}{"accessModes": []interface{}{"ReadWriteOnce"}},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims"+dryRunEnabled, body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
	resp = get(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims/bad")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()
	if got := st.ResourceVersion(); got != before {
		t.Fatalf("rejected dry-run write changed resourceVersion: %d -> %d", before, got)
	}
}

func TestServerSideApplyDryRun(t *testing.T) {
	ts, st := newTestServer(t)
	collection := ts.URL + "/api/v1/namespaces/default/configmaps"
	object := collection + "/applied"

	// Apply a new object with dryRun=All: it is returned but not stored.
	resp := applyPatch(t, object+dryRunEnabled, `apiVersion: v1
kind: ConfigMap
metadata:
  name: applied
  namespace: default
data:
  a: b
`)
	assertStatus(t, resp, http.StatusCreated)
	applied := decodeBody(t, resp)
	assertKind(t, applied, "ConfigMap")
	if data, _ := applied["data"].(map[string]interface{}); data["a"] != "b" {
		t.Fatalf("dry-run apply response data = %v", applied["data"])
	}
	resp = get(t, object)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Apply the same object for real, then a dry-run apply of a change must
	// return the changed object without touching the stored one.
	resp = applyPatch(t, object, `apiVersion: v1
kind: ConfigMap
metadata:
  name: applied
  namespace: default
data:
  a: b
`)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	storedRV := st.ResourceVersion()

	resp = applyPatch(t, object+dryRunEnabled, `apiVersion: v1
kind: ConfigMap
metadata:
  name: applied
  namespace: default
  labels:
    applied: dry
data:
  a: changed
`)
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	if data, _ := patched["data"].(map[string]interface{}); data["a"] != "changed" {
		t.Fatalf("dry-run apply response data = %v", patched["data"])
	}
	if labels := bodyLabels(t, patched); labels["applied"] != "dry" {
		t.Fatalf("dry-run apply response labels = %v", labels)
	}
	stored := decodeBody(t, get(t, object))
	if data, _ := stored["data"].(map[string]interface{}); data["a"] != "b" {
		t.Fatalf("dry-run apply changed the stored data: %v", stored["data"])
	}
	if labels := bodyLabels(t, stored); labels["applied"] != nil {
		t.Fatalf("dry-run apply changed the stored labels: %v", labels)
	}
	if got := st.ResourceVersion(); got != storedRV {
		t.Fatalf("dry-run apply changed resourceVersion: %d -> %d", storedRV, got)
	}
}

// TestKubectlDiffRequestSequence follows what kubectl diff sends: a GET and
// then a PATCH with a dryRun=All query, for a missing ConfigMap (create path)
// and for an existing Deployment (strategic merge path).
func TestKubectlDiffRequestSequence(t *testing.T) {
	ts, st := newTestServer(t)

	cmURL := ts.URL + "/api/v1/namespaces/default/configmaps/diff-cm"
	resp := get(t, cmURL)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = applyPatch(t, cmURL+dryRunEnabled, `apiVersion: v1
kind: ConfigMap
metadata:
  name: diff-cm
  namespace: default
data:
  key: value
`)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, cmURL)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	depURL := ts.URL + "/apis/apps/v1/namespaces/default/deployments/diff-dep"
	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "diff-dep", "nginx:1.25"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	storedRV := st.ResourceVersion()

	resp = get(t, depURL)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = strategicPatch(t, depURL+dryRunEnabled, map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{map[string]interface{}{"name": "diff-dep", "image": "nginx:1.26"}},
				},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	containers := patched["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
	if image := containers[0].(map[string]interface{})["image"]; image != "nginx:1.26" {
		t.Fatalf("dry-run diff response image = %v", image)
	}

	stored := decodeBody(t, get(t, depURL))
	containers = stored["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})
	if image := containers[0].(map[string]interface{})["image"]; image != "nginx:1.25" {
		t.Fatalf("dry-run diff changed the stored image to %v", image)
	}
	if got := st.ResourceVersion(); got != storedRV {
		t.Fatalf("dry-run diff changed resourceVersion: %d -> %d", storedRV, got)
	}
}

func TestDryRunCustomResourcesAndCRDs(t *testing.T) {
	ts, st := newCustomTestServer(t, t.TempDir())
	crdURL := ts.URL + "/apis/apiextensions.k8s.io/v1/customresourcedefinitions"

	// Dry-run create of a CRD must not establish it.
	resp := post(t, crdURL+dryRunEnabled, customCRDBody(nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, crdURL+"/"+customCRD)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = post(t, crdURL, customCRDBody(nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	storedRV := st.ResourceVersion()

	// Dry-run patch and status write of the CRD leave the stored object alone.
	resp = strategicPatch(t, crdURL+"/"+customCRD+dryRunEnabled, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "dry"}},
	})
	assertStatus(t, resp, http.StatusOK)
	if labels := bodyLabels(t, decodeBody(t, resp)); labels["patched"] != "dry" {
		t.Fatalf("dry-run CRD patch response labels = %v", labels)
	}
	resp = do(t, http.MethodPut, crdURL+"/"+customCRD+"/status"+dryRunEnabled, map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": customCRD},
		"status":     map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Established", "status": "False"}}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if got := st.ResourceVersion(); got != storedRV {
		t.Fatalf("dry-run CRD writes changed resourceVersion: %d -> %d", storedRV, got)
	}

	// Custom resource create, update, patch and delete under dryRun=All.
	collection := ts.URL + customResourceURLPath()
	object := collection + "/widget"
	resp = post(t, collection+dryRunEnabled, widgetBody("widget", nil, map[string]interface{}{"size": "dry"}, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp = get(t, object)
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = post(t, collection, widgetBody("widget", nil, map[string]interface{}{"size": "small"}, nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resourceRV := st.ResourceVersion()

	resp = do(t, http.MethodPut, object+dryRunEnabled, widgetBody("widget", nil, map[string]interface{}{"size": "dry"}, nil))
	assertStatus(t, resp, http.StatusOK)
	resp = strategicPatch(t, object+dryRunEnabled, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "dry"}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp = do(t, http.MethodPut, object+"/status"+dryRunEnabled, map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       customKind,
		"metadata":   map[string]interface{}{"name": "widget", "namespace": "default"},
		"status":     map[string]interface{}{"phase": "Dry"},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	stored := decodeBody(t, get(t, object))
	spec := stored["spec"].(map[string]interface{})
	if spec["size"] != "small" {
		t.Fatalf("dry-run custom resource writes changed stored spec: %v", spec)
	}
	if labels := bodyLabels(t, stored); labels["patched"] != nil {
		t.Fatalf("dry-run custom resource patch changed stored labels: %v", labels)
	}
	if status, _ := stored["status"].(map[string]interface{}); status["phase"] != nil {
		t.Fatalf("dry-run custom resource status write changed stored status: %v", status)
	}

	resp = do(t, http.MethodDelete, object+dryRunEnabled, nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, object)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	if got := st.ResourceVersion(); got != resourceRV {
		t.Fatalf("dry-run custom resource writes changed resourceVersion: %d -> %d", resourceRV, got)
	}
}

func customResourceURLPath() string {
	return "/apis/" + customGroup + "/" + customVersion + "/namespaces/default/" + customPlural
}

func TestDryRunDeploymentScale(t *testing.T) {
	ts, st := newTestServer(t)
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "scaled", "nginx:1.25"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	storedRV := st.ResourceVersion()

	scaleURL := ts.URL + "/apis/apps/v1/namespaces/default/deployments/scaled/scale"
	resp = strategicPatch(t, scaleURL+dryRunEnabled, map[string]interface{}{"spec": map[string]interface{}{"replicas": 3}})
	assertStatus(t, resp, http.StatusOK)
	scale := decodeBody(t, resp)
	if replicas, _ := scale["spec"].(map[string]interface{})["replicas"].(float64); replicas != 3 {
		t.Fatalf("dry-run scale response replicas = %v", scale["spec"])
	}
	stored := decodeBody(t, get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled"))
	if replicas, _ := stored["spec"].(map[string]interface{})["replicas"].(float64); replicas != 1 {
		t.Fatalf("dry-run scale changed stored replicas to %v", replicas)
	}
	if got := st.ResourceVersion(); got != storedRV {
		t.Fatalf("dry-run scale changed resourceVersion: %d -> %d", storedRV, got)
	}
}

func TestDryRunNodeMetadata(t *testing.T) {
	ts, st := newTestServer(t)
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	nodeURL := fmt.Sprintf("%s/api/v1/nodes/%s", ts.URL, hostname)
	storedRV := st.ResourceVersion()

	resp := strategicPatch(t, nodeURL+dryRunEnabled, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"demo.example.com/dry": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	if labels := bodyLabels(t, decodeBody(t, resp)); labels["demo.example.com/dry"] != "yes" {
		t.Fatalf("dry-run node patch response labels = %v", labels)
	}
	stored := decodeBody(t, get(t, nodeURL))
	if labels := bodyLabels(t, stored); labels["demo.example.com/dry"] != nil {
		t.Fatalf("dry-run node patch changed stored labels: %v", labels)
	}
	if got := st.ResourceVersion(); got != storedRV {
		t.Fatalf("dry-run node patch changed resourceVersion: %d -> %d", storedRV, got)
	}
}

// TestDryRunUnchangedObjectKeepsResourceVersion: kubectl diff on an object
// that would not change must see no difference. A dry run persists nothing,
// so the response keeps the stored resourceVersion even after other writes
// moved the store's version on.
func TestDryRunUnchangedObjectKeepsResourceVersion(t *testing.T) {
	ts, _ := newTestServer(t)
	cmURL := ts.URL + "/api/v1/namespaces/default/configmaps/same"
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "same", "namespace": "default"},
		"data":     map[string]interface{}{"k": "v"},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	// Another write moves the store's resourceVersion past this object's.
	resp = post(t, ts.URL+"/api/v1/namespaces/default/configmaps", map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "other", "namespace": "default"},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	live := decodeBody(t, get(t, cmURL))
	liveRV := live["metadata"].(map[string]interface{})["resourceVersion"]

	for name, resp := range map[string]*http.Response{
		"strategic patch": strategicPatch(t, cmURL+dryRunEnabled, map[string]interface{}{"data": map[string]interface{}{"k": "v"}}),
		"apply":           applyPatch(t, cmURL+dryRunEnabled, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: same\n  namespace: default\ndata:\n  k: v\n"),
	} {
		assertStatus(t, resp, http.StatusOK)
		got := decodeBody(t, resp)["metadata"].(map[string]interface{})["resourceVersion"]
		if got != liveRV {
			t.Errorf("%s dry run resourceVersion = %v, want the live %v", name, got, liveRV)
		}
	}
}
