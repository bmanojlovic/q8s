package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	coordinationv1 "k8s.io/api/coordination/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	jsonser "k8s.io/apimachinery/pkg/runtime/serializer/json"
	kjson "sigs.k8s.io/json"

	"q8s/internal/crstore"
)

const (
	fieldValidationIgnore = "Ignore"
	fieldValidationWarn   = "Warn"
	fieldValidationStrict = "Strict"
)

// fieldValidationMode reads the fieldValidation query parameter. Missing and
// empty mean Warn, as in kube-apiserver; any other value is rejected.
func fieldValidationMode(r *http.Request) (string, error) {
	mode := r.URL.Query().Get("fieldValidation")
	if mode == "" {
		return fieldValidationWarn, nil
	}
	switch mode {
	case fieldValidationIgnore, fieldValidationWarn, fieldValidationStrict:
		return mode, nil
	default:
		return "", fmt.Errorf("fieldValidation must be one of \"Ignore\", \"Warn\", or \"Strict\"")
	}
}

func addFieldValidationWarning(w http.ResponseWriter, message string) {
	w.Header().Add("Warning", fmt.Sprintf("299 - %q", message))
}

func strictDecodingError(kind, version string, problems []error) error {
	return fmt.Errorf("%s in version %q cannot be handled as a %s: %w",
		kind, version, kind, runtime.NewStrictDecodingError(problems))
}

func (s *Server) addFieldValidationProblems(w http.ResponseWriter, mode, kind, version string, problems []error) bool {
	if len(problems) == 0 {
		return true
	}
	switch mode {
	case fieldValidationStrict:
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", strictDecodingError(kind, version, problems).Error())
		return false
	case fieldValidationWarn:
		for _, problem := range problems {
			addFieldValidationWarning(w, problem.Error())
		}
	}
	return true
}

func strictProblems(err error) ([]error, bool) {
	strictErr, ok := runtime.AsStrictDecodingError(err)
	if !ok {
		return nil, false
	}
	return strictErr.Errors(), true
}

func objectKindVersion(obj runtime.Object, gvk *schema.GroupVersionKind) (string, string) {
	if gvk != nil && gvk.Kind != "" {
		return gvk.Kind, gvk.Version
	}
	if kinds, _, err := scheme.ObjectKinds(obj); err == nil && len(kinds) > 0 {
		return kinds[0].Kind, kinds[0].Version
	}
	if tm, ok := obj.(interface{ GetObjectKind() schema.ObjectKind }); ok {
		g := tm.GetObjectKind().GroupVersionKind()
		if g.Kind != "" {
			return g.Kind, g.Version
		}
	}
	return "", ""
}

// decodeChecked decodes data into obj with strict field checking according to
// the request's fieldValidation query parameter. It writes a 400 response and
// returns false when the handler must stop. On Warn it adds one Warning header
// per strict problem and returns true with obj populated.
func (s *Server) decodeChecked(w http.ResponseWriter, r *http.Request, data []byte, obj runtime.Object) bool {
	mode, err := fieldValidationMode(r)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return false
	}
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "" {
		ct = "application/json"
	}
	info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), ct)
	if !ok {
		info, _ = runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), "application/json")
	}
	serializer := info.Serializer
	if info.StrictSerializer != nil {
		serializer = info.StrictSerializer
	}
	decoded, gvk, err := serializer.Decode(data, nil, obj)
	if err != nil {
		if problems, isStrict := strictProblems(err); isStrict {
			kind, version := objectKindVersion(obj, gvk)
			if decoded != nil {
				if k, v := objectKindVersion(decoded, gvk); k != "" {
					kind, version = k, v
				}
			}
			return s.addFieldValidationProblems(w, mode, kind, version, problems)
		}
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return false
	}
	return true
}

var strictJSONSerializer = jsonser.NewSerializerWithOptions(jsonser.SimpleMetaFactory{}, scheme, scheme, jsonser.SerializerOptions{Strict: true})

// decodeStrictJSON decodes data into obj as strict JSON and returns the
// non-fatal strict problems separately.
func decodeStrictJSON(data []byte, obj runtime.Object) ([]error, error) {
	_, _, err := strictJSONSerializer.Decode(data, nil, obj)
	if err != nil {
		if problems, ok := strictProblems(err); ok {
			return problems, nil
		}
		return nil, err
	}
	return nil, nil
}

// duplicateFieldErrors reports duplicate JSON object fields in data.
func duplicateFieldErrors(data []byte) []error {
	var value interface{}
	problems, err := kjson.UnmarshalStrict(data, &value, kjson.DisallowDuplicateFields)
	if err != nil {
		return nil
	}
	return problems
}

// newApplyValidationObject returns the typed object an apply request's kind
// decodes into, or nil for kinds q8s treats as unstructured.
func newApplyValidationObject(apiVersion, kind string) runtime.Object {
	gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
	if obj, err := scheme.New(gvk); err == nil {
		return obj
	}
	switch gvk.GroupKind() {
	case schema.GroupKind{Group: "coordination.k8s.io", Kind: "Lease"}:
		return &coordinationv1.Lease{}
	case schema.GroupKind{Group: "storage.k8s.io", Kind: "StorageClass"}:
		return &storagev1.StorageClass{}
	default:
		return nil
	}
}

// validateApplyFields checks the whole applied object before apply turns it
// into a create or patch, so fields the apply translation ignores are still
// reported. It returns the cleaned JSON body and false when the request failed.
func (s *Server) validateApplyFields(w http.ResponseWriter, r *http.Request, apiVersion, kind string, js []byte, applied map[string]interface{}, duplicates []error) ([]byte, bool) {
	mode, err := fieldValidationMode(r)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return nil, false
	}
	problems := append([]error(nil), duplicates...)
	changed := false
	if target := newApplyValidationObject(apiVersion, kind); target != nil {
		strictErrs, decodeErr := decodeStrictJSON(js, target)
		if decodeErr != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", decodeErr.Error())
			return nil, false
		}
		for _, problem := range strictErrs {
			problems = append(problems, problem)
			if !strings.HasPrefix(problem.Error(), "unknown field ") {
				continue
			}
			if fieldErr, ok := problem.(kjson.FieldError); ok {
				if removeJSONPath(applied, fieldErr.FieldPath()) {
					changed = true
				}
			}
		}
	}
	if len(problems) > 0 {
		sort.SliceStable(problems, func(i, j int) bool { return problems[i].Error() < problems[j].Error() })
		gvk := schema.FromAPIVersionAndKind(apiVersion, kind)
		if !s.addFieldValidationProblems(w, mode, kind, gvk.Version, problems) {
			return nil, false
		}
	}
	if changed {
		clean, err := json.Marshal(applied)
		if err != nil {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "encode apply body: %s", err.Error())
			return nil, false
		}
		js = clean
	}
	return js, true
}

// checkCustomFields applies schema pruning to a custom resource and reports
// unknown fields and duplicates according to fieldValidation. Unknown fields
// are always removed when the version has a schema.
func (s *Server) checkCustomFields(w http.ResponseWriter, r *http.Request, object map[string]interface{}, def *crstore.Definition, version *crstore.Version, extra []error) bool {
	mode, err := fieldValidationMode(r)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return false
	}
	problems := append([]error(nil), extra...)
	if version.Schema != nil {
		problems = append(problems, pruneCustomObject(object, version.Schema)...)
	}
	if len(problems) == 0 {
		return true
	}
	sort.SliceStable(problems, func(i, j int) bool { return problems[i].Error() < problems[j].Error() })
	return s.addFieldValidationProblems(w, mode, def.Kind, version.Name, problems)
}

func pruneCustomObject(object map[string]interface{}, schema map[string]interface{}) []error {
	var problems []error
	if meta, ok := object["metadata"].(map[string]interface{}); ok {
		problems = append(problems, pruneCustomMetadata(meta)...)
	}
	preserve, _ := schema["x-kubernetes-preserve-unknown-fields"].(bool)
	if preserve {
		return problems
	}
	walkCustomSchema(object, schema, "", true, &problems)
	return problems
}

func walkCustomSchema(value interface{}, schema map[string]interface{}, path string, root bool, problems *[]error) interface{} {
	if schema == nil {
		return value
	}
	if preserve, _ := schema["x-kubernetes-preserve-unknown-fields"].(bool); preserve {
		return value
	}
	switch node := value.(type) {
	case map[string]interface{}:
		properties, _ := schema["properties"].(map[string]interface{})
		additional, hasAdditional := schema["additionalProperties"]
		additionalSchema, additionalIsSchema := additional.(map[string]interface{})
		additionalBool, _ := additional.(bool)
		keys := make([]string, 0, len(node))
		for key := range node {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := node[key]
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if root {
				switch key {
				case "apiVersion", "kind", "metadata":
					continue
				}
			}
			if propertySchema, ok := properties[key].(map[string]interface{}); ok {
				node[key] = walkCustomSchema(child, propertySchema, childPath, false, problems)
				continue
			}
			if hasAdditional && additionalIsSchema && len(additionalSchema) > 0 {
				node[key] = walkCustomSchema(child, additionalSchema, childPath, false, problems)
				continue
			}
			if hasAdditional && additionalIsSchema && len(additionalSchema) == 0 {
				continue
			}
			if hasAdditional && additionalBool {
				continue
			}
			delete(node, key)
			*problems = append(*problems, fmt.Errorf("unknown field %q", childPath))
		}
	case []interface{}:
		items, _ := schema["items"].(map[string]interface{})
		if items != nil {
			for i := range node {
				node[i] = walkCustomSchema(node[i], items, fmt.Sprintf("%s[%d]", path, i), false, problems)
			}
		}
	}
	return value
}

func pruneCustomMetadata(meta map[string]interface{}) []error {
	data, err := json.Marshal(meta)
	if err != nil {
		return nil
	}
	problems, err := kjson.UnmarshalStrict(data, &metav1.ObjectMeta{}, kjson.DisallowUnknownFields)
	if err != nil {
		return nil
	}
	var out []error
	for _, problem := range problems {
		fieldErr, ok := problem.(kjson.FieldError)
		path := ""
		if ok {
			path = fieldErr.FieldPath()
		}
		if path == "" {
			continue
		}
		out = append(out, fmt.Errorf("unknown field %q", "metadata."+path))
		removeJSONPath(meta, path)
	}
	return out
}

type jsonPathToken struct {
	key     string
	index   int
	isIndex bool
}

func parseValidationJSONPath(path string) []jsonPathToken {
	var tokens []jsonPathToken
	for i := 0; i < len(path); {
		switch path[i] {
		case '.':
			i++
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil
			}
			n, err := strconv.Atoi(path[i+1 : i+end])
			if err != nil {
				return nil
			}
			tokens = append(tokens, jsonPathToken{index: n, isIndex: true})
			i += end + 1
		default:
			j := i
			for j < len(path) && path[j] != '.' && path[j] != '[' {
				j++
			}
			tokens = append(tokens, jsonPathToken{key: path[i:j]})
			i = j
		}
	}
	return tokens
}

func removeJSONPath(root interface{}, path string) bool {
	tokens := parseValidationJSONPath(path)
	if len(tokens) == 0 || tokens[len(tokens)-1].isIndex {
		return false
	}
	current := root
	for _, token := range tokens[:len(tokens)-1] {
		if token.isIndex {
			list, ok := current.([]interface{})
			if !ok || token.index < 0 || token.index >= len(list) {
				return false
			}
			current = list[token.index]
			continue
		}
		object, ok := current.(map[string]interface{})
		if !ok {
			return false
		}
		current = object[token.key]
	}
	object, ok := current.(map[string]interface{})
	if !ok {
		return false
	}
	last := tokens[len(tokens)-1].key
	if _, ok := object[last]; !ok {
		return false
	}
	delete(object, last)
	return true
}
