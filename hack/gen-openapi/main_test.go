package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tinySwagger has one served kind (Pod), its list kind, a $ref closure, the
// three extra definitions and an unrelated kind with its own child schema.
const tinySwagger = `{
  "swagger": "2.0",
  "info": {"title": "upstream", "version": "v9"},
  "paths": {"/ignored": {}},
  "definitions": {
    "io.k8s.api.core.v1.Pod": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "", "version": "v1", "kind": "Pod"}],
      "properties": {
        "metadata": {"$ref": "#/definitions/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta"},
        "spec": {"$ref": "#/definitions/io.k8s.api.core.v1.PodSpec"}
      }
    },
    "io.k8s.api.core.v1.PodList": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "", "version": "v1", "kind": "PodList"}],
      "properties": {
        "items": {"type": "array", "items": {"$ref": "#/definitions/io.k8s.api.core.v1.Pod"}}
      }
    },
    "io.k8s.api.core.v1.PodSpec": {
      "type": "object",
      "properties": {
        "nodeName": {"type": "string"}
      }
    },
    "io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta": {
      "type": "object",
      "properties": {
        "name": {"type": "string"}
      }
    },
    "io.k8s.apimachinery.pkg.apis.meta.v1.Status": {"type": "object"},
    "io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions": {"type": "object"},
    "io.k8s.apimachinery.pkg.apis.meta.v1.Patch": {"type": "object"},
    "io.k8s.api.other.v1.Unrelated": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "other", "version": "v1", "kind": "Unrelated"}],
      "properties": {
        "child": {"$ref": "#/definitions/io.k8s.api.other.v1.UnrelatedChild"}
      }
    },
    "io.k8s.api.other.v1.UnrelatedChild": {"type": "object"}
  }
}`

func TestTrimSwagger(t *testing.T) {
	out, err := trimSwagger([]byte(tinySwagger))
	if err != nil {
		t.Fatalf("trimSwagger: %v", err)
	}

	var doc struct {
		Swagger string `json:"swagger"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths       map[string]interface{}            `json:"paths"`
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if doc.Swagger != "2.0" || doc.Info.Title != "q8s" || doc.Info.Version != openapiVersion {
		t.Fatalf("unexpected header: %+v", doc)
	}
	if len(doc.Paths) != 0 {
		t.Fatalf("paths should be empty, got %v", doc.Paths)
	}

	for _, name := range []string{
		"io.k8s.api.core.v1.Pod",
		"io.k8s.api.core.v1.PodList",
		"io.k8s.api.core.v1.PodSpec",
		"io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta",
		"io.k8s.apimachinery.pkg.apis.meta.v1.Status",
		"io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions",
		"io.k8s.apimachinery.pkg.apis.meta.v1.Patch",
	} {
		if _, ok := doc.Definitions[name]; !ok {
			t.Errorf("missing definition %q", name)
		}
	}
	for _, name := range []string{
		"io.k8s.api.other.v1.Unrelated",
		"io.k8s.api.other.v1.UnrelatedChild",
	} {
		if _, ok := doc.Definitions[name]; ok {
			t.Errorf("unrelated definition %q was kept", name)
		}
	}

	// Deterministic output: same input, same bytes.
	again, err := trimSwagger([]byte(tinySwagger))
	if err != nil {
		t.Fatalf("second trimSwagger: %v", err)
	}
	if string(out) != string(again) {
		t.Fatal("trimSwagger output is not deterministic")
	}
}

func TestTrimSwaggerMissingRef(t *testing.T) {
	bad := strings.Replace(tinySwagger,
		`"spec": {"$ref": "#/definitions/io.k8s.api.core.v1.PodSpec"}`,
		`"spec": {"$ref": "#/definitions/io.k8s.api.core.v1.DoesNotExist"}`, 1)
	if _, err := trimSwagger([]byte(bad)); err == nil {
		t.Fatal("expected an error for a dangling $ref")
	}
}

const tinyCRDs = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: ingressroutes.traefik.io
spec:
  group: traefik.io
  names:
    kind: IngressRoute
  versions:
  - name: v1alpha1
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: middlewares.traefik.io
spec:
  group: traefik.io
  names:
    kind: Middleware
  versions:
  - name: v1alpha1
    schema:
      openAPIV3Schema:
        type: object
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: ingressroutetcps.traefik.io
spec:
  group: traefik.io
  names:
    kind: IngressRouteTCP
  versions:
  - name: v1alpha1
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              routes:
                type: array
                items:
                  type: object
                  properties:
                    port:
                      anyOf:
                      - type: integer
                      - type: string
                      x-kubernetes-int-or-string: true
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: tlsoptions.traefik.io
spec:
  group: traefik.io
  names:
    kind: TLSOption
  versions:
  - name: v1alpha1
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              minVersion:
                type: string
`

func TestBuildCRDList(t *testing.T) {
	out, err := buildCRDList([]byte(tinyCRDs))
	if err != nil {
		t.Fatalf("buildCRDList: %v", err)
	}
	var list struct {
		APIVersion string                   `json:"apiVersion"`
		Kind       string                   `json:"kind"`
		Items      []map[string]interface{} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.APIVersion != "apiextensions.k8s.io/v1" || list.Kind != "CustomResourceDefinitionList" {
		t.Fatalf("unexpected type: %s %s", list.APIVersion, list.Kind)
	}
	if len(list.Items) != 3 {
		t.Fatalf("got %d items, want 3", len(list.Items))
	}
	names := []string{
		nestedString(list.Items[0], "metadata", "name"),
		nestedString(list.Items[1], "metadata", "name"),
		nestedString(list.Items[2], "metadata", "name"),
	}
	want := []string{"ingressroutetcps.traefik.io", "middlewares.traefik.io", "tlsoptions.traefik.io"}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("item %d = %q, want %q (items must be sorted)", i, names[i], want[i])
		}
	}
	if got := nestedString(list.Items[0], "spec", "names", "kind"); got != "IngressRouteTCP" {
		t.Fatalf("first item kind = %q", got)
	}
	if got := nestedString(list.Items[1], "spec", "names", "kind"); got != "Middleware" {
		t.Fatalf("second item kind = %q", got)
	}
	if got := nestedString(list.Items[2], "spec", "names", "kind"); got != "TLSOption" {
		t.Fatalf("third item kind = %q", got)
	}
}

func TestBuildCRDListMissing(t *testing.T) {
	if _, err := buildCRDList([]byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: middlewares.traefik.io
`)); err == nil {
		t.Fatal("expected an error when wanted CRDs are absent")
	}
}
func TestAddCRDDefinitions(t *testing.T) {
	trimmed := []byte(`{"swagger":"2.0","info":{"title":"q8s","version":"v1"},"paths":{},"definitions":{"x":{"type":"object"}}}`)
	out, err := addCRDDefinitions(trimmed, []byte(tinyCRDs))
	if err != nil {
		t.Fatalf("addCRDDefinitions: %v", err)
	}
	var doc struct {
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	for _, name := range []string{
		"io.traefik.v1alpha1.Middleware",
		"io.traefik.v1alpha1.MiddlewareList",
		"io.traefik.v1alpha1.IngressRouteTCP",
		"io.traefik.v1alpha1.IngressRouteTCPList",
		"io.traefik.v1alpha1.TLSOption",
		"io.traefik.v1alpha1.TLSOptionList",
	} {
		if _, ok := doc.Definitions[name]; !ok {
			t.Errorf("missing definition %q", name)
		}
	}
	raw, err := json.Marshal(doc.Definitions["io.traefik.v1alpha1.IngressRouteTCP"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "anyOf") {
		t.Fatalf("anyOf survived sanitization: %s", raw)
	}
	if !strings.Contains(string(raw), "x-kubernetes-int-or-string") {
		t.Fatalf("int-or-string marker was dropped: %s", raw)
	}
}

func TestAddCRDDefinitionsFromList(t *testing.T) {
	trimmed := []byte(`{"swagger":"2.0","info":{"title":"q8s","version":"v1"},"paths":{},"definitions":{"x":{"type":"object"}}}`)
	list, err := buildCRDList([]byte(tinyCRDs))
	if err != nil {
		t.Fatalf("buildCRDList: %v", err)
	}
	out, err := addCRDDefinitionsFromList(trimmed, list)
	if err != nil {
		t.Fatalf("addCRDDefinitionsFromList: %v", err)
	}
	var doc struct {
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	for _, name := range []string{
		"io.traefik.v1alpha1.Middleware",
		"io.traefik.v1alpha1.MiddlewareList",
		"io.traefik.v1alpha1.IngressRouteTCP",
		"io.traefik.v1alpha1.IngressRouteTCPList",
		"io.traefik.v1alpha1.TLSOption",
		"io.traefik.v1alpha1.TLSOptionList",
	} {
		if _, ok := doc.Definitions[name]; !ok {
			t.Errorf("missing definition %q", name)
		}
	}
}

// tinyOpenAPIV3 has one served kind (Pod), its list kind, a $ref closure, the
// three special definitions and an unrelated kind with its own child schema.
const tinyOpenAPIV3 = `{
  "openapi": "3.0.0",
  "info": {"title": "Kubernetes", "version": "unversioned"},
  "paths": {"/ignored": {}},
  "components": {
    "schemas": {
      "io.k8s.api.core.v1.Pod": {
        "type": "object",
        "x-kubernetes-group-version-kind": [{"group": "", "version": "v1", "kind": "Pod"}],
        "properties": {
          "metadata": {"$ref": "#/components/schemas/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta"},
          "spec": {"$ref": "#/components/schemas/io.k8s.api.core.v1.PodSpec"}
        }
      },
      "io.k8s.api.core.v1.PodList": {
        "type": "object",
        "x-kubernetes-group-version-kind": [{"group": "", "version": "v1", "kind": "PodList"}],
        "properties": {
          "items": {"type": "array", "items": {"$ref": "#/components/schemas/io.k8s.api.core.v1.Pod"}}
        }
      },
      "io.k8s.api.core.v1.PodSpec": {
        "type": "object",
        "properties": {
          "nodeName": {"type": "string"}
        }
      },
      "io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta": {
        "type": "object",
        "properties": {
          "name": {"type": "string"}
        }
      },
      "io.k8s.apimachinery.pkg.apis.meta.v1.Status": {"type": "object"},
      "io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions": {"type": "object"},
      "io.k8s.apimachinery.pkg.apis.meta.v1.Patch": {"type": "object"},
      "io.k8s.api.other.v1.Unrelated": {
        "type": "object",
        "x-kubernetes-group-version-kind": [{"group": "other", "version": "v1", "kind": "Unrelated"}],
        "properties": {
          "child": {"$ref": "#/components/schemas/io.k8s.api.other.v1.UnrelatedChild"}
        }
      },
      "io.k8s.api.other.v1.UnrelatedChild": {"type": "object"}
    }
  }
}`

func TestTrimOpenAPIV3(t *testing.T) {
	out, hasKind, err := trimOpenAPIV3([]byte(tinyOpenAPIV3))
	if err != nil {
		t.Fatalf("trimOpenAPIV3: %v", err)
	}
	if !hasKind {
		t.Fatal("trimOpenAPIV3 reported no served kind")
	}
	var doc struct {
		OpenAPI    string                 `json:"openapi"`
		Paths      map[string]interface{} `json:"paths"`
		Components struct {
			Schemas map[string]map[string]interface{} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if doc.OpenAPI != "3.0.0" {
		t.Fatalf("openapi = %q, want 3.0.0", doc.OpenAPI)
	}
	if len(doc.Paths) != 0 {
		t.Fatalf("paths should be empty, got %v", doc.Paths)
	}
	for _, name := range []string{
		"io.k8s.api.core.v1.Pod",
		"io.k8s.api.core.v1.PodList",
		"io.k8s.api.core.v1.PodSpec",
		"io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta",
		"io.k8s.apimachinery.pkg.apis.meta.v1.Status",
		"io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions",
		"io.k8s.apimachinery.pkg.apis.meta.v1.Patch",
	} {
		if _, ok := doc.Components.Schemas[name]; !ok {
			t.Errorf("missing schema %q", name)
		}
	}
	for _, name := range []string{
		"io.k8s.api.other.v1.Unrelated",
		"io.k8s.api.other.v1.UnrelatedChild",
	} {
		if _, ok := doc.Components.Schemas[name]; ok {
			t.Errorf("unrelated schema %q was kept", name)
		}
	}
	again, _, err := trimOpenAPIV3([]byte(tinyOpenAPIV3))
	if err != nil {
		t.Fatalf("second trimOpenAPIV3: %v", err)
	}
	if string(out) != string(again) {
		t.Fatal("trimOpenAPIV3 output is not deterministic")
	}
}

func TestTrimOpenAPIV3OmitsDocumentWithoutKinds(t *testing.T) {
	onlyUnrelated := `{
	  "openapi": "3.0.0",
	  "info": {"title": "Kubernetes", "version": "unversioned"},
	  "paths": {},
	  "components": {"schemas": {
	    "io.k8s.api.other.v1.Unrelated": {
	      "type": "object",
	      "x-kubernetes-group-version-kind": [{"group": "other", "version": "v1", "kind": "Unrelated"}]
	    }
	  }}
	}`
	out, hasKind, err := trimOpenAPIV3([]byte(onlyUnrelated))
	if err != nil {
		t.Fatalf("trimOpenAPIV3: %v", err)
	}
	if hasKind || out != nil {
		t.Fatalf("document without served kinds was kept: hasKind=%v out=%s", hasKind, out)
	}
}

func TestTrimOpenAPIV3MissingRef(t *testing.T) {
	bad := strings.Replace(tinyOpenAPIV3,
		`"spec": {"$ref": "#/components/schemas/io.k8s.api.core.v1.PodSpec"}`,
		`"spec": {"$ref": "#/components/schemas/io.k8s.api.core.v1.DoesNotExist"}`, 1)
	if _, _, err := trimOpenAPIV3([]byte(bad)); err == nil {
		t.Fatal("expected an error for a dangling $ref")
	}
}

func TestBuildV3Documents(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "api__v1_openapi.json"), []byte(tinyOpenAPIV3), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apis__other.example.com__v1_openapi.json"), []byte(`{
	  "openapi": "3.0.0",
	  "info": {"title": "Kubernetes", "version": "unversioned"},
	  "paths": {},
	  "components": {"schemas": {
	    "io.k8s.api.other.v1.Unrelated": {
	      "type": "object",
	      "x-kubernetes-group-version-kind": [{"group": "other.example.com", "version": "v1", "kind": "Unrelated"}]
	    }
	  }}
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := buildV3Documents(dir)
	if err != nil {
		t.Fatalf("buildV3Documents: %v", err)
	}
	var docs map[string]map[string]interface{}
	if err := json.Unmarshal(out, &docs); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if _, ok := docs["api/v1"]; !ok {
		t.Fatal("missing api/v1 document")
	}
	if _, ok := docs["apis/other.example.com/v1"]; ok {
		t.Fatal("group-version with no served kind was included")
	}
	if len(docs) != 1 {
		t.Fatalf("documents = %v, want only api/v1", docs)
	}
}

const openAPIV3WithPaths = `{
  "openapi": "3.0.0",
  "info": {"title": "Kubernetes", "version": "unversioned"},
  "paths": {
    "/api/v1/namespaces/{namespace}/pods/{name}": {
      "parameters": [
        {"in": "path", "name": "name", "required": true, "schema": {"type": "string"}}
      ],
      "get": {
        "description": "read the specified Pod",
        "operationId": "readCoreV1NamespacedPod",
        "responses": {"200": {"description": "OK"}},
        "tags": ["core_v1"],
        "x-kubernetes-action": "get",
        "x-kubernetes-group-version-kind": {"group": "", "version": "v1", "kind": "Pod"}
      },
      "patch": {
        "description": "partially update the specified Pod",
        "operationId": "patchCoreV1NamespacedPod",
        "parameters": [
          {"in": "query", "name": "fieldValidation", "schema": {"type": "string"}},
          {"in": "query", "name": "labelSelector", "schema": {"type": "string"}},
          {"in": "path", "name": "name", "required": true, "schema": {"type": "string"}}
        ],
        "responses": {"200": {"description": "OK"}},
        "tags": ["core_v1"],
        "x-kubernetes-action": "patch",
        "x-kubernetes-group-version-kind": {"group": "", "version": "v1", "kind": "Pod"}
      }
    },
    "/api/v1/watch/pods": {
      "get": {
        "x-kubernetes-action": "watchlist",
        "x-kubernetes-group-version-kind": {"group": "", "version": "v1", "kind": "Pod"}
      }
    },
    "/api/v1/namespaces/{namespace}/pods/{name}/status": {
      "get": {
        "x-kubernetes-action": "get",
        "x-kubernetes-group-version-kind": {"group": "", "version": "v1", "kind": "Pod"}
      }
    },
    "/apis/other.example.com/v1/others": {
      "get": {
        "x-kubernetes-action": "list",
        "x-kubernetes-group-version-kind": {"group": "other.example.com", "version": "v1", "kind": "Other"}
      }
    }
  },
  "components": {
    "schemas": {
      "io.k8s.api.core.v1.Pod": {
        "type": "object",
        "x-kubernetes-group-version-kind": [{"group": "", "version": "v1", "kind": "Pod"}]
      }
    }
  }
}`

func TestTrimOpenAPIV3Paths(t *testing.T) {
	out, hasKind, err := trimOpenAPIV3([]byte(openAPIV3WithPaths))
	if err != nil {
		t.Fatalf("trimOpenAPIV3: %v", err)
	}
	if !hasKind {
		t.Fatal("trimOpenAPIV3 reported no served kind")
	}
	var doc struct {
		Paths map[string]map[string]map[string]interface{} `json:"paths"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if len(doc.Paths) != 1 {
		t.Fatalf("paths = %v, want only the Pod item path", doc.Paths)
	}
	const podPath = "/api/v1/namespaces/{namespace}/pods/{name}"
	item, ok := doc.Paths[podPath]
	if !ok {
		t.Fatalf("missing kept path %s", podPath)
	}
	for _, dropped := range []string{
		"/api/v1/watch/pods",
		"/api/v1/namespaces/{namespace}/pods/{name}/status",
		"/apis/other.example.com/v1/others",
	} {
		if _, ok := doc.Paths[dropped]; ok {
			t.Errorf("path %s was kept", dropped)
		}
	}
	if _, ok := item["parameters"]; ok {
		t.Fatal("path-level parameters were kept")
	}
	get := item["get"]
	if len(get) != 2 {
		t.Fatalf("get operation has keys %v, want only the two x- fields", get)
	}
	if get["x-kubernetes-action"] != "get" {
		t.Errorf("get x-kubernetes-action = %v", get["x-kubernetes-action"])
	}
	gvk, _ := get["x-kubernetes-group-version-kind"].(map[string]interface{})
	if gvk["group"] != "" || gvk["version"] != "v1" || gvk["kind"] != "Pod" {
		t.Errorf("get gvk = %v", gvk)
	}
	if _, ok := item["patch"]["parameters"]; ok {
		t.Fatal("non-allowlisted query parameters were kept")
	}

	old := keptQueryParams
	keptQueryParams = map[string]bool{"fieldValidation": true}
	defer func() { keptQueryParams = old }()
	out, hasKind, err = trimOpenAPIV3([]byte(openAPIV3WithPaths))
	if err != nil || !hasKind {
		t.Fatalf("second trimOpenAPIV3: hasKind=%v err=%v", hasKind, err)
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode second output: %v", err)
	}
	params, ok := doc.Paths[podPath]["patch"]["parameters"].([]interface{})
	if !ok {
		t.Fatalf("allowlisted parameter missing: %v", doc.Paths[podPath]["patch"])
	}
	if len(params) != 1 {
		t.Fatalf("parameters = %v, want only fieldValidation", params)
	}
	param, _ := params[0].(map[string]interface{})
	if param["name"] != "fieldValidation" {
		t.Fatalf("kept parameter = %v, want fieldValidation", param)
	}
}
