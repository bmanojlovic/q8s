package server

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type openAPIV3Index struct {
	Paths map[string]struct {
		ServerRelativeURL string `json:"serverRelativeURL"`
	} `json:"paths"`
}

type openAPIV3Document struct {
	OpenAPI    string                 `json:"openapi"`
	Paths      map[string]interface{} `json:"paths"`
	Components struct {
		Schemas map[string]map[string]interface{} `json:"schemas"`
	} `json:"components"`
}

func openAPIV3TestGet(t *testing.T, srv *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeOpenAPIV3Index(t *testing.T, rec *httptest.ResponseRecorder) openAPIV3Index {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi v3 index status = %d: %s", rec.Code, rec.Body.String())
	}
	var index openAPIV3Index
	if err := json.Unmarshal(rec.Body.Bytes(), &index); err != nil {
		t.Fatalf("decode openapi v3 index: %v", err)
	}
	return index
}

func decodeOpenAPIV3Document(t *testing.T, rec *httptest.ResponseRecorder) openAPIV3Document {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi v3 document status = %d: %s", rec.Code, rec.Body.String())
	}
	var doc openAPIV3Document
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi v3 document: %v", err)
	}
	return doc
}

func openAPIV3TestHash(data []byte) string {
	sum := sha512.Sum512(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func openAPIV3Refs(value interface{}) []string {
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

func assertOpenAPIV3RefsResolve(t *testing.T, path string, schemas map[string]map[string]interface{}) {
	t.Helper()
	for name, schema := range schemas {
		for _, ref := range openAPIV3Refs(schema) {
			const prefix = "#/components/schemas/"
			if !strings.HasPrefix(ref, prefix) {
				t.Errorf("%s schema %s has unsupported ref %q", path, name, ref)
				continue
			}
			target := strings.TrimPrefix(ref, prefix)
			if _, ok := schemas[target]; !ok {
				t.Errorf("%s schema %s references missing schema %q", path, name, target)
			}
		}
	}
}

func TestOpenAPIV3IndexAndDocuments(t *testing.T) {
	srv, _ := newReviewServer(t)

	rec := openAPIV3TestGet(t, srv, "/openapi/v3", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("index Content-Type = %q", ct)
	}
	wantIndexETag := strconv.Quote(openAPIV3TestHash(rec.Body.Bytes()))
	if got := rec.Header().Get("Etag"); got != wantIndexETag {
		t.Fatalf("index Etag = %q, want %q", got, wantIndexETag)
	}
	index := decodeOpenAPIV3Index(t, rec)

	for _, path := range []string{
		"api/v1",
		"apis/apps/v1",
		"apis/batch/v1",
		"apis/traefik.io/v1alpha1",
	} {
		if _, ok := index.Paths[path]; !ok {
			t.Errorf("index is missing %s", path)
		}
	}
	var embedded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(openapiV3Schema), &embedded); err != nil {
		t.Fatalf("decode embedded OpenAPI v3: %v", err)
	}
	for path := range embedded {
		if _, ok := index.Paths[path]; !ok {
			t.Errorf("index is missing built-in document %s", path)
		}
	}
	if len(index.Paths) < len(embedded)+1 {
		t.Fatalf("index has %d paths, want at least %d", len(index.Paths), len(embedded)+1)
	}

	for path, entry := range index.Paths {
		parsed, err := url.Parse(entry.ServerRelativeURL)
		if err != nil {
			t.Fatalf("%s: parse URL %q: %v", path, entry.ServerRelativeURL, err)
		}
		if parsed.Path != "/openapi/v3/"+path {
			t.Errorf("%s: serverRelativeURL path = %q", path, parsed.Path)
		}
		hash := parsed.Query().Get("hash")
		rec := openAPIV3TestGet(t, srv, entry.ServerRelativeURL, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d: %s", entry.ServerRelativeURL, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Etag"); got != strconv.Quote(hash) {
			t.Errorf("%s: Etag = %q, want %q", path, got, strconv.Quote(hash))
		}
		if got := rec.Header().Get("Vary"); got != "Accept" {
			t.Errorf("%s: Vary = %q, want Accept", path, got)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q", path, ct)
		}
		if got := openAPIV3TestHash(rec.Body.Bytes()); got != hash {
			t.Errorf("%s: body hash = %s, URL hash = %s", path, got, hash)
		}
		doc := decodeOpenAPIV3Document(t, rec)
		if doc.OpenAPI == "" {
			t.Errorf("%s: missing openapi version", path)
		}
		if len(doc.Paths) != 0 {
			t.Errorf("%s: paths = %v, want empty", path, doc.Paths)
		}
		assertOpenAPIV3RefsResolve(t, path, doc.Components.Schemas)

		if path == "api/v1" {
			pod, ok := doc.Components.Schemas["io.k8s.api.core.v1.Pod"]
			if !ok {
				t.Fatal("api/v1 is missing Pod")
			}
			gvks, _ := pod["x-kubernetes-group-version-kind"].([]interface{})
			if len(gvks) != 1 {
				t.Fatalf("Pod gvk entries = %v", pod["x-kubernetes-group-version-kind"])
			}
			gvk, _ := gvks[0].(map[string]interface{})
			if gvk["group"] != "" || gvk["version"] != "v1" || gvk["kind"] != "Pod" {
				t.Fatalf("Pod gvk = %v", gvk)
			}
		}
	}
}

func TestOpenAPIV3CachingHeadersAndNegotiation(t *testing.T) {
	srv, _ := newReviewServer(t)

	rec := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("Etag")
	hash := openAPIV3TestHash(rec.Body.Bytes())
	if etag != strconv.Quote(hash) {
		t.Fatalf("Etag = %q, want %q", etag, strconv.Quote(hash))
	}
	if rec.Header().Get("Vary") != "Accept" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", rec.Header())
	}

	immutable := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1?hash="+hash, nil)
	if immutable.Code != http.StatusOK {
		t.Fatalf("matching hash status = %d: %s", immutable.Code, immutable.Body.String())
	}
	if got := immutable.Header().Get("Cache-Control"); got != "public, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	expires, err := http.ParseTime(immutable.Header().Get("Expires"))
	if err != nil {
		t.Fatalf("parse Expires %q: %v", immutable.Header().Get("Expires"), err)
	}
	delta := time.Until(expires)
	if delta < 364*24*time.Hour || delta > 367*24*time.Hour {
		t.Fatalf("Expires is %v from now, want about one year", delta)
	}

	stale := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1?hash=STALE", nil)
	if stale.Code != http.StatusMovedPermanently {
		t.Fatalf("stale hash status = %d, want 301", stale.Code)
	}
	if got, want := stale.Header().Get("Location"), "/openapi/v3/api/v1?hash="+hash; got != want {
		t.Fatalf("redirect Location = %q, want %q", got, want)
	}

	notModified := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1", map[string]string{"If-None-Match": etag})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", notModified.Code)
	}

	index := openAPIV3TestGet(t, srv, "/openapi/v3", nil)
	indexNotModified := openAPIV3TestGet(t, srv, "/openapi/v3", map[string]string{
		"If-None-Match": index.Header().Get("Etag"),
	})
	if indexNotModified.Code != http.StatusNotModified {
		t.Fatalf("index If-None-Match status = %d, want 304", indexNotModified.Code)
	}

	missing := openAPIV3TestGet(t, srv, "/openapi/v3/apis/missing.example.com/v1", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", missing.Code)
	}

	proto := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1", map[string]string{
		"Accept": "application/com.github.proto-openapi.spec.v3.v1.0+protobuf",
	})
	if proto.Code != http.StatusNotAcceptable {
		t.Fatalf("protobuf-only Accept status = %d, want 406", proto.Code)
	}
	if proto.Header().Get("Vary") != "Accept" {
		t.Fatalf("406 Vary = %q, want Accept", proto.Header().Get("Vary"))
	}

	for _, accept := range []string{"", "application/json", "application/*", "*/*"} {
		rec := openAPIV3TestGet(t, srv, "/openapi/v3/api/v1", map[string]string{"Accept": accept})
		if rec.Code != http.StatusOK {
			t.Errorf("Accept %q status = %d, want 200", accept, rec.Code)
		}
	}
}

func TestOpenAPIV3IncludesInstalledCRD(t *testing.T) {
	srv, _ := newReviewServer(t)

	index := decodeOpenAPIV3Index(t, openAPIV3TestGet(t, srv, "/openapi/v3", nil))
	if _, ok := index.Paths["apis/widgets.example.com/v1alpha1"]; ok {
		t.Fatal("user CRD group-version was present before install")
	}
	if srv.openapiV3.builds != 1 {
		t.Fatalf("builds = %d, want 1", srv.openapiV3.builds)
	}

	traefik := decodeOpenAPIV3Document(t, openAPIV3TestGet(t, srv, "/openapi/v3/apis/traefik.io/v1alpha1", nil))
	for _, name := range []string{
		"io.traefik.v1alpha1.Middleware",
		"io.traefik.v1alpha1.MiddlewareList",
		"io.traefik.v1alpha1.TLSOption",
		"io.traefik.v1alpha1.IngressRouteTCP",
		"io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta",
	} {
		if traefik.Components.Schemas[name] == nil {
			t.Errorf("traefik.io/v1alpha1 is missing %s", name)
		}
	}
	assertOpenAPIV3RefsResolve(t, "apis/traefik.io/v1alpha1", traefik.Components.Schemas)
	if srv.openapiV3.builds != 1 {
		t.Fatalf("unchanged request rebuilt the documents: builds = %d", srv.openapiV3.builds)
	}

	if _, err := srv.config.CRStore.CreateCRD(openAPITestCRD()); err != nil {
		t.Fatalf("CreateCRD: %v", err)
	}
	index = decodeOpenAPIV3Index(t, openAPIV3TestGet(t, srv, "/openapi/v3", nil))
	entry, ok := index.Paths["apis/widgets.example.com/v1alpha1"]
	if !ok {
		t.Fatal("index is missing the installed CRD group-version")
	}
	if srv.openapiV3.builds != 2 {
		t.Fatalf("builds after CRD install = %d, want 2", srv.openapiV3.builds)
	}
	rec := openAPIV3TestGet(t, srv, entry.ServerRelativeURL, nil)
	doc := decodeOpenAPIV3Document(t, rec)
	for _, name := range []string{
		openAPITestName,
		openAPITestList,
		"io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta",
	} {
		if doc.Components.Schemas[name] == nil {
			t.Errorf("CRD document is missing %s", name)
		}
	}
	if _, ok := doc.Components.Schemas["com.example.widgets.v1beta1.Widget"]; ok {
		t.Fatal("unserved CRD version was published")
	}
	definition := doc.Components.Schemas[openAPITestName]
	gvks, _ := definition["x-kubernetes-group-version-kind"].([]interface{})
	if len(gvks) != 1 {
		t.Fatalf("kind gvk entries = %v", definition["x-kubernetes-group-version-kind"])
	}
	gvk, _ := gvks[0].(map[string]interface{})
	if gvk["group"] != openAPITestGroup || gvk["version"] != openAPITestVersion || gvk["kind"] != openAPITestKind {
		t.Fatalf("kind gvk = %v", gvk)
	}
	properties, _ := definition["properties"].(map[string]interface{})
	if got := properties["metadata"].(map[string]interface{})["$ref"]; got != openapiv2ObjectMetaRefV3 {
		t.Fatalf("metadata ref = %v, want %s", got, openapiv2ObjectMetaRefV3)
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
	list := doc.Components.Schemas[openAPITestList]
	listProperties, _ := list["properties"].(map[string]interface{})
	items, _ := listProperties["items"].(map[string]interface{})
	itemSchema, _ := items["items"].(map[string]interface{})
	if itemSchema["$ref"] != "#/components/schemas/"+openAPITestName {
		t.Fatalf("list items = %v", items["items"])
	}
	assertOpenAPIV3RefsResolve(t, "apis/widgets.example.com/v1alpha1", doc.Components.Schemas)

	// A custom resource write must not rebuild the OpenAPI v3 documents.
	object := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": openAPITestGroup + "/" + openAPITestVersion,
		"kind":       openAPITestKind,
		"metadata":   map[string]interface{}{"name": "demo", "namespace": "default"},
	}}
	if _, err := srv.config.CRStore.CreateObject(openAPITestGroup, "widgets", object); err != nil {
		t.Fatalf("CreateObject: %v", err)
	}
	decodeOpenAPIV3Index(t, openAPIV3TestGet(t, srv, "/openapi/v3", nil))
	if srv.openapiV3.builds != 2 {
		t.Fatalf("custom resource write rebuilt the documents: builds = %d", srv.openapiV3.builds)
	}

	if _, err := srv.config.CRStore.DeleteCRD("widgets.widgets.example.com"); err != nil {
		t.Fatalf("DeleteCRD: %v", err)
	}
	index = decodeOpenAPIV3Index(t, openAPIV3TestGet(t, srv, "/openapi/v3", nil))
	if _, ok := index.Paths["apis/widgets.example.com/v1alpha1"]; ok {
		t.Fatal("deleted CRD group-version is still in the index")
	}
	if srv.openapiV3.builds != 3 {
		t.Fatalf("builds after CRD delete = %d, want 3", srv.openapiV3.builds)
	}
}

// openapiv2ObjectMetaRefV3 mirrors the metadata ref Kubernetes uses in v3
// documents without coupling the test to an internal constant.
const openapiv2ObjectMetaRefV3 = "#/components/schemas/io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta"
