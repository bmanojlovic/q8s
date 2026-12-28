// Package openapiv2 converts the OpenAPI v3 schemas of CustomResourceDefinitions
// into the Swagger 2.0 definitions q8s publishes at /openapi/v2.
package openapiv2

import (
	"fmt"
	"strings"
)

// ObjectMetaRef is the definition Kubernetes publishes for an object's
// metadata in Swagger 2.0.
const ObjectMetaRef = "#/definitions/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta"

// ObjectMetaRefV3 is the OpenAPI v3 component reference for the same schema.
const ObjectMetaRefV3 = "#/components/schemas/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta"

const componentsPrefixV3 = "#/components/schemas/"

// Version is one served version of a CRD and the openAPIV3Schema declared for
// it. Schema is nil when the version declares no schema.
type Version struct {
	Name   string
	Schema map[string]interface{}
}

// ServedVersions returns every served version of a decoded CRD in spec order.
func ServedVersions(crd map[string]interface{}) []Version {
	spec, _ := crd["spec"].(map[string]interface{})
	rawVersions, _ := spec["versions"].([]interface{})
	versions := make([]Version, 0, len(rawVersions))
	for _, raw := range rawVersions {
		version, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if served, ok := version["served"].(bool); ok && !served {
			continue
		}
		name, _ := version["name"].(string)
		schema, _ := version["schema"].(map[string]interface{})
		openAPI, _ := schema["openAPIV3Schema"].(map[string]interface{})
		versions = append(versions, Version{Name: name, Schema: openAPI})
	}
	return versions
}

// DefinitionName returns the Swagger 2.0 definition name Kubernetes uses for a
// CRD kind: the group's DNS labels reversed, then the version, then the kind.
// For example group widgets.example.com, version v1alpha1 and kind Widget
// become com.example.widgets.v1alpha1.Widget.
func DefinitionName(group, version, kind string) string {
	return reverseDNSLabels(group) + "." + version + "." + kind
}

func reverseDNSLabels(group string) string {
	labels := strings.Split(group, ".")
	for i, j := 0, len(labels)-1; i < j; i, j = i+1, j-1 {
		labels[i], labels[j] = labels[j], labels[i]
	}
	return strings.Join(labels, ".")
}

// Add adds the Swagger 2.0 kind and List definitions for one served CRD
// version to defs. The schema is sanitized in place and gets the version's
// x-kubernetes-group-version-kind. When withTypeMeta is true, the apiVersion,
// kind and metadata properties Kubernetes publishes for a CRD object are
// added, with metadata pointing at ObjectMeta. A nil schema becomes an object
// that preserves unknown fields.
func Add(defs map[string]map[string]interface{}, group, version, kind string, schema map[string]interface{}, withTypeMeta bool) error {
	return add(defs, group, version, kind, schema, withTypeMeta, "#/definitions/", ObjectMetaRef)
}

// AddV3 adds the OpenAPI v3 component schemas for one served CRD version.
// The schema handling matches Add; only the component reference URI differs.
func AddV3(defs map[string]map[string]interface{}, group, version, kind string, schema map[string]interface{}, withTypeMeta bool) error {
	return add(defs, group, version, kind, schema, withTypeMeta, componentsPrefixV3, ObjectMetaRefV3)
}

func add(defs map[string]map[string]interface{}, group, version, kind string, schema map[string]interface{}, withTypeMeta bool, refPrefix, objectMetaRef string) error {
	if group == "" || version == "" || kind == "" {
		return fmt.Errorf("openapiv2: group, version and kind are required")
	}
	if schema == nil {
		schema = map[string]interface{}{
			"type":                                 "object",
			"x-kubernetes-preserve-unknown-fields": true,
		}
	}
	SanitizeSchema(schema)
	if withTypeMeta {
		addTypeMeta(schema, objectMetaRef)
	}
	schema["x-kubernetes-group-version-kind"] = []interface{}{map[string]interface{}{
		"group": group, "version": version, "kind": kind,
	}}
	name := DefinitionName(group, version, kind)
	defs[name] = schema
	defs[name+"List"] = listDefinition(name, group, version, kind+"List", refPrefix)
	return nil
}

func addTypeMeta(schema map[string]interface{}, objectMetaRef string) {
	properties, _ := schema["properties"].(map[string]interface{})
	if properties == nil {
		properties = map[string]interface{}{}
		schema["properties"] = properties
	}
	properties["apiVersion"] = map[string]interface{}{"type": "string"}
	properties["kind"] = map[string]interface{}{"type": "string"}
	properties["metadata"] = map[string]interface{}{"$ref": objectMetaRef}
}

func listDefinition(name, group, version, kind, refPrefix string) map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"x-kubernetes-group-version-kind": []interface{}{map[string]interface{}{
			"group": group, "version": version, "kind": kind,
		}},
		"properties": map[string]interface{}{
			"apiVersion": map[string]interface{}{"type": "string"},
			"kind":       map[string]interface{}{"type": "string"},
			"metadata":   map[string]interface{}{"type": "object"},
			"items": map[string]interface{}{
				"type":  "array",
				"items": map[string]interface{}{"$ref": refPrefix + name},
			},
		},
	}
}

// SanitizeSchema removes OpenAPI v3 schema-composition keywords that Swagger
// 2.0 (and gnostic's validator) reject. The CRD schema is otherwise kept
// as-is; x-kubernetes-int-or-string still tells clients about the
// integer-or-string shape of a field.
func SanitizeSchema(value interface{}) {
	switch node := value.(type) {
	case map[string]interface{}:
		for _, key := range []string{"anyOf", "oneOf", "allOf", "not", "nullable"} {
			delete(node, key)
		}
		for _, child := range node {
			SanitizeSchema(child)
		}
	case []interface{}:
		for _, child := range node {
			SanitizeSchema(child)
		}
	}
}

// OpenForClientValidation prepares a CRD schema for clients that validate
// against Swagger 2.0 (kubectl's client-side validation). Those clients do
// not know x-kubernetes-preserve-unknown-fields and reject every member that
// is not listed in properties, so a node that preserves unknown fields is
// published as an open object without properties or required, as the
// Kubernetes API server does. It reports whether the root itself is open; the
// caller must then not add apiVersion/kind/metadata properties to it.
func OpenForClientValidation(schema map[string]interface{}) bool {
	openNode(schema)
	preserve, _ := schema["x-kubernetes-preserve-unknown-fields"].(bool)
	return preserve
}

func openNode(value interface{}) {
	switch v := value.(type) {
	case map[string]interface{}:
		if preserve, _ := v["x-kubernetes-preserve-unknown-fields"].(bool); preserve {
			delete(v, "properties")
			delete(v, "required")
			delete(v, "additionalProperties")
		}
		for _, child := range v {
			openNode(child)
		}
	case []interface{}:
		for _, child := range v {
			openNode(child)
		}
	}
}
