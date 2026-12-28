package server

import (
	"bytes"
	"crypto/sha512"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"q8s/internal/openapiv2"
)

// openapiV3Schema is the per-group-version OpenAPI v3 document set generated
// from the upstream Kubernetes OpenAPI v3 files by hack/gen-openapi.
//
//go:embed openapi_v3.json
var openapiV3Schema string

// openapiV3Cache holds the /openapi/v3 index and group-version documents with
// the built-in and installed CRD schemas merged in. Like openapiV2Cache it is
// keyed on the CRD store revision, so custom resource writes do not rebuild
// it.
type openapiV3Cache struct {
	mu       sync.Mutex
	revision int
	valid    bool
	snapshot *openapiV3Snapshot
	// builds counts the times the document set was built. Tests use it to
	// check that unchanged requests reuse the cache.
	builds int
}

type openapiV3Snapshot struct {
	documents map[string][]byte
	hashes    map[string]string
	index     []byte
	indexHash string
}

const openAPIV3SchemasPrefix = "#/components/schemas/"

// openapiV3Snapshot returns the current index and documents. A nil CRD store
// still serves the embedded built-in documents and the embedded Traefik CRDs.
func (s *Server) openapiV3Snapshot() (*openapiV3Snapshot, error) {
	cache := &s.openapiV3
	cache.mu.Lock()
	defer cache.mu.Unlock()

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
			snapshot, err := buildOpenAPIV3(crds)
			if err != nil {
				return nil, err
			}
			cache.snapshot = snapshot
			cache.revision = revision
			cache.valid = true
			cache.builds++
		}
	}
	return cache.snapshot, nil
}

type pendingOpenAPIV3Document struct {
	doc     map[string]interface{}
	schemas map[string]interface{}
}

// buildOpenAPIV3 starts from the embedded built-in documents and adds one
// document per CRD group-version. Built-in Traefik CRDs are always present;
// user CRDs contribute only while they have the Established condition.
func buildOpenAPIV3(crds []*unstructured.Unstructured) (*openapiV3Snapshot, error) {
	var embedded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(openapiV3Schema), &embedded); err != nil {
		return nil, fmt.Errorf("parse embedded OpenAPI v3: %w", err)
	}
	if len(embedded) == 0 {
		return nil, fmt.Errorf("embedded OpenAPI v3 has no documents")
	}

	apiV1Raw, ok := embedded["api/v1"]
	if !ok {
		return nil, fmt.Errorf("embedded OpenAPI v3 is missing api/v1")
	}
	var apiV1Doc map[string]interface{}
	if err := json.Unmarshal(apiV1Raw, &apiV1Doc); err != nil {
		return nil, fmt.Errorf("parse embedded api/v1: %w", err)
	}
	apiV1Schemas, err := openAPIV3ComponentSchemas(apiV1Doc)
	if err != nil {
		return nil, err
	}

	documents := make(map[string][]byte, len(embedded))
	for path, raw := range embedded {
		documents[path] = append([]byte(nil), raw...)
	}

	pending := make(map[string]*pendingOpenAPIV3Document)
	getPending := func(path string) (*pendingOpenAPIV3Document, error) {
		if doc, ok := pending[path]; ok {
			return doc, nil
		}
		doc := &pendingOpenAPIV3Document{}
		if raw, ok := embedded[path]; ok {
			if err := json.Unmarshal(raw, &doc.doc); err != nil {
				return nil, fmt.Errorf("parse embedded OpenAPI v3 %s: %w", path, err)
			}
			schemas, err := openAPIV3ComponentSchemas(doc.doc)
			if err != nil {
				return nil, err
			}
			doc.schemas = schemas
		} else {
			doc.doc = map[string]interface{}{
				"openapi": apiV1Doc["openapi"],
				"info":    apiV1Doc["info"],
				"paths":   map[string]interface{}{},
				"components": map[string]interface{}{
					"schemas": map[string]interface{}{},
				},
			}
			doc.schemas = map[string]interface{}{}
		}
		pending[path] = doc
		return doc, nil
	}

	addCRD := func(obj map[string]interface{}) error {
		group, _, _ := unstructured.NestedString(obj, "spec", "group")
		kind, _, _ := unstructured.NestedString(obj, "spec", "names", "kind")
		if group == "" || kind == "" {
			return nil
		}
		for _, version := range openapiv2.ServedVersions(obj) {
			if version.Name == "" {
				continue
			}
			path := openAPIV3Path(group, version.Name)
			doc, err := getPending(path)
			if err != nil {
				return err
			}
			name := openapiv2.DefinitionName(group, version.Name, kind)
			if _, exists := doc.schemas[name]; !exists {
				newSchemas := make(map[string]map[string]interface{}, 2)
				schema := version.Schema
				withTypeMeta := true
				if schema != nil {
					schema = runtimeDeepCopyJSON(schema)
					withTypeMeta = !openapiv2.OpenForClientValidation(schema)
				}
				if err := openapiv2.AddV3(newSchemas, group, version.Name, kind, schema, withTypeMeta); err != nil {
					return err
				}
				for defName, def := range newSchemas {
					// Never replace or duplicate a schema that is already present.
					if _, exists := doc.schemas[defName]; exists {
						continue
					}
					doc.schemas[defName] = def
				}
			}
			plural, _, _ := unstructured.NestedString(obj, "spec", "names", "plural")
			scope, _, _ := unstructured.NestedString(obj, "spec", "scope")
			addOpenAPIV3CRDPaths(doc.doc, group, version.Name, kind, plural, scope)
		}
		return nil
	}

	var embeddedList crdListDocument
	if err := json.Unmarshal(crdsJSON, &embeddedList); err != nil {
		return nil, fmt.Errorf("parse embedded CRD list: %w", err)
	}
	for _, item := range embeddedList.Items {
		if err := addCRD(item); err != nil {
			return nil, fmt.Errorf("add embedded CRD: %w", err)
		}
	}
	for _, crd := range crds {
		if !crdEstablished(crd) {
			continue
		}
		if err := addCRD(crd.Object); err != nil {
			return nil, fmt.Errorf("add CRD %s: %w", crd.GetName(), err)
		}
	}

	for path, doc := range pending {
		if err := ensureOpenAPIV3Refs(doc.schemas, apiV1Schemas); err != nil {
			return nil, fmt.Errorf("resolve refs for %s: %w", path, err)
		}
		doc.doc["components"] = map[string]interface{}{"schemas": doc.schemas}
		body, err := json.Marshal(doc.doc)
		if err != nil {
			return nil, fmt.Errorf("marshal OpenAPI v3 %s: %w", path, err)
		}
		documents[path] = body
	}

	hashes := make(map[string]string, len(documents))
	paths := make(map[string]interface{}, len(documents))
	for path, body := range documents {
		hash := openAPIV3Hash(body)
		hashes[path] = hash
		paths[path] = map[string]interface{}{
			"serverRelativeURL": "/openapi/v3/" + path + "?hash=" + hash,
		}
	}
	index, err := json.Marshal(map[string]interface{}{"paths": paths})
	if err != nil {
		return nil, fmt.Errorf("marshal OpenAPI v3 index: %w", err)
	}
	return &openapiV3Snapshot{
		documents: documents,
		hashes:    hashes,
		index:     index,
		indexHash: openAPIV3Hash(index),
	}, nil
}

func openAPIV3Path(group, version string) string {
	if group == "" {
		return "api/" + version
	}
	return "apis/" + group + "/" + version
}

// addOpenAPIV3CRDPaths adds minimal list/get/post/put/patch/delete paths for a
// CRD group-version. Existing paths are left alone so embedded documents win.
func addOpenAPIV3CRDPaths(doc map[string]interface{}, group, version, kind, plural, scope string) {
	if plural == "" {
		return
	}
	paths, _ := doc["paths"].(map[string]interface{})
	if paths == nil {
		paths = map[string]interface{}{}
		doc["paths"] = paths
	}
	base := "/apis/" + group + "/" + version
	operation := func(action string) map[string]interface{} {
		op := map[string]interface{}{
			"x-kubernetes-action": action,
			"x-kubernetes-group-version-kind": map[string]interface{}{
				"group":   group,
				"version": version,
				"kind":    kind,
			},
		}
		switch action {
		case "post", "put", "patch":
			op["parameters"] = []interface{}{fieldValidationQueryParameter()}
		}
		return op
	}
	addPath := func(path string, ops map[string]interface{}) {
		if _, exists := paths[path]; exists {
			return
		}
		paths[path] = ops
	}
	itemOps := func() map[string]interface{} {
		return map[string]interface{}{
			"get":    operation("get"),
			"put":    operation("put"),
			"patch":  operation("patch"),
			"delete": operation("delete"),
		}
	}
	if scope == "Cluster" {
		addPath(base+"/"+plural, map[string]interface{}{
			"get":    operation("list"),
			"post":   operation("post"),
			"delete": operation("deletecollection"),
		})
		addPath(base+"/"+plural+"/{name}", itemOps())
		return
	}
	addPath(base+"/"+plural, map[string]interface{}{
		"get": operation("list"),
	})
	addPath(base+"/namespaces/{namespace}/"+plural, map[string]interface{}{
		"get":    operation("list"),
		"post":   operation("post"),
		"delete": operation("deletecollection"),
	})
	addPath(base+"/namespaces/{namespace}/"+plural+"/{name}", itemOps())
}

func fieldValidationQueryParameter() map[string]interface{} {
	return map[string]interface{}{
		"name":        "fieldValidation",
		"in":          "query",
		"description": "fieldValidation instructs the server on how to handle objects in the request (POST/PUT/PATCH) containing unknown or duplicate fields. Valid values are: - Ignore: This will ignore any unknown fields that are silently dropped from the object, and will ignore all but the last duplicate field that the decoder encounters. This is the default behavior prior to v1.23. - Warn: This will send a warning via the standard warning response header for each unknown field that is dropped from the object, and for each duplicate field that is encountered. The request will still succeed if there are no other errors, and will only persist the last of any duplicate fields. This is the default in v1.23+ - Strict: This will fail the request with a BadRequest error if any unknown fields would be dropped from the object, or if any duplicate fields are present. The error returned from the server will contain all unknown and duplicate fields encountered.",
		"schema": map[string]interface{}{
			"type":        "string",
			"uniqueItems": true,
		},
	}
}

func openAPIV3ComponentSchemas(doc map[string]interface{}) (map[string]interface{}, error) {
	components, _ := doc["components"].(map[string]interface{})
	schemas, _ := components["schemas"].(map[string]interface{})
	if schemas == nil {
		return nil, fmt.Errorf("OpenAPI v3 document has no component schemas")
	}
	return schemas, nil
}

func ensureOpenAPIV3Refs(schemas, source map[string]interface{}) error {
	var initial []string
	for _, schema := range schemas {
		initial = append(initial, openAPIV3SchemaRefs(schema)...)
	}
	queued := make(map[string]bool)
	queue := make([]string, 0, len(initial))
	enqueue := func(ref string) {
		if !queued[ref] {
			queued[ref] = true
			queue = append(queue, ref)
		}
	}
	for _, ref := range initial {
		enqueue(ref)
	}
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		if !strings.HasPrefix(ref, openAPIV3SchemasPrefix) {
			return fmt.Errorf("unsupported $ref %q", ref)
		}
		name := strings.TrimPrefix(ref, openAPIV3SchemasPrefix)
		if _, ok := schemas[name]; ok {
			continue
		}
		definition, ok := source[name]
		if !ok {
			return fmt.Errorf("missing schema %q", name)
		}
		schemas[name] = definition
		for _, child := range openAPIV3SchemaRefs(definition) {
			enqueue(child)
		}
	}
	return nil
}

func openAPIV3SchemaRefs(value interface{}) []string {
	var refs []string
	var walk func(interface{})
	walk = func(v interface{}) {
		switch node := v.(type) {
		case map[string]interface{}:
			for key, child := range node {
				if key == "$ref" {
					if ref, ok := child.(string); ok {
						refs = append(refs, ref)
					}
					continue
				}
				walk(child)
			}
		case []interface{}:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(value)
	return refs
}

func openAPIV3Hash(data []byte) string {
	sum := sha512.Sum512(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func quotedETag(hash string) string {
	return strconv.Quote(hash)
}

// handleOpenAPIv3 serves the index at /openapi/v3 and one document per
// group-version under /openapi/v3/<path>, following kube-openapi's handler3.
func (s *Server) handleOpenAPIv3(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.openapiV3Snapshot()
	if err != nil {
		http.Error(w, "openapi v3: "+err.Error(), http.StatusInternalServerError)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/openapi/v3")
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Etag", quotedETag(snapshot.indexHash))
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(snapshot.index))
		return
	}

	body, ok := snapshot.documents[path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	hash := snapshot.hashes[path]

	w.Header().Set("Vary", "Accept")
	w.Header().Set("Etag", quotedETag(hash))
	w.Header().Set("Content-Type", "application/json")

	// kube-apiserver also negotiates the OpenAPI protobuf media types here.
	// q8s serves JSON only, so a client that accepts only protobuf gets 406.
	if !openAPIV3AcceptsJSON(r.Header.Get("Accept")) {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}

	if values, hasHash := r.URL.Query()["hash"]; hasHash {
		if values[0] != hash {
			http.Redirect(w, r, "/openapi/v3/"+path+"?hash="+hash, http.StatusMovedPermanently)
			return
		}
		w.Header().Set("Cache-Control", "public, immutable")
		w.Header().Set("Expires", time.Now().UTC().AddDate(1, 0, 0).Format(http.TimeFormat))
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

func openAPIV3AcceptsJSON(accept string) bool {
	if strings.TrimSpace(accept) == "" {
		return true
	}
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		media := part
		q := 1.0
		params := strings.Split(part, ";")
		media = strings.ToLower(strings.TrimSpace(params[0]))
		for _, param := range params[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err == nil {
				q = parsed
			}
		}
		if q <= 0 {
			continue
		}
		switch media {
		case "application/json", "application/*", "*/*":
			return true
		}
		if strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json") {
			return true
		}
	}
	return false
}
