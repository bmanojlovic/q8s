package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"q8s/internal/store"
)

func newFieldValidationServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

func requestWithContentType(t *testing.T, method, url, contentType string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func warningValues(resp *http.Response) []string {
	return resp.Header.Values("Warning")
}

func assertNoFieldValidationWarning(t *testing.T, resp *http.Response) {
	t.Helper()
	for _, value := range warningValues(resp) {
		if strings.Contains(value, "unknown field") || strings.Contains(value, "duplicate field") {
			t.Fatalf("unexpected field validation warning %q", value)
		}
	}
}

func assertFieldValidationWarning(t *testing.T, resp *http.Response, field string) {
	t.Helper()
	values := warningValues(resp)
	want := `unknown field \"` + field + `\"`
	found := 0
	for _, value := range values {
		if strings.Contains(value, want) {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("Warning headers = %q, want exactly one containing %s", values, want)
	}
}

func withQuery(url, fieldValidation string) string {
	if fieldValidation == "" {
		return url + "?fieldValidation="
	}
	return url + "?fieldValidation=" + fieldValidation
}

// Field validation test resources.

type fieldValidationResource struct {
	kind         string
	version      string
	unknownField string // path used in error and warning messages
	unknownKey   string // substring that must never be stored
	changedKey   string // substring that a successful changed write stores
	collection   func(base string) string
	object       func(base, name string) string
	body         func(name string, unknown, changed bool) map[string]interface{}
	mergePatch   func(unknown, changed bool) map[string]interface{}
	jsonPatch    func(unknown bool) []map[string]interface{}
}

func deploymentValidationBody(name string, unknown, changed bool) map[string]interface{} {
	labels := map[string]interface{}{"app": name}
	if changed {
		labels["updated"] = "yes"
	}
	body := map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "default",
			"labels":    labels,
		},
		"spec": map[string]interface{}{
			"replicas": float64(1),
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "c", "image": "nginx"},
					},
				},
			},
		},
	}
	if unknown {
		body["spec"].(map[string]interface{})["replicaz"] = float64(2)
	}
	return body
}

func fieldValidationResources() []fieldValidationResource {
	return []fieldValidationResource{
		{
			kind:         "Pod",
			version:      "v1",
			unknownField: "spec.replicaz",
			unknownKey:   "replicaz",
			changedKey:   `"updated":"yes"`,
			collection:   func(base string) string { return base + "/api/v1/namespaces/default/pods" },
			object:       func(base, name string) string { return base + "/api/v1/namespaces/default/pods/" + name },
			body: func(name string, unknown, changed bool) map[string]interface{} {
				body := podBody("default", name, "nginx")
				if changed {
					body["metadata"].(map[string]interface{})["labels"] = map[string]interface{}{"updated": "yes"}
				}
				if unknown {
					body["spec"].(map[string]interface{})["replicaz"] = float64(2)
				}
				return body
			},
			mergePatch: func(unknown, changed bool) map[string]interface{} {
				patch := map[string]interface{}{}
				if changed {
					patch["metadata"] = map[string]interface{}{"labels": map[string]interface{}{"updated": "yes"}}
				}
				if unknown {
					patch["spec"] = map[string]interface{}{"replicaz": float64(2)}
				}
				return patch
			},
			jsonPatch: func(unknown bool) []map[string]interface{} {
				if !unknown {
					return nil
				}
				return []map[string]interface{}{{"op": "add", "path": "/spec/replicaz", "value": float64(2)}}
			},
		},
		{
			kind:         "Deployment",
			version:      "v1",
			unknownField: "spec.replicaz",
			unknownKey:   "replicaz",
			changedKey:   `"updated":"yes"`,
			collection:   func(base string) string { return base + "/apis/apps/v1/namespaces/default/deployments" },
			object:       func(base, name string) string { return base + "/apis/apps/v1/namespaces/default/deployments/" + name },
			body:         deploymentValidationBody,
			mergePatch: func(unknown, changed bool) map[string]interface{} {
				patch := map[string]interface{}{}
				if changed {
					patch["metadata"] = map[string]interface{}{"labels": map[string]interface{}{"updated": "yes"}}
				}
				if unknown {
					patch["spec"] = map[string]interface{}{"replicaz": float64(2)}
				}
				return patch
			},
			jsonPatch: func(unknown bool) []map[string]interface{} {
				if !unknown {
					return nil
				}
				return []map[string]interface{}{{"op": "add", "path": "/spec/replicaz", "value": float64(2)}}
			},
		},
		{
			kind:         "ConfigMap",
			version:      "v1",
			unknownField: "metadata.lable",
			unknownKey:   "lable",
			changedKey:   `"updated":"yes"`,
			collection:   func(base string) string { return base + "/api/v1/namespaces/default/configmaps" },
			object:       func(base, name string) string { return base + "/api/v1/namespaces/default/configmaps/" + name },
			body: func(name string, unknown, changed bool) map[string]interface{} {
				metadata := map[string]interface{}{"name": name, "namespace": "default"}
				if changed {
					metadata["labels"] = map[string]interface{}{"updated": "yes"}
				}
				if unknown {
					metadata["lable"] = "typo"
				}
				return map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   metadata,
					"data":       map[string]interface{}{"k": "v"},
				}
			},
			mergePatch: func(unknown, changed bool) map[string]interface{} {
				metadata := map[string]interface{}{}
				if changed {
					metadata["labels"] = map[string]interface{}{"updated": "yes"}
				}
				if unknown {
					metadata["lable"] = "typo"
				}
				return map[string]interface{}{"metadata": metadata}
			},
			jsonPatch: func(unknown bool) []map[string]interface{} {
				if !unknown {
					return nil
				}
				return []map[string]interface{}{{"op": "add", "path": "/metadata/lable", "value": "typo"}}
			},
		},
	}
}

func fetchObjectJSON(t *testing.T, url string) (map[string]interface{}, string) {
	t.Helper()
	resp := get(t, url)
	assertStatus(t, resp, http.StatusOK)
	raw, _ := json.Marshal(decodeBody(t, resp))
	return nil, string(raw)
}

func assertUnknownNotStored(t *testing.T, base, url string, res fieldValidationResource, unknown bool) {
	t.Helper()
	resp := get(t, url)
	assertStatus(t, resp, http.StatusOK)
	raw, _ := json.Marshal(decodeBody(t, resp))
	if strings.Contains(string(raw), res.unknownKey) {
		t.Fatalf("stored object contains unknown field %q: %s", res.unknownKey, raw)
	}
	if unknown {
		_ = base
	}
}

func TestFieldValidationBuiltins(t *testing.T) {
	modes := []struct {
		name       string
		query      string
		wantStatus int
		wantWarn   bool
		wantError  bool
	}{
		{name: "warn", query: "Warn", wantStatus: http.StatusOK, wantWarn: true},
		{name: "strict", query: "Strict", wantStatus: http.StatusBadRequest, wantError: true},
		{name: "ignore", query: "Ignore", wantStatus: http.StatusOK},
		{name: "missing", query: "", wantStatus: http.StatusOK, wantWarn: true},
		{name: "bad", query: "Bogus", wantStatus: http.StatusBadRequest, wantError: true},
	}
	for _, resource := range fieldValidationResources() {
		resource := resource
		t.Run(resource.kind, func(t *testing.T) {
			ts, _ := newFieldValidationServer(t)
			base := ts.URL

			t.Run("create", func(t *testing.T) {
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						name := "create-" + tc.name
						body := resource.body(name, true, true)
						url := resource.collection(base)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						createStatus := tc.wantStatus
						if createStatus == http.StatusOK {
							createStatus = http.StatusCreated
						}
						resp := post(t, url, body)
						assertStatus(t, resp, createStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						if tc.wantError {
							message := statusMessageOrBody(t, resp)
							if tc.name == "bad" {
								if message != `fieldValidation must be one of "Ignore", "Warn", or "Strict"` {
									t.Fatalf("message = %q", message)
								}
							} else if !strings.Contains(message, `strict decoding error: unknown field "`+resource.unknownField+`"`) {
								t.Fatalf("message = %q", message)
							}
							resp.Body.Close()
						} else {
							resp.Body.Close()
							assertUnknownNotStored(t, base, resource.object(base, name), resource, true)
						}
						if tc.wantError && tc.name == "strict" {
							resp := get(t, resource.object(base, name))
							assertStatus(t, resp, http.StatusNotFound)
							resp.Body.Close()
						}
					})
				}
			})

			t.Run("update", func(t *testing.T) {
				if resource.kind == "Pod" {
					t.Skip("pod main resource has no PUT handler")
				}
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						name := "update-" + tc.name
						resp := post(t, resource.collection(base), resource.body(name, false, false))
						assertStatus(t, resp, http.StatusCreated)
						resp.Body.Close()
						_, before := fetchObjectJSON(t, resource.object(base, name))
						url := resource.object(base, name)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						resp = do(t, http.MethodPut, url, resource.body(name, true, true))
						assertStatus(t, resp, tc.wantStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						if tc.wantError {
							if tc.name == "strict" {
								message := statusMessage(t, resp)
								if !strings.Contains(message, resource.kind+` in version "`+resource.version+`" cannot be handled as a `+resource.kind+`: strict decoding error: unknown field "`+resource.unknownField+`"`) {
									t.Fatalf("message = %q", message)
								}
							}
							resp.Body.Close()
							_, after := fetchObjectJSON(t, resource.object(base, name))
							if after != before {
								t.Fatalf("failed update changed stored object: before=%s after=%s", before, after)
							}
							return
						}
						resp.Body.Close()
						assertUnknownNotStored(t, base, resource.object(base, name), resource, true)
					})
				}
			})

			t.Run("merge patch", func(t *testing.T) {
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						name := "merge-" + tc.name
						resp := post(t, resource.collection(base), resource.body(name, false, false))
						assertStatus(t, resp, http.StatusCreated)
						resp.Body.Close()
						_, before := fetchObjectJSON(t, resource.object(base, name))
						url := resource.object(base, name)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						patch, _ := json.Marshal(resource.mergePatch(true, true))
						resp = requestWithContentType(t, http.MethodPatch, url, "application/merge-patch+json", patch)
						assertStatus(t, resp, tc.wantStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						if tc.wantError {
							resp.Body.Close()
							_, after := fetchObjectJSON(t, resource.object(base, name))
							if after != before {
								t.Fatalf("failed merge patch changed stored object: before=%s after=%s", before, after)
							}
							return
						}
						resp.Body.Close()
						assertUnknownNotStored(t, base, resource.object(base, name), resource, true)
					})
				}
			})

			t.Run("strategic merge patch", func(t *testing.T) {
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						name := "strategic-" + tc.name
						resp := post(t, resource.collection(base), resource.body(name, false, false))
						assertStatus(t, resp, http.StatusCreated)
						resp.Body.Close()
						_, before := fetchObjectJSON(t, resource.object(base, name))
						url := resource.object(base, name)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						resp = strategicPatch(t, url, resource.mergePatch(true, true))
						assertStatus(t, resp, tc.wantStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						if tc.wantError {
							resp.Body.Close()
							_, after := fetchObjectJSON(t, resource.object(base, name))
							if after != before {
								t.Fatalf("failed strategic patch changed stored object: before=%s after=%s", before, after)
							}
							return
						}
						resp.Body.Close()
						assertUnknownNotStored(t, base, resource.object(base, name), resource, true)
					})
				}
			})

			t.Run("json patch", func(t *testing.T) {
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						name := "jsonpatch-" + tc.name
						resp := post(t, resource.collection(base), resource.body(name, false, false))
						assertStatus(t, resp, http.StatusCreated)
						resp.Body.Close()
						_, before := fetchObjectJSON(t, resource.object(base, name))
						url := resource.object(base, name)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						body, _ := json.Marshal(resource.jsonPatch(true))
						resp = requestWithContentType(t, http.MethodPatch, url, "application/json-patch+json", body)
						assertStatus(t, resp, tc.wantStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						if tc.wantError {
							resp.Body.Close()
							_, after := fetchObjectJSON(t, resource.object(base, name))
							if after != before {
								t.Fatalf("failed JSON patch changed stored object: before=%s after=%s", before, after)
							}
							return
						}
						resp.Body.Close()
						assertUnknownNotStored(t, base, resource.object(base, name), resource, true)
					})
				}
			})

			t.Run("apply", func(t *testing.T) {
				for _, tc := range modes {
					tc := tc
					t.Run(tc.name, func(t *testing.T) {
						newName := "apply-new-" + tc.name
						applyBody, err := yaml.Marshal(resource.body(newName, true, true))
						if err != nil {
							t.Fatal(err)
						}
						url := resource.object(base, newName)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						createStatus := http.StatusCreated
						if tc.wantError {
							createStatus = http.StatusBadRequest
						}
						resp := applyPatch(t, url, string(applyBody))
						assertStatus(t, resp, createStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						resp.Body.Close()
						if tc.wantError {
							resp = get(t, resource.object(base, newName))
							assertStatus(t, resp, http.StatusNotFound)
							resp.Body.Close()
						} else {
							assertUnknownNotStored(t, base, resource.object(base, newName), resource, true)
						}

						existingName := "apply-update-" + tc.name
						resp = post(t, resource.collection(base), resource.body(existingName, false, false))
						assertStatus(t, resp, http.StatusCreated)
						resp.Body.Close()
						_, before := fetchObjectJSON(t, resource.object(base, existingName))
						updateBody, err := yaml.Marshal(resource.body(existingName, true, true))
						if err != nil {
							t.Fatal(err)
						}
						url = resource.object(base, existingName)
						if tc.query != "" || tc.name == "missing" {
							url = withQuery(url, tc.query)
						}
						updateStatus := http.StatusOK
						if tc.wantError {
							updateStatus = http.StatusBadRequest
						}
						resp = applyPatch(t, url, string(updateBody))
						assertStatus(t, resp, updateStatus)
						if tc.wantWarn {
							assertFieldValidationWarning(t, resp, resource.unknownField)
						} else {
							assertNoFieldValidationWarning(t, resp)
						}
						resp.Body.Close()
						if tc.wantError {
							_, after := fetchObjectJSON(t, resource.object(base, existingName))
							if after != before {
								t.Fatalf("failed apply update changed stored object: before=%s after=%s", before, after)
							}
						} else {
							assertUnknownNotStored(t, base, resource.object(base, existingName), resource, true)
						}
					})
				}
			})
		})
	}
}

func statusMessageOrBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	var status struct {
		Message string `json:"message"`
	}
	data, _ := json.Marshal(nil)
	_ = data
	if err := json.NewDecoder(resp.Body).Decode(&status); err == nil && status.Message != "" {
		return status.Message
	}
	return ""
}

func TestFieldValidationDuplicateFieldStrict(t *testing.T) {
	ts, _ := newFieldValidationServer(t)
	body := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"dup","namespace":"default"},"data":{"k":"a","k":"b"}}`
	resp := requestWithContentType(t, http.MethodPost,
		withQuery(ts.URL+"/api/v1/namespaces/default/configmaps", "Strict"),
		"application/json", []byte(body))
	assertStatus(t, resp, http.StatusBadRequest)
	message := statusMessage(t, resp)
	if !strings.Contains(message, `strict decoding error: duplicate field "data.k"`) {
		t.Fatalf("message = %q", message)
	}
	resp = get(t, ts.URL+"/api/v1/namespaces/default/configmaps/dup")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = requestWithContentType(t, http.MethodPost,
		withQuery(ts.URL+"/api/v1/namespaces/default/configmaps", "Warn"),
		"application/json", []byte(body))
	assertStatus(t, resp, http.StatusCreated)
	warnings := strings.Join(warningValues(resp), "\n")
	if !strings.Contains(warnings, `duplicate field \"data.k\"`) {
		t.Fatalf("Warning = %q, want duplicate field", warnings)
	}
	resp.Body.Close()
}

func customFieldValidationCRD() map[string]interface{} {
	body := customCRDBody(nil)
	version := body["spec"].(map[string]interface{})["versions"].([]interface{})[0].(map[string]interface{})
	version["schema"] = map[string]interface{}{
		"openAPIV3Schema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"spec": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"size": map[string]interface{}{"type": "string"},
						"items": map[string]interface{}{
							"type": "array",
							"items": map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"name": map[string]interface{}{"type": "string"},
								},
							},
						},
						"free": map[string]interface{}{
							"type":                                 "object",
							"x-kubernetes-preserve-unknown-fields": true,
						},
						"extra": map[string]interface{}{
							"type":                 "object",
							"additionalProperties": true,
						},
					},
				},
				"status": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"state": map[string]interface{}{"type": "string"},
					},
				},
			},
		},
	}
	return body
}

func customFieldValidationBody(name string, changed bool) map[string]interface{} {
	spec := map[string]interface{}{
		"size": "big",
		"items": []interface{}{
			map[string]interface{}{"name": "ok", "bad": "drop"},
		},
		"unknown": "drop",
		"free":    map[string]interface{}{"anything": "keep"},
		"extra":   map[string]interface{}{"also": "keep"},
	}
	if changed {
		spec["size"] = "changed"
	}
	metadata := map[string]interface{}{"name": name, "namespace": "default", "lable": "typo"}
	return map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       customKind,
		"metadata":   metadata,
		"spec":       spec,
	}
}

func TestCustomResourceFieldValidationPruning(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customFieldValidationCRD())
	waitCustomCRDEstablished(t, ts, customCRD)

	// Warn on create: unknown fields are reported and pruned; preserved fields stay.
	url := withQuery(customResourceURL(ts, "default"), "Warn")
	resp := post(t, url, customFieldValidationBody("warn", false))
	assertStatus(t, resp, http.StatusCreated)
	warnings := strings.Join(warningValues(resp), "\n")
	for _, want := range []string{
		`unknown field \"metadata.lable\"`,
		`unknown field \"spec.items[0].bad\"`,
		`unknown field \"spec.unknown\"`,
	} {
		if !strings.Contains(warnings, want) {
			t.Fatalf("Warning = %q, want %s", warnings, want)
		}
	}
	created := decodeBody(t, resp)
	spec := created["spec"].(map[string]interface{})
	if _, ok := spec["unknown"]; ok {
		t.Fatalf("unknown field was stored: %v", spec)
	}
	item := spec["items"].([]interface{})[0].(map[string]interface{})
	if _, ok := item["bad"]; ok {
		t.Fatalf("unknown nested field was stored: %v", item)
	}
	if spec["free"].(map[string]interface{})["anything"] != "keep" {
		t.Fatalf("preserved field was pruned: %v", spec["free"])
	}
	if spec["extra"].(map[string]interface{})["also"] != "keep" {
		t.Fatalf("additionalProperties field was pruned: %v", spec["extra"])
	}
	meta := created["metadata"].(map[string]interface{})
	if _, ok := meta["lable"]; ok {
		t.Fatalf("metadata typo was stored: %v", meta)
	}
	if meta["name"] != "warn" {
		t.Fatalf("metadata.name = %v", meta["name"])
	}

	// Strict rejects and stores nothing.
	strictURL := withQuery(customResourceURL(ts, "default"), "Strict")
	resp = post(t, strictURL, customFieldValidationBody("strict", false))
	assertStatus(t, resp, http.StatusBadRequest)
	message := statusMessage(t, resp)
	if !strings.Contains(message, `Widget in version "v1alpha1" cannot be handled as a Widget: strict decoding error:`) ||
		!strings.Contains(message, `unknown field "metadata.lable"`) ||
		!strings.Contains(message, `unknown field "spec.unknown"`) {
		t.Fatalf("message = %q", message)
	}
	resp = get(t, customObjectURL(ts, "default", "strict"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// Ignore prunes silently.
	resp = post(t, withQuery(customResourceURL(ts, "default"), "Ignore"), customFieldValidationBody("ignore", false))
	assertStatus(t, resp, http.StatusCreated)
	assertNoFieldValidationWarning(t, resp)
	ignored := decodeBody(t, resp)
	if _, ok := ignored["spec"].(map[string]interface{})["unknown"]; ok {
		t.Fatalf("Ignore stored unknown field: %v", ignored["spec"])
	}

	// Update rejects unknown fields with Strict.
	existingURL := customObjectURL(ts, "default", "warn")
	_, before := fetchObjectJSON(t, existingURL)
	resp = do(t, http.MethodPut, withQuery(existingURL, "Strict"), customFieldValidationBody("warn", true))
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
	_, after := fetchObjectJSON(t, existingURL)
	if after != before {
		t.Fatalf("strict update changed stored object: before=%s after=%s", before, after)
	}

	// Merge patch warns and prunes the added unknown field.
	resp = requestWithContentType(t, http.MethodPatch, withQuery(existingURL, "Warn"),
		"application/merge-patch+json", []byte(`{"spec":{"patched":"drop"}}`))
	assertStatus(t, resp, http.StatusOK)
	warnings = strings.Join(warningValues(resp), "\n")
	if !strings.Contains(warnings, `unknown field \"spec.patched\"`) {
		t.Fatalf("patch Warning = %q", warnings)
	}
	patched := decodeBody(t, resp)
	if _, ok := patched["spec"].(map[string]interface{})["patched"]; ok {
		t.Fatalf("patch stored unknown field: %v", patched["spec"])
	}

	// Apply reaches custom resources too.
	applyURL := withQuery(customObjectURL(ts, "default", "applied"), "Warn")
	applyBody, err := yaml.Marshal(map[string]interface{}{
		"apiVersion": customGroup + "/" + customVersion,
		"kind":       customKind,
		"metadata":   map[string]interface{}{"name": "applied", "namespace": "default"},
		"spec":       map[string]interface{}{"size": "small", "unknown": "drop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp = applyPatch(t, applyURL, string(applyBody))
	assertStatus(t, resp, http.StatusCreated)
	warnings = strings.Join(warningValues(resp), "\n")
	if !strings.Contains(warnings, `unknown field \"spec.unknown\"`) {
		t.Fatalf("apply Warning = %q", warnings)
	}
	appliedObj := decodeBody(t, resp)
	if _, ok := appliedObj["spec"].(map[string]interface{})["unknown"]; ok {
		t.Fatalf("apply stored unknown field: %v", appliedObj["spec"])
	}
}

func TestCustomResourceDuplicateFieldValidation(t *testing.T) {
	ts, _ := newCustomTestServer(t, t.TempDir())
	createCustomCRD(t, ts, customFieldValidationCRD())
	waitCustomCRDEstablished(t, ts, customCRD)
	body := `{"apiVersion":"` + customGroup + `/` + customVersion + `","kind":"Widget","metadata":{"name":"dup","namespace":"default"},"spec":{"size":"a","size":"b"}}`
	resp := requestWithContentType(t, http.MethodPost,
		withQuery(customResourceURL(ts, "default"), "Strict"),
		"application/json", []byte(body))
	assertStatus(t, resp, http.StatusBadRequest)
	message := statusMessage(t, resp)
	if !strings.Contains(message, `strict decoding error: duplicate field "spec.size"`) {
		t.Fatalf("message = %q", message)
	}
	resp = get(t, customObjectURL(ts, "default", "dup"))
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = requestWithContentType(t, http.MethodPost,
		withQuery(customResourceURL(ts, "default"), "Warn"),
		"application/json", []byte(body))
	assertStatus(t, resp, http.StatusCreated)
	warnings := strings.Join(warningValues(resp), "\n")
	if !strings.Contains(warnings, `duplicate field \"spec.size\"`) {
		t.Fatalf("Warning = %q", warnings)
	}
	resp.Body.Close()
}
