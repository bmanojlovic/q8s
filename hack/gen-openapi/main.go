// Command gen-openapi regenerates the API schema files embedded by q8s:
//
//	internal/server/openapi_v2.json  trimmed Swagger 2.0 document
//	internal/server/openapi_v3.json  trimmed OpenAPI v3 documents per group-version
//	internal/server/crds.json        the read-only Traefik CRD list
//
// The upstream inputs are not committed. Fetch the swagger document that
// matches the k8s.io/api version in go.mod, the OpenAPI v3 files for the same
// Kubernetes release, plus the Traefik CRD YAML, and run:
//
//	go run ./hack/gen-openapi \
//	    -swagger /path/to/k8s-v1.38.0-swagger.json \
//	    -v3dir /path/to/openapi/v3 \
//	    -crds /path/to/traefik-v3.6-crds.yml
//
// -crds is optional. Without it the existing crds.json is read to keep the
// Traefik definitions in openapi_v2.json, and crds.json itself is left alone;
// only openapi_v2.json is regenerated. -v3dir is also optional; without it
// openapi_v3.json is left alone.
//
// When bumping k8s.io/api, download the matching
// https://github.com/kubernetes/kubernetes/blob/<tag>/api/openapi-spec/swagger.json
// and update openapiVersion below. When bumping Traefik, point -crds at the
// new crds.yaml and adjust wantedCRDs if the served CRD names changed.
//
// Only definitions for kinds q8s actually serves are kept, plus the special
// definitions clients ask for outside a kind (Status, DeleteOptions, Patch),
// plus the transitive $ref closure of all of them. The output is compact and
// deterministic (encoding/json sorts map keys).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"q8s/internal/openapiv2"
)

// openapiVersion is reported in the generated document's info section. It
// tracks the upstream swagger used to generate it (the Kubernetes version
// whose API definitions match the k8s.io/api module in go.mod).
const openapiVersion = "v1.38.0"

// gvk identifies a Kubernetes type as it appears in
// x-kubernetes-group-version-kind.
type gvk struct {
	Group   string
	Version string
	Kind    string
}

// keptQueryParams lists the query parameters retained on OpenAPI v3
// operations. It is intentionally empty for now; fieldValidation will be
// added when the server implements it.
var keptQueryParams = map[string]bool{}

// servedGVKs is the single place listing the Kubernetes resource kinds q8s
// serves. It must stay in sync with discovery: handleAPIV1, handleAppsV1,
// handleBatchV1, handleNetworkingV1, handleStorageV1, handleCoordinationV1,
// handleAuthorizationV1, handleAuthenticationV1 and the deployments/scale
// subresource. autoscaling/v1 Scale is served as
// that subresource even though q8s has no autoscaling group root. The
// traefik.io/v1alpha1 kinds are not in the upstream swagger; addCRDDefinitions
// adds them from the Traefik CRD file.
var servedGVKs = []gvk{
	{Group: "", Version: "v1", Kind: "Pod"},
	{Group: "", Version: "v1", Kind: "Service"},
	{Group: "", Version: "v1", Kind: "Endpoints"},
	{Group: "", Version: "v1", Kind: "Namespace"},
	{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"},
	{Group: "", Version: "v1", Kind: "PersistentVolume"},
	{Group: "", Version: "v1", Kind: "ConfigMap"},
	{Group: "", Version: "v1", Kind: "Secret"},
	{Group: "", Version: "v1", Kind: "ServiceAccount"},
	{Group: "", Version: "v1", Kind: "Event"},
	{Group: "", Version: "v1", Kind: "Node"},
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Group: "apps", Version: "v1", Kind: "DaemonSet"},
	{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
	{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "batch", Version: "v1", Kind: "Job"},
	{Group: "batch", Version: "v1", Kind: "CronJob"},
	{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"},
	{Group: "discovery.k8s.io", Version: "v1", Kind: "EndpointSlice"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"},
	{Group: "authorization.k8s.io", Version: "v1", Kind: "SelfSubjectAccessReview"},
	{Group: "authorization.k8s.io", Version: "v1", Kind: "SelfSubjectRulesReview"},
	{Group: "authorization.k8s.io", Version: "v1", Kind: "SubjectAccessReview"},
	{Group: "authentication.k8s.io", Version: "v1", Kind: "SelfSubjectReview"},
	{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"},
	{Group: "autoscaling", Version: "v1", Kind: "Scale"},
	{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"},
	{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"},
}

// extraDefinitions are schemas clients request without a kind match. Status
// is every error/response envelope, DeleteOptions is the delete body, and
// Patch names PATCH request bodies.
var extraDefinitions = []string{
	"io.k8s.apimachinery.pkg.apis.meta.v1.Status",
	"io.k8s.apimachinery.pkg.apis.meta.v1.DeleteOptions",
	"io.k8s.apimachinery.pkg.apis.meta.v1.Patch",
}

// wantedCRDs is the subset of the Traefik CRD file q8s serves read-only. The
// Middleware and IngressRouteTCP storage comes with a later change; the CRD
// schemas are already served so clients can plan objects of those kinds.
var wantedCRDs = map[string]bool{
	"middlewares.traefik.io":      true,
	"tlsoptions.traefik.io":       true,
	"ingressroutetcps.traefik.io": true,
}

func main() {
	swaggerPath := flag.String("swagger", "", "path to the upstream Kubernetes swagger.json")
	v3Dir := flag.String("v3dir", "", "directory containing the upstream OpenAPI v3 group-version files")
	crdPath := flag.String("crds", "", "path to the Traefik CRD YAML file")
	openapiOut := flag.String("openapi-out", "internal/server/openapi_v2.json", "output path for the trimmed Swagger 2.0 document")
	v3Out := flag.String("v3-out", "internal/server/openapi_v3.json", "output path for the per-group-version OpenAPI v3 documents")
	crdsOut := flag.String("crds-out", "internal/server/crds.json", "output path for the CustomResourceDefinitionList")
	flag.Parse()

	if *swaggerPath == "" {
		fmt.Fprintln(os.Stderr, "gen-openapi: -swagger is required")
		flag.Usage()
		os.Exit(2)
	}

	swagger, err := os.ReadFile(*swaggerPath)
	if err != nil {
		fatalf("read swagger: %v", err)
	}
	openapi, err := trimSwagger(swagger)
	if err != nil {
		fatalf("trim swagger: %v", err)
	}

	if *crdPath != "" {
		crdYAML, err := os.ReadFile(*crdPath)
		if err != nil {
			fatalf("read CRDs: %v", err)
		}
		openapi, err = addCRDDefinitions(openapi, crdYAML)
		if err != nil {
			fatalf("add CRD definitions: %v", err)
		}

		crds, err := buildCRDList(crdYAML)
		if err != nil {
			fatalf("build CRD list: %v", err)
		}
		if err := os.WriteFile(*crdsOut, append(crds, '\n'), 0644); err != nil {
			fatalf("write %s: %v", *crdsOut, err)
		}
	} else {
		crdList, err := os.ReadFile(*crdsOut)
		if err != nil {
			fatalf("read existing %s (pass -crds to regenerate it): %v", *crdsOut, err)
		}
		openapi, err = addCRDDefinitionsFromList(openapi, crdList)
		if err != nil {
			fatalf("add CRD definitions from %s: %v", *crdsOut, err)
		}
	}

	if err := os.WriteFile(*openapiOut, append(openapi, '\n'), 0644); err != nil {
		fatalf("write %s: %v", *openapiOut, err)
	}

	if *v3Dir != "" {
		documents, err := buildV3Documents(*v3Dir)
		if err != nil {
			fatalf("build OpenAPI v3 documents: %v", err)
		}
		if err := os.WriteFile(*v3Out, append(documents, '\n'), 0644); err != nil {
			fatalf("write %s: %v", *v3Out, err)
		}
	}
}

func fatalf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "gen-openapi: "+format+"\n", args...)
	os.Exit(1)
}

// trimSwagger parses an upstream Swagger 2.0 document and returns the compact
// q8s document containing only the definitions reachable from the served
// kinds and the extra definitions.
func trimSwagger(raw []byte) ([]byte, error) {
	var doc struct {
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse swagger: %w", err)
	}
	if len(doc.Definitions) == 0 {
		return nil, fmt.Errorf("swagger has no definitions")
	}

	wanted := make(map[gvk]bool, len(servedGVKs)*2)
	for _, g := range servedGVKs {
		wanted[g] = true
		wanted[gvk{Group: g.Group, Version: g.Version, Kind: g.Kind + "List"}] = true
	}

	selected := make(map[string]map[string]interface{})
	for _, name := range extraDefinitions {
		def, ok := doc.Definitions[name]
		if !ok {
			return nil, fmt.Errorf("swagger is missing required definition %q", name)
		}
		selected[name] = def
	}
	for name, def := range doc.Definitions {
		for _, entry := range gvkEntries(def) {
			if wanted[entry] {
				selected[name] = def
				break
			}
		}
	}

	// Follow every $ref until no new definitions are pulled in. Unknown refs
	// are an error: emitting a document with dangling refs would fail in the
	// client instead of here.
	queue := make([]string, 0, len(selected))
	for name := range selected {
		queue = append(queue, name)
	}
	sort.Strings(queue)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, ref := range definitionRefs(selected[name]) {
			const prefix = "#/definitions/"
			if !strings.HasPrefix(ref, prefix) {
				return nil, fmt.Errorf("definition %q has unsupported $ref %q", name, ref)
			}
			refName := strings.TrimPrefix(ref, prefix)
			if _, ok := doc.Definitions[refName]; !ok {
				return nil, fmt.Errorf("definition %q references missing definition %q", name, refName)
			}
			if _, ok := selected[refName]; ok {
				continue
			}
			selected[refName] = doc.Definitions[refName]
			queue = append(queue, refName)
		}
	}

	out := map[string]interface{}{
		"swagger": "2.0",
		"info": map[string]interface{}{
			"title":   "q8s",
			"version": openapiVersion,
		},
		"paths":       map[string]interface{}{},
		"definitions": selected,
	}
	return json.Marshal(out)
}

// gvkEntries returns the x-kubernetes-group-version-kind entries of a
// definition. Several entries are possible: DeleteOptions, for instance,
// appears under many group/version pairs.
func gvkEntries(def map[string]interface{}) []gvk {
	raw, ok := def["x-kubernetes-group-version-kind"].([]interface{})
	if !ok {
		return nil
	}
	entries := make([]gvk, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		group, _ := m["group"].(string)
		version, _ := m["version"].(string)
		kind, _ := m["kind"].(string)
		entries = append(entries, gvk{Group: group, Version: version, Kind: kind})
	}
	return entries
}

// definitionRefs walks a definition and returns every $ref it contains,
// including refs nested in properties, items and additionalProperties.
func definitionRefs(value interface{}) []string {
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
	sort.Strings(refs)
	return refs
}

// buildV3Documents reads the per-group-version OpenAPI v3 files from dir and
// returns one compact JSON object mapping the index path (api/v1,
// apis/apps/v1, ...) to its trimmed document. Group-versions with no served
// kind are omitted.
func buildV3Documents(dir string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read v3 directory: %w", err)
	}
	type input struct {
		path string
		file string
	}
	var inputs []input
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path, ok := openAPIV3Path(entry.Name())
		if !ok {
			continue
		}
		inputs = append(inputs, input{path: path, file: filepath.Join(dir, entry.Name())})
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].path < inputs[j].path })
	documents := make(map[string]json.RawMessage, len(inputs))
	for _, in := range inputs {
		raw, err := os.ReadFile(in.file)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", in.file, err)
		}
		trimmed, hasKind, err := trimOpenAPIV3(raw)
		if err != nil {
			return nil, fmt.Errorf("trim %s: %w", in.file, err)
		}
		if !hasKind {
			continue
		}
		documents[in.path] = json.RawMessage(trimmed)
	}
	return json.Marshal(documents)
}

// openAPIV3Path maps an upstream file name such as
// apis__apps__v1_openapi.json to its index path apis/apps/v1.
func openAPIV3Path(name string) (string, bool) {
	const suffix = "_openapi.json"
	if !strings.HasSuffix(name, suffix) {
		return "", false
	}
	stem := strings.TrimSuffix(name, suffix)
	parts := strings.Split(stem, "__")
	if len(parts) < 2 {
		return "", false
	}
	for _, part := range parts {
		if part == "" {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

// trimOpenAPIV3 keeps the schemas of the served kinds, their Lists, the
// special definitions when present, and the transitive $ref closure of all of
// them. It mirrors trimSwagger with OpenAPI v3 component references. The
// bool reports whether at least one served kind was kept.
func trimOpenAPIV3(raw []byte) ([]byte, bool, error) {
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("parse OpenAPI v3 document: %w", err)
	}
	components, _ := doc["components"].(map[string]interface{})
	schemas, _ := components["schemas"].(map[string]interface{})
	if len(schemas) == 0 {
		return nil, false, fmt.Errorf("OpenAPI v3 document has no component schemas")
	}

	wanted := make(map[gvk]bool, len(servedGVKs)*2)
	for _, g := range servedGVKs {
		wanted[g] = true
		wanted[gvk{Group: g.Group, Version: g.Version, Kind: g.Kind + "List"}] = true
	}

	selected := make(map[string]interface{})
	for _, name := range extraDefinitions {
		if def, ok := schemas[name]; ok {
			selected[name] = def
		}
	}
	hasKind := false
	for name, rawDef := range schemas {
		def, ok := rawDef.(map[string]interface{})
		if !ok {
			continue
		}
		for _, entry := range gvkEntries(def) {
			if wanted[entry] {
				selected[name] = def
				hasKind = true
				break
			}
		}
	}
	if !hasKind {
		return nil, false, nil
	}

	queue := make([]string, 0, len(selected))
	for name := range selected {
		queue = append(queue, name)
	}
	sort.Strings(queue)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, ref := range definitionRefs(selected[name]) {
			const prefix = "#/components/schemas/"
			if !strings.HasPrefix(ref, prefix) {
				return nil, false, fmt.Errorf("schema %q has unsupported $ref %q", name, ref)
			}
			refName := strings.TrimPrefix(ref, prefix)
			if _, ok := schemas[refName]; !ok {
				return nil, false, fmt.Errorf("schema %q references missing schema %q", name, refName)
			}
			if _, ok := selected[refName]; ok {
				continue
			}
			selected[refName] = schemas[refName]
			queue = append(queue, refName)
		}
	}

	doc["paths"] = trimOpenAPIV3Paths(doc["paths"], wanted)
	doc["components"] = map[string]interface{}{"schemas": selected}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// trimOpenAPIV3Paths keeps minimal operation objects for the served kinds.
// Watch paths, subresource paths and paths for dropped kinds are removed.
func trimOpenAPIV3Paths(raw interface{}, wanted map[gvk]bool) map[string]interface{} {
	paths, _ := raw.(map[string]interface{})
	kept := make(map[string]interface{})
	for path, rawItem := range paths {
		if strings.Contains(path, "/watch/") {
			continue
		}
		if hasOpenAPIV3Subresource(path) {
			continue
		}
		item, ok := rawItem.(map[string]interface{})
		if !ok {
			continue
		}
		qualifies := false
		for _, rawOp := range item {
			op, ok := rawOp.(map[string]interface{})
			if !ok {
				continue
			}
			for _, entry := range operationGVKs(op) {
				if wanted[entry] {
					qualifies = true
					break
				}
			}
			if qualifies {
				break
			}
		}
		if !qualifies {
			continue
		}
		ops := make(map[string]interface{})
		for _, method := range []string{"get", "put", "post", "delete", "patch"} {
			op, ok := item[method].(map[string]interface{})
			if !ok {
				continue
			}
			gvks := operationGVKs(op)
			hasGVK := len(gvks) > 0
			keptGVK := false
			for _, entry := range gvks {
				if wanted[entry] {
					keptGVK = true
					break
				}
			}
			action, hasAction := op["x-kubernetes-action"].(string)
			if hasGVK && !keptGVK {
				continue
			}
			if !hasGVK && (!hasAction || action == "") {
				continue
			}
			minimal := make(map[string]interface{})
			if hasAction && action != "" {
				minimal["x-kubernetes-action"] = action
			}
			if rawGVK, ok := op["x-kubernetes-group-version-kind"]; ok {
				minimal["x-kubernetes-group-version-kind"] = rawGVK
			}
			if params := keptOpenAPIV3QueryParams(op["parameters"]); len(params) > 0 {
				minimal["parameters"] = params
			}
			ops[method] = minimal
		}
		if len(ops) > 0 {
			kept[path] = ops
		}
	}
	return kept
}

// hasOpenAPIV3Subresource reports whether {name} is followed by another path
// segment, as in /pods/{name}/status or /pods/{name}/log.
func hasOpenAPIV3Subresource(path string) bool {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if segment == "{name}" && i != len(segments)-1 {
			return true
		}
	}
	return false
}

// operationGVKs returns the x-kubernetes-group-version-kind entries of an
// operation. Upstream operations use a single object, but tolerate the array
// form used by schemas too.
func operationGVKs(op map[string]interface{}) []gvk {
	raw, ok := op["x-kubernetes-group-version-kind"]
	if !ok {
		return nil
	}
	parse := func(value interface{}) (gvk, bool) {
		m, ok := value.(map[string]interface{})
		if !ok {
			return gvk{}, false
		}
		group, _ := m["group"].(string)
		version, _ := m["version"].(string)
		kind, _ := m["kind"].(string)
		return gvk{Group: group, Version: version, Kind: kind}, true
	}
	switch value := raw.(type) {
	case map[string]interface{}:
		if entry, ok := parse(value); ok {
			return []gvk{entry}
		}
	case []interface{}:
		entries := make([]gvk, 0, len(value))
		for _, item := range value {
			if entry, ok := parse(item); ok {
				entries = append(entries, entry)
			}
		}
		return entries
	}
	return nil
}

// keptOpenAPIV3QueryParams filters operation parameters to allowlisted query
// parameters.
func keptOpenAPIV3QueryParams(raw interface{}) []interface{} {
	list, _ := raw.([]interface{})
	var kept []interface{}
	for _, item := range list {
		param, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if in, _ := param["in"].(string); in != "query" {
			continue
		}
		name, _ := param["name"].(string)
		if !keptQueryParams[name] {
			continue
		}
		kept = append(kept, param)
	}
	return kept
}

// addCRDDefinitions adds Swagger 2.0 definitions for the Traefik CRDs q8s
// serves, so a client that discovers the traefik.io group can also resolve
// those kinds through /openapi/v2. The CRD schema is used as-is (it is the
// same schema the read-only CRD API serves); only the kind/list wrapper is
// added. The CRD schema closure has no $refs, so no extra definitions are
// needed.
func addCRDDefinitions(trimmed, crdYAML []byte) ([]byte, error) {
	var doc struct {
		Swagger     string                            `json:"swagger"`
		Info        map[string]interface{}            `json:"info"`
		Paths       map[string]interface{}            `json:"paths"`
		Definitions map[string]map[string]interface{} `json:"definitions"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, fmt.Errorf("parse trimmed swagger: %w", err)
	}
	for _, document := range splitYAMLDocuments(crdYAML) {
		js, err := yaml.YAMLToJSON(document)
		if err != nil {
			return nil, fmt.Errorf("parse CRD document: %w", err)
		}
		var obj map[string]interface{}
		if err := json.Unmarshal(js, &obj); err != nil {
			return nil, fmt.Errorf("decode CRD document: %w", err)
		}
		if obj["kind"] != "CustomResourceDefinition" {
			continue
		}
		if !wantedCRDs[nestedString(obj, "metadata", "name")] {
			continue
		}
		group := nestedString(obj, "spec", "group")
		kind := nestedString(obj, "spec", "names", "kind")
		version, schema := firstServedSchema(obj)
		if group == "" || kind == "" || version == "" || schema == nil {
			return nil, fmt.Errorf("CRD %s has no group, kind, version or schema", nestedString(obj, "metadata", "name"))
		}
		if err := openapiv2.Add(doc.Definitions, group, version, kind, schema, false); err != nil {
			return nil, fmt.Errorf("add CRD %s: %w", nestedString(obj, "metadata", "name"), err)
		}
	}
	return json.Marshal(doc)
}

// addCRDDefinitionsFromList adds the Traefik CRD definitions from an already
// generated CustomResourceDefinitionList instead of the upstream CRD YAML.
// It is used when -crds is omitted, so openapi_v2.json can be regenerated
// without rewriting crds.json.
func addCRDDefinitionsFromList(trimmed, crdListJSON []byte) ([]byte, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(crdListJSON, &list); err != nil {
		return nil, fmt.Errorf("parse existing CRD list: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("existing CRD list has no items")
	}
	var stream []byte
	for i, item := range list.Items {
		if i > 0 {
			stream = append(stream, '\n')
			stream = append(stream, '-', '-', '-', '\n')
		}
		stream = append(stream, item...)
	}
	return addCRDDefinitions(trimmed, stream)
}

// firstServedSchema returns the first served version name and its
// openAPIV3Schema from a decoded CRD.
func firstServedSchema(obj map[string]interface{}) (string, map[string]interface{}) {
	for _, version := range openapiv2.ServedVersions(obj) {
		if version.Name != "" && version.Schema != nil {
			return version.Name, version.Schema
		}
	}
	return "", nil
}

// buildCRDList converts the multi-document Traefik CRD YAML into a
// CustomResourceDefinitionList containing only wantedCRDs, sorted by name.
func buildCRDList(raw []byte) ([]byte, error) {
	var items []map[string]interface{}
	for _, document := range splitYAMLDocuments(raw) {
		js, err := yaml.YAMLToJSON(document)
		if err != nil {
			return nil, fmt.Errorf("parse CRD document: %w", err)
		}
		var obj map[string]interface{}
		if err := json.Unmarshal(js, &obj); err != nil {
			return nil, fmt.Errorf("decode CRD document: %w", err)
		}
		if obj["kind"] != "CustomResourceDefinition" {
			continue
		}
		name := nestedString(obj, "metadata", "name")
		if wantedCRDs[name] {
			items = append(items, obj)
		}
	}
	if len(items) != len(wantedCRDs) {
		return nil, fmt.Errorf("found %d matching CRDs, want %d", len(items), len(wantedCRDs))
	}
	sort.Slice(items, func(i, j int) bool {
		return nestedString(items[i], "metadata", "name") < nestedString(items[j], "metadata", "name")
	})

	list := map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinitionList",
		"metadata":   map[string]interface{}{},
		"items":      items,
	}
	return json.Marshal(list)
}

// splitYAMLDocuments splits a YAML stream on document markers at column 0.
// The marker cannot appear inside an indented block scalar, so a line-based
// split is safe for CRD files.
func splitYAMLDocuments(raw []byte) [][]byte {
	var documents [][]byte
	var current []byte
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		marker := bytes.TrimRight(line, " \t\r\n")
		if bytes.Equal(marker, []byte("---")) || bytes.HasPrefix(marker, []byte("--- ")) {
			if len(bytes.TrimSpace(current)) > 0 {
				documents = append(documents, current)
			}
			current = nil
			continue
		}
		current = append(current, line...)
	}
	if len(bytes.TrimSpace(current)) > 0 {
		documents = append(documents, current)
	}
	return documents
}

func nestedString(obj map[string]interface{}, keys ...string) string {
	var current interface{} = obj
	for _, key := range keys {
		m, ok := current.(map[string]interface{})
		if !ok {
			return ""
		}
		current = m[key]
	}
	s, _ := current.(string)
	return s
}
