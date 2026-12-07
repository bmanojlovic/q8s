package openapiv2

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDefinitionName(t *testing.T) {
	if got, want := DefinitionName("widgets.example.com", "v1alpha1", "Widget"), "com.example.widgets.v1alpha1.Widget"; got != want {
		t.Fatalf("DefinitionName = %q, want %q", got, want)
	}
}

func TestAddSanitizesAndAddsTypeMeta(t *testing.T) {
	crd := map[string]interface{}{
		"spec": map[string]interface{}{
			"versions": []interface{}{
				map[string]interface{}{
					"name":   "v1alpha1",
					"served": true,
					"schema": map[string]interface{}{
						"openAPIV3Schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"spec": map[string]interface{}{
									"type":                                 "object",
									"x-kubernetes-preserve-unknown-fields": true,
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
									},
								},
							},
						},
					},
				},
				map[string]interface{}{"name": "v1beta1", "served": false},
			},
		},
	}
	versions := ServedVersions(crd)
	if len(versions) != 1 || versions[0].Name != "v1alpha1" {
		t.Fatalf("ServedVersions = %+v", versions)
	}
	defs := map[string]map[string]interface{}{}
	if err := Add(defs, "widgets.example.com", versions[0].Name, "Widget", versions[0].Schema, true); err != nil {
		t.Fatalf("Add: %v", err)
	}
	name := "com.example.widgets.v1alpha1.Widget"
	definition := defs[name]
	if definition == nil {
		t.Fatalf("missing %s in %v", name, keys(defs))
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
	for _, wanted := range []string{"enum", "x-kubernetes-preserve-unknown-fields"} {
		if !strings.Contains(string(raw), wanted) {
			t.Errorf("%s was dropped: %s", wanted, raw)
		}
	}
	properties, _ := definition["properties"].(map[string]interface{})
	if got := properties["metadata"].(map[string]interface{})["$ref"]; got != ObjectMetaRef {
		t.Errorf("metadata ref = %v, want %s", got, ObjectMetaRef)
	}
	if got := properties["apiVersion"].(map[string]interface{})["type"]; got != "string" {
		t.Errorf("apiVersion type = %v", got)
	}
	if list := defs[name+"List"]; list == nil {
		t.Fatalf("missing %sList", name)
	}
}

func TestAddWithoutSchema(t *testing.T) {
	defs := map[string]map[string]interface{}{}
	if err := Add(defs, "widgets.example.com", "v1", "Widget", nil, true); err != nil {
		t.Fatalf("Add: %v", err)
	}
	definition := defs["com.example.widgets.v1.Widget"]
	if definition["type"] != "object" || definition["x-kubernetes-preserve-unknown-fields"] != true {
		t.Fatalf("fallback schema = %v", definition)
	}
	gvks, _ := definition["x-kubernetes-group-version-kind"].([]interface{})
	if len(gvks) != 1 {
		t.Fatalf("gvks = %v", definition["x-kubernetes-group-version-kind"])
	}
}

func TestAddMatchesEmbeddedTraefikDefinitions(t *testing.T) {
	crdData, err := os.ReadFile(filepath.Join("..", "server", "crds.json"))
	if err != nil {
		t.Fatal(err)
	}
	openapiData, err := os.ReadFile(filepath.Join("..", "server", "openapi_v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]interface{} `json:"items"`
	}
	if err := json.Unmarshal(crdData, &list); err != nil {
		t.Fatal(err)
	}
	var document struct {
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(openapiData, &document); err != nil {
		t.Fatal(err)
	}

	defs := map[string]map[string]interface{}{}
	for _, crd := range list.Items {
		group := nestedString(crd, "spec", "group")
		kind := nestedString(crd, "spec", "names", "kind")
		for _, version := range ServedVersions(crd) {
			if version.Name == "" || version.Schema == nil {
				continue
			}
			if err := Add(defs, group, version.Name, kind, version.Schema, false); err != nil {
				t.Fatalf("Add %s: %v", nestedString(crd, "metadata", "name"), err)
			}
		}
	}

	wantNames := []string{
		"io.traefik.v1alpha1.IngressRouteTCP",
		"io.traefik.v1alpha1.IngressRouteTCPList",
		"io.traefik.v1alpha1.Middleware",
		"io.traefik.v1alpha1.MiddlewareList",
		"io.traefik.v1alpha1.TLSOption",
		"io.traefik.v1alpha1.TLSOptionList",
	}
	if len(defs) != len(wantNames) {
		t.Fatalf("got %d definitions %v, want %d", len(defs), keys(defs), len(wantNames))
	}
	for _, name := range wantNames {
		want, ok := document.Definitions[name]
		if !ok {
			t.Fatalf("embedded document is missing %s", name)
		}
		if !reflect.DeepEqual(defs[name], want) {
			t.Fatalf("definition %s differs from the embedded one\ngot:  %#v\nwant: %#v", name, defs[name], want)
		}
	}
}

func nestedString(obj map[string]interface{}, fields ...string) string {
	var current interface{} = obj
	for _, field := range fields {
		m, ok := current.(map[string]interface{})
		if !ok {
			return ""
		}
		current = m[field]
	}
	s, _ := current.(string)
	return s
}

func keys(defs map[string]map[string]interface{}) []string {
	out := make([]string, 0, len(defs))
	for name := range defs {
		out = append(out, name)
	}
	return out
}

func TestOpenForClientValidation(t *testing.T) {
	root := map[string]interface{}{"type": "object", "x-kubernetes-preserve-unknown-fields": true,
		"properties": map[string]interface{}{"spec": map[string]interface{}{"type": "object"}}}
	if !OpenForClientValidation(root) {
		t.Fatal("root with preserve-unknown-fields must be reported open")
	}
	if _, ok := root["properties"]; ok {
		t.Fatalf("open root kept properties: %v", root)
	}

	nested := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"spec": map[string]interface{}{"type": "object", "required": []interface{}{"a"},
			"x-kubernetes-preserve-unknown-fields": true,
			"properties":                           map[string]interface{}{"a": map[string]interface{}{"type": "string"}}},
		"status": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"b": map[string]interface{}{"type": "string"}}},
	}}
	if OpenForClientValidation(nested) {
		t.Fatal("a closed root must not be reported open")
	}
	props := nested["properties"].(map[string]interface{})
	spec := props["spec"].(map[string]interface{})
	if _, ok := spec["properties"]; ok {
		t.Fatalf("open spec kept properties: %v", spec)
	}
	if _, ok := spec["required"]; ok {
		t.Fatalf("open spec kept required: %v", spec)
	}
	if _, ok := props["status"].(map[string]interface{})["properties"]; !ok {
		t.Fatal("a closed node lost its properties")
	}
}
