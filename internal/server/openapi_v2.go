package server

import (
	"encoding/json"
	"fmt"
	"sync"

	openapi_v2 "github.com/google/gnostic-models/openapiv2"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"q8s/internal/openapiv2"
)

// openapiV2Cache holds the /openapi/v2 document with the installed CRDs merged
// in. The cache is keyed on the CRD store revision, so a request never
// rebuilds it unless a CRD was created, updated or deleted.
type openapiV2Cache struct {
	mu       sync.Mutex
	revision int
	valid    bool
	json     []byte
	proto    []byte
	protoErr error
	// builds counts the times the document was built. Tests use it to check
	// that unchanged requests reuse the cache.
	builds int
}

// openapiV2Document returns the merged document as JSON, or its protobuf
// encoding when protobuf is true. A nil CRD store serves the embedded document.
func (s *Server) openapiV2Document(protobuf bool) ([]byte, error) {
	cache := &s.openapi
	cache.mu.Lock()
	defer cache.mu.Unlock()

	// The revision check is a cheap read. Only a change takes a CRD snapshot,
	// so an unchanged request does no work beyond this lock.
	revision := 0
	if s.config.CRStore != nil {
		revision = s.config.CRStore.CRDRevision()
	}
	if !cache.valid || cache.revision != revision {
		var crds []*unstructured.Unstructured
		if s.config.CRStore != nil {
			revision, crds = s.config.CRStore.CRDSnapshot()
		}
		if !cache.valid || cache.revision != revision {
			if err := cache.build(crds); err != nil {
				return nil, err
			}
			cache.revision = revision
			cache.valid = true
			cache.builds++
		}
	}
	if protobuf {
		return cache.proto, cache.protoErr
	}
	return cache.json, nil
}

// build merges the definitions of every established user CRD into the embedded
// document. With no added definitions the embedded bytes are kept unchanged.
func (c *openapiV2Cache) build(crds []*unstructured.Unstructured) error {
	c.json = nil
	c.proto = nil
	c.protoErr = nil

	var document map[string]interface{}
	if err := json.Unmarshal([]byte(openapiV2Schema), &document); err != nil {
		return fmt.Errorf("parse embedded openapi: %w", err)
	}
	definitions, _ := document["definitions"].(map[string]interface{})
	if definitions == nil {
		return fmt.Errorf("embedded openapi has no definitions")
	}

	added := 0
	for _, crd := range crds {
		if !crdEstablished(crd) {
			continue
		}
		group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
		kind, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "kind")
		if group == "" || kind == "" {
			continue
		}
		for _, version := range openapiv2.ServedVersions(crd.Object) {
			if version.Name == "" {
				continue
			}
			name := openapiv2.DefinitionName(group, version.Name, kind)
			if _, exists := definitions[name]; exists {
				// Built-in kinds such as the Traefik CRDs are already in the
				// embedded document. Never replace or duplicate them.
				continue
			}
			newDefinitions := make(map[string]map[string]interface{}, 2)
			schema := version.Schema
			withTypeMeta := true
			if schema != nil {
				schema = runtimeDeepCopyJSON(schema)
				withTypeMeta = !openapiv2.OpenForClientValidation(schema)
			}
			if err := openapiv2.Add(newDefinitions, group, version.Name, kind, schema, withTypeMeta); err != nil {
				return err
			}
			for defName, definition := range newDefinitions {
				if _, exists := definitions[defName]; exists {
					continue
				}
				definitions[defName] = definition
				added++
			}
		}
	}

	if added == 0 {
		c.json = []byte(openapiV2Schema)
	} else {
		data, err := json.Marshal(document)
		if err != nil {
			return fmt.Errorf("marshal openapi: %w", err)
		}
		c.json = data
	}

	doc, err := openapi_v2.ParseDocument(c.json)
	if err != nil {
		// The JSON document is still usable, so keep serving it and report the
		// protobuf error only to clients that ask for protobuf.
		c.protoErr = fmt.Errorf("parse openapi for protobuf: %w", err)
		return nil
	}
	c.proto, c.protoErr = proto.Marshal(doc)
	return nil
}

// runtimeDeepCopyJSON copies a decoded JSON schema so pruning it for
// publication never changes the stored CRD.
func runtimeDeepCopyJSON(in map[string]interface{}) map[string]interface{} {
	return runtime.DeepCopyJSON(in)
}

// crdEstablished reports whether a CRD has the Established condition set to
// True. CRDs without that condition are not published.
func crdEstablished(crd *unstructured.Unstructured) bool {
	status, _ := crd.Object["status"].(map[string]interface{})
	conditions, _ := status["conditions"].([]interface{})
	for _, raw := range conditions {
		condition, _ := raw.(map[string]interface{})
		if condition["type"] == "Established" && condition["status"] == "True" {
			return true
		}
	}
	return false
}
