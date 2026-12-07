package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openapi_v2 "github.com/google/gnostic-models/openapiv2"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	openAPITestGroup   = "widgets.example.com"
	openAPITestVersion = "v1alpha1"
	openAPITestKind    = "Widget"
	openAPITestName    = "com.example.widgets.v1alpha1.Widget"
	openAPITestList    = openAPITestName + "List"
)

type openAPITestDocument struct {
	Definitions map[string]map[string]interface{} `json:"definitions"`
}

func openAPITestCRD() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": "widgets.widgets.example.com"},
		"spec": map[string]interface{}{
			"group": openAPITestGroup,
			"scope": "Namespaced",
			"names": map[string]interface{}{
				"plural":   "widgets",
				"singular": "widget",
				"kind":     openAPITestKind,
				"listKind": openAPITestKind + "List",
			},
			"versions": []interface{}{
				map[string]interface{}{
					"name":    openAPITestVersion,
					"served":  true,
					"storage": true,
					"schema": map[string]interface{}{
						"openAPIV3Schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"extra": map[string]interface{}{
									"type":                                 "object",
									"x-kubernetes-preserve-unknown-fields": true,
									"properties": map[string]interface{}{
										"hidden": map[string]interface{}{"type": "string"},
									},
								},
								"spec": map[string]interface{}{
									"type": "object",
									"properties": map[string]interface{}{
										"mode": map[string]interface{}{
											"type":     "string",
											"enum":     []interface{}{"fast", "safe"},
											"nullable": true,
										},
										"count": map[string]interface{}{
											"anyOf": []interface{}{
												map[string]interface{}{"type": "integer"},
												map[string]interface{}{"type": "string"},
											},
										},
										"nested": map[string]interface{}{
											"type": "object",
											"properties": map[string]interface{}{
												"enabled": map[string]interface{}{"type": "boolean"},
											},
										},
									},
								},
							},
						},
					},
				},
				map[string]interface{}{
					"name":    "v1beta1",
					"served":  false,
					"storage": false,
					"schema": map[string]interface{}{
						"openAPIV3Schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"spec": map[string]interface{}{
									"type":        "string",
									"x-unused":    true,
									"description": "the unserved version must not be published",
								},
							},
						},
					},
				},
			},
		},
	}}
}

func openAPITestRequest(t *testing.T, srv *Server, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/openapi/v2", nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	srv.handleOpenAPIv2(rec, req)
	return rec
}

func decodeOpenAPITestDocument(t *testing.T, rec *httptest.ResponseRecorder) openAPITestDocument {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d: %s", rec.Code, rec.Body.String())
	}
	var document openAPITestDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	return document
}

func openAPITestGVK(t *testing.T, definition map[string]interface{}) map[string]interface{} {
	t.Helper()
	gvks, _ := definition["x-kubernetes-group-version-kind"].([]interface{})
	if len(gvks) != 1 {
		t.Fatalf("x-kubernetes-group-version-kind = %v", definition["x-kubernetes-group-version-kind"])
	}
	entry, _ := gvks[0].(map[string]interface{})
	return entry
}

func TestOpenAPIV2IncludesInstalledCRD(t *testing.T) {
	srv, _ := newReviewServer(t)

	rec := openAPITestRequest(t, srv, "")
	if rec.Body.String() != openapiV2Schema {
		t.Fatal("document without user CRDs is not the embedded document")
	}
	if srv.openapi.builds != 1 {
		t.Fatalf("builds = %d, want 1", srv.openapi.builds)
	}
	second := openAPITestRequest(t, srv, "")
	if srv.openapi.builds != 1 {
		t.Fatalf("unchanged request rebuilt the document: builds = %d", srv.openapi.builds)
	}
	if second.Body.String() != rec.Body.String() {
		t.Fatal("unchanged request returned different bytes")
	}

	if _, err := srv.config.CRStore.CreateCRD(openAPITestCRD()); err != nil {
		t.Fatalf("CreateCRD: %v", err)
	}
	document := decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	if srv.openapi.builds != 2 {
		t.Fatalf("builds after CRD install = %d, want 2", srv.openapi.builds)
	}

	definition := document.Definitions[openAPITestName]
	if definition == nil {
		t.Fatalf("missing %s in %v", openAPITestName, definitionNames(document))
	}
	if _, ok := document.Definitions["com.example.widgets.v1beta1.Widget"]; ok {
		t.Fatal("unserved version was published")
	}
	if gvk := openAPITestGVK(t, definition); gvk["group"] != openAPITestGroup || gvk["version"] != openAPITestVersion || gvk["kind"] != openAPITestKind {
		t.Fatalf("gvk = %v", gvk)
	}
	properties, _ := definition["properties"].(map[string]interface{})
	if got := properties["metadata"].(map[string]interface{})["$ref"]; got != "#/definitions/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta" {
		t.Fatalf("metadata = %v", properties["metadata"])
	}
	if got := properties["apiVersion"].(map[string]interface{})["type"]; got != "string" {
		t.Fatalf("apiVersion = %v", properties["apiVersion"])
	}
	if got := properties["kind"].(map[string]interface{})["type"]; got != "string" {
		t.Fatalf("kind = %v", properties["kind"])
	}
	raw, err := json.Marshal(definition)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"anyOf", "nullable"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("%s survived sanitization: %s", forbidden, raw)
		}
	}
	for _, wanted := range []string{"enum", "x-kubernetes-preserve-unknown-fields", `"enabled"`} {
		if !strings.Contains(string(raw), wanted) {
			t.Errorf("%s was dropped: %s", wanted, raw)
		}
	}
	// A node that preserves unknown fields is published open, as Kubernetes
	// does: kubectl's client-side validation would otherwise reject every
	// member it does not list.
	if strings.Contains(string(raw), `"hidden"`) {
		t.Errorf("properties of a preserve-unknown-fields node were published: %s", raw)
	}

	list := document.Definitions[openAPITestList]
	if list == nil {
		t.Fatalf("missing %s", openAPITestList)
	}
	if gvk := openAPITestGVK(t, list); gvk["group"] != openAPITestGroup || gvk["version"] != openAPITestVersion || gvk["kind"] != openAPITestKind+"List" {
		t.Fatalf("list gvk = %v", gvk)
	}
	listProperties, _ := list["properties"].(map[string]interface{})
	items, _ := listProperties["items"].(map[string]interface{})
	itemSchema, _ := items["items"].(map[string]interface{})
	if itemSchema["$ref"] != "#/definitions/"+openAPITestName {
		t.Fatalf("list items = %v", items["items"])
	}

	// Custom resource writes change the store resourceVersion but not the CRD
	// set, so they must not rebuild the schema.
	object := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": openAPITestGroup + "/" + openAPITestVersion,
		"kind":       openAPITestKind,
		"metadata":   map[string]interface{}{"name": "demo", "namespace": "default"},
	}}
	if _, err := srv.config.CRStore.CreateObject(openAPITestGroup, "widgets", object); err != nil {
		t.Fatalf("CreateObject: %v", err)
	}
	document = decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	if srv.openapi.builds != 2 {
		t.Fatalf("custom resource write rebuilt the document: builds = %d", srv.openapi.builds)
	}
	if document.Definitions[openAPITestName] == nil {
		t.Fatalf("%s disappeared after a custom resource write", openAPITestName)
	}

	pb := openAPITestRequest(t, srv, "application/com.github.proto-openapi.spec.v2.v1.0+protobuf")
	if pb.Code != http.StatusOK {
		t.Fatalf("protobuf status = %d: %s", pb.Code, pb.Body.String())
	}
	var protobufDocument openapi_v2.Document
	if err := proto.Unmarshal(pb.Body.Bytes(), &protobufDocument); err != nil {
		t.Fatalf("parse protobuf OpenAPI document: %v", err)
	}
	protobufDefinitions := map[string]bool{}
	for _, definition := range protobufDocument.GetDefinitions().GetAdditionalProperties() {
		protobufDefinitions[definition.GetName()] = true
	}
	if !protobufDefinitions[openAPITestName] {
		t.Fatalf("protobuf document is missing %s", openAPITestName)
	}
	if !protobufDefinitions[openAPITestList] {
		t.Fatalf("protobuf document is missing %s", openAPITestList)
	}
	if protobufDefinitions["com.example.widgets.v1beta1.Widget"] {
		t.Fatal("protobuf document contains the unserved version")
	}
	if srv.openapi.builds != 2 {
		t.Fatalf("protobuf request rebuilt the document: builds = %d", srv.openapi.builds)
	}
}

func TestOpenAPIV2RemovesDeletedCRD(t *testing.T) {
	srv, _ := newReviewServer(t)
	if _, err := srv.config.CRStore.CreateCRD(openAPITestCRD()); err != nil {
		t.Fatalf("CreateCRD: %v", err)
	}
	document := decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	if document.Definitions[openAPITestName] == nil {
		t.Fatalf("missing %s after install", openAPITestName)
	}
	if srv.openapi.builds != 1 {
		t.Fatalf("builds = %d, want 1", srv.openapi.builds)
	}

	if _, err := srv.config.CRStore.DeleteCRD("widgets.widgets.example.com"); err != nil {
		t.Fatalf("DeleteCRD: %v", err)
	}
	document = decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	if document.Definitions[openAPITestName] != nil {
		t.Fatalf("%s survived CRD deletion", openAPITestName)
	}
	if srv.openapi.builds != 2 {
		t.Fatalf("builds after delete = %d, want 2", srv.openapi.builds)
	}
}

func TestOpenAPIV2SkipsUnestablishedCRD(t *testing.T) {
	srv, _ := newReviewServer(t)
	created, err := srv.config.CRStore.CreateCRD(openAPITestCRD())
	if err != nil {
		t.Fatalf("CreateCRD: %v", err)
	}
	status := map[string]interface{}{
		"conditions": []interface{}{
			map[string]interface{}{"type": "NamesAccepted", "status": "True"},
		},
	}
	if _, err := srv.config.CRStore.UpdateCRDStatus("widgets.widgets.example.com", status, created.GetResourceVersion()); err != nil {
		t.Fatalf("UpdateCRDStatus: %v", err)
	}
	document := decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	if document.Definitions[openAPITestName] != nil {
		t.Fatalf("unestablished CRD %s was published", openAPITestName)
	}
}

func TestOpenAPIV2ServesVersionWithoutSchema(t *testing.T) {
	srv, _ := newReviewServer(t)
	crd := openAPITestCRD()
	spec, _ := crd.Object["spec"].(map[string]interface{})
	spec["versions"] = []interface{}{
		map[string]interface{}{"name": "v1", "served": true, "storage": true},
	}
	if _, err := srv.config.CRStore.CreateCRD(crd); err != nil {
		t.Fatalf("CreateCRD: %v", err)
	}
	document := decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	definition := document.Definitions["com.example.widgets.v1.Widget"]
	if definition == nil {
		t.Fatal("served version without a schema was not published")
	}
	if definition["type"] != "object" || definition["x-kubernetes-preserve-unknown-fields"] != true {
		t.Fatalf("fallback schema = %v", definition)
	}
	if gvk := openAPITestGVK(t, definition); gvk["group"] != openAPITestGroup || gvk["version"] != "v1" || gvk["kind"] != openAPITestKind {
		t.Fatalf("gvk = %v", gvk)
	}
	properties, _ := definition["properties"].(map[string]interface{})
	if got := properties["metadata"].(map[string]interface{})["$ref"]; got != "#/definitions/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta" {
		t.Fatalf("metadata = %v", properties["metadata"])
	}
}

func TestOpenAPIV2KeepsBuiltinDefinitions(t *testing.T) {
	srv, _ := newReviewServer(t)
	document := decodeOpenAPITestDocument(t, openAPITestRequest(t, srv, ""))
	for _, name := range []string{
		"io.traefik.v1alpha1.IngressRouteTCP",
		"io.traefik.v1alpha1.Middleware",
		"io.traefik.v1alpha1.TLSOption",
		"io.k8s.apiextensions-apiserver.pkg.apis.apiextensions.v1.CustomResourceDefinition",
	} {
		if document.Definitions[name] == nil {
			t.Errorf("missing built-in definition %s", name)
		}
	}
	var embedded openAPITestDocument
	if err := json.Unmarshal([]byte(openapiV2Schema), &embedded); err != nil {
		t.Fatal(err)
	}
	if len(document.Definitions) != len(embedded.Definitions) {
		t.Fatalf("definitions = %d, want the embedded %d (no duplicates)", len(document.Definitions), len(embedded.Definitions))
	}
}

func definitionNames(document openAPITestDocument) []string {
	names := make([]string, 0, len(document.Definitions))
	for name := range document.Definitions {
		names = append(names, name)
	}
	return names
}
