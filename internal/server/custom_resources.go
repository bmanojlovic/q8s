package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"

	"q8s/internal/crstore"
)

// handleCustomAPI serves the discovery and resource endpoints of user API
// groups. It is registered on /apis/ and therefore only sees paths the fixed
// q8s routes do not match.
func (s *Server) handleCustomAPI(w http.ResponseWriter, r *http.Request) {
	group, version, rest, ok := parseCustomAPIPath(r.URL.Path)
	if !ok || group == "" {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	store := s.config.CRStore
	if store == nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	if version == "" {
		s.handleCustomGroup(w, r, group)
		return
	}
	if len(rest) == 0 {
		s.handleCustomGroupVersion(w, r, group, version)
		return
	}

	namespace := ""
	plural := ""
	name := ""
	subresource := ""
	if rest[0] == "namespaces" {
		if len(rest) < 3 || len(rest) > 5 {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
			return
		}
		namespace = rest[1]
		plural = rest[2]
		if len(rest) > 3 {
			name = rest[3]
		}
		if len(rest) > 4 {
			subresource = rest[4]
		}
	} else {
		if len(rest) > 3 {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
			return
		}
		plural = rest[0]
		if len(rest) > 1 {
			name = rest[1]
		}
		if len(rest) > 2 {
			subresource = rest[2]
		}
	}
	def, crVersion, found := store.DefinitionFor(group, version, plural)
	if !found {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	s.handleCustomResource(w, r, def, crVersion, namespace, name, subresource)
}

// parseCustomAPIPath splits /apis/<group>[/<version>[/<rest...>]].
func parseCustomAPIPath(path string) (group, version string, rest []string, ok bool) {
	trimmed := strings.TrimPrefix(path, "/apis/")
	if trimmed == path {
		return "", "", nil, false
	}
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		return "", "", nil, false
	}
	parts := strings.Split(trimmed, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", nil, false
		}
	}
	return parts[0], func() string {
		if len(parts) > 1 {
			return parts[1]
		}
		return ""
	}(), parts[minInt(len(parts), 2):], true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Server) handleCustomGroup(w http.ResponseWriter, r *http.Request, group string) {
	store := s.config.CRStore
	versions := store.GroupVersions(group)
	if len(versions) == 0 {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	groupVersions := make([]metav1.GroupVersionForDiscovery, 0, len(versions))
	for _, version := range versions {
		groupVersions = append(groupVersions, metav1.GroupVersionForDiscovery{
			GroupVersion: group + "/" + version,
			Version:      version,
		})
	}
	doc := metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"},
		Name:     group,
		Versions: groupVersions,
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: group + "/" + versions[0],
			Version:      versions[0],
		},
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleCustomGroupVersion(w http.ResponseWriter, r *http.Request, group, version string) {
	store := s.config.CRStore
	var resources []metav1.APIResource
	for _, def := range store.Definitions() {
		if def.Group != group {
			continue
		}
		v, ok := def.ServedVersion(version)
		if !ok {
			continue
		}
		res := metav1.APIResource{
			Name:         def.Plural,
			SingularName: def.Singular,
			Namespaced:   def.Scope != "Cluster",
			Kind:         def.Kind,
			Verbs:        []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			ShortNames:   def.ShortNames,
			Categories:   def.Categories,
		}
		resources = append(resources, res)
		if v.StatusSubresource {
			resources = append(resources, metav1.APIResource{
				Name:         def.Plural + "/status",
				SingularName: "",
				Namespaced:   def.Scope != "Cluster",
				Kind:         def.Kind,
				Verbs:        []string{"get", "update", "patch"},
			})
		}
	}
	if len(resources) == 0 {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	sort.Slice(resources, func(i, j int) bool { return resources[i].Name < resources[j].Name })
	doc := metav1.APIResourceList{
		TypeMeta:     metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"},
		GroupVersion: group + "/" + version,
		APIResources: resources,
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name, subresource string) {
	if subresource != "" && subresource != "status" {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	if subresource == "status" && !version.StatusSubresource {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	clusterScoped := def.Scope == "Cluster"
	if clusterScoped && namespace != "" {
		// A namespaced path for a cluster-scoped resource does not exist, as
		// in the kube-apiserver.
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	if !clusterScoped && namespace == "" && name != "" {
		// A namespaced resource has no cluster-scoped object path; the
		// collection path stays the all-namespaces list and watch.
		s.respondStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	if watchRequested(r) && r.Method == http.MethodGet {
		s.serveCustomWatch(w, r, def, version, namespace, name)
		return
	}

	if name == "" {
		switch r.Method {
		case http.MethodGet:
			s.listCustomResources(w, r, def, version, namespace)
		case http.MethodPost:
			if !clusterScoped && namespace == "" {
				s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the server does not allow this method on the requested resource")
				return
			}
			s.createCustomResource(w, r, def, version, namespace)
		default:
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the server does not allow this method on the requested resource")
		}
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getCustomResource(w, r, def, version, namespace, name)
	case http.MethodPut:
		s.updateCustomResource(w, r, def, version, namespace, name, subresource == "status")
	case http.MethodPatch:
		s.patchCustomResource(w, r, def, version, namespace, name, subresource == "status")
	case http.MethodDelete:
		if subresource != "" {
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the server does not allow this method on the requested resource")
			return
		}
		s.deleteCustomResource(w, r, def, version, namespace, name)
	default:
		s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the server does not allow this method on the requested resource")
	}
}

func (s *Server) listCustomResources(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace string) {
	labelSel, err := parseLabelSelector(r.URL.Query().Get("labelSelector"))
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "unable to parse labelSelector: %s", err.Error())
		return
	}
	fieldSel, err := parseFieldSelector(r.URL.Query().Get("fieldSelector"), "")
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
	items := s.config.CRStore.ListObjects(def.Group, def.Plural, namespace)
	items = filterCustomObjects(items, labelSel, fieldSel)
	rv := s.config.CRStore.ResourceVersionString()
	if isTableRequest(r) {
		encodeTable(w, customResourcesToTable(def, version, items, rv))
		return
	}
	for _, item := range items {
		normalizeCustomObject(item, def.Group, version.Name, def.Kind)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"apiVersion": def.Group + "/" + version.Name,
		"kind":       def.ListKind,
		"metadata":   map[string]interface{}{"resourceVersion": rv},
		"items":      items,
	})
}

func (s *Server) getCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name string) {
	obj, err := s.config.CRStore.GetObject(def.Group, def.Plural, namespace, name)
	if err != nil {
		s.respondCustomError(w, err, http.StatusNotFound, "NotFound")
		return
	}
	normalizeCustomObject(obj, def.Group, version.Name, def.Kind)
	if isTableRequest(r) {
		encodeTable(w, customResourcesToTable(def, version, []*unstructured.Unstructured{obj}, obj.GetResourceVersion()))
		return
	}
	writeJSON(w, http.StatusOK, obj)
}

func (s *Server) createCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	if len(body) > crstore.MaxObjectBytes {
		s.respondStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge",
			"request body exceeds %d bytes", crstore.MaxObjectBytes)
		return
	}
	duplicates := duplicateFieldErrors(body)
	var obj unstructured.Unstructured
	if err := json.Unmarshal(body, &obj.Object); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "failed to decode custom resource: %s", err)
		return
	}
	if obj.Object == nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "custom resource body must be a JSON object")
		return
	}
	if !s.customTypeMatches(w, &obj, def, version, namespace) {
		return
	}
	if !s.checkCustomFields(w, r, obj.Object, def, version, duplicates) {
		return
	}
	if def.Scope == "Cluster" {
		obj.SetNamespace("")
	}
	if !s.objectIdentityMatchesURL(w, &obj, namespace, "") {
		return
	}
	if err := validateCustomObjectName(obj.GetName()); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return
	}
	if def.Scope != "Cluster" {
		if _, err := s.config.Store.GetNamespace(namespace); err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "namespaces %q not found", namespace)
			return
		}
	}
	if dry {
		created, err := s.config.CRStore.PreviewCreateObject(def.Group, def.Plural, &obj)
		if err != nil {
			s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		normalizeCustomObject(created, def.Group, version.Name, def.Kind)
		writeJSON(w, http.StatusCreated, created)
		return
	}
	created, err := s.config.CRStore.CreateObject(def.Group, def.Plural, &obj)
	if err != nil {
		s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	normalizeCustomObject(created, def.Group, version.Name, def.Kind)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) updateCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name string, statusOnly bool) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	existing, err := s.config.CRStore.GetObject(def.Group, def.Plural, namespace, name)
	if err != nil {
		s.respondCustomError(w, err, http.StatusNotFound, "NotFound")
		return
	}
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	if len(body) > crstore.MaxObjectBytes {
		s.respondStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge",
			"request body exceeds %d bytes", crstore.MaxObjectBytes)
		return
	}
	var duplicates []error
	if !statusOnly {
		duplicates = duplicateFieldErrors(body)
	}
	var obj unstructured.Unstructured
	if err := json.Unmarshal(body, &obj.Object); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "failed to decode custom resource: %s", err)
		return
	}
	if obj.Object == nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "custom resource body must be a JSON object")
		return
	}
	if !s.customTypeMatches(w, &obj, def, version, namespace) {
		return
	}
	if !statusOnly && !s.checkCustomFields(w, r, obj.Object, def, version, duplicates) {
		return
	}
	if def.Scope == "Cluster" {
		obj.SetNamespace("")
	}
	if !s.objectIdentityMatchesURL(w, &obj, namespace, name) {
		return
	}
	expected := obj.GetResourceVersion()
	if expected == "" {
		expected = existing.GetResourceVersion()
	}
	opts := crstore.UpdateOptions{ExpectedRV: expected, StatusOnly: statusOnly, StatusSubresource: version.StatusSubresource}
	if dry {
		updated, err := s.config.CRStore.PreviewUpdateObject(def.Group, def.Plural, &obj, opts)
		if err != nil {
			s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		normalizeCustomObject(updated, def.Group, version.Name, def.Kind)
		writeJSON(w, http.StatusOK, updated)
		return
	}
	updated, err := s.config.CRStore.UpdateObject(def.Group, def.Plural, &obj, opts)
	if err != nil {
		s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	normalizeCustomObject(updated, def.Group, version.Name, def.Kind)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) patchCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name string, statusOnly bool) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	existing, err := s.config.CRStore.GetObject(def.Group, def.Plural, namespace, name)
	if err != nil {
		s.respondCustomError(w, err, http.StatusNotFound, "NotFound")
		return
	}
	var duplicates []error
	if !statusOnly {
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		duplicates = duplicateFieldErrors(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	patched, ok := s.patchUnstructured(w, r, existing)
	if !ok {
		return
	}
	if err := checkCustomObjectSize(patched); err != nil {
		s.respondStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "%s", err.Error())
		return
	}
	if !s.customTypeMatches(w, patched, def, version, namespace) {
		return
	}
	if !statusOnly && !s.checkCustomFields(w, r, patched.Object, def, version, duplicates) {
		return
	}
	if def.Scope == "Cluster" {
		patched.SetNamespace("")
	}
	if !s.objectIdentityMatchesURL(w, patched, namespace, name) {
		return
	}
	expected := patched.GetResourceVersion()
	if expected == "" {
		expected = existing.GetResourceVersion()
	}
	opts := crstore.UpdateOptions{ExpectedRV: expected, StatusOnly: statusOnly, StatusSubresource: version.StatusSubresource}
	if dry {
		updated, err := s.config.CRStore.PreviewUpdateObject(def.Group, def.Plural, patched, opts)
		if err != nil {
			s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		normalizeCustomObject(updated, def.Group, version.Name, def.Kind)
		writeJSON(w, http.StatusOK, updated)
		return
	}
	updated, err := s.config.CRStore.UpdateObject(def.Group, def.Plural, patched, opts)
	if err != nil {
		s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	normalizeCustomObject(updated, def.Group, version.Name, def.Kind)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteCustomResource(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if dry {
		deleted, err := s.config.CRStore.PreviewDeleteObject(def.Group, def.Plural, namespace, name)
		if err != nil {
			s.respondCustomError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		normalizeCustomObject(deleted, def.Group, version.Name, def.Kind)
		writeJSON(w, http.StatusOK, deleted)
		return
	}
	deleted, err := s.config.CRStore.DeleteObject(def.Group, def.Plural, namespace, name)
	if err != nil {
		s.respondCustomError(w, err, http.StatusNotFound, "NotFound")
		return
	}
	normalizeCustomObject(deleted, def.Group, version.Name, def.Kind)
	writeJSON(w, http.StatusOK, deleted)
}

func (s *Server) customTypeMatches(w http.ResponseWriter, obj *unstructured.Unstructured, def *crstore.Definition, version *crstore.Version, namespace string) bool {
	apiVersion := obj.GetAPIVersion()
	kind := obj.GetKind()
	if apiVersion != def.Group+"/"+version.Name {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "apiVersion %q does not match the requested resource %q", apiVersion, def.Group+"/"+version.Name)
		return false
	}
	if kind != def.Kind {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "kind %q does not match the requested resource kind %q", kind, def.Kind)
		return false
	}
	return true
}

func validateCustomObjectName(name string) error {
	if name == "" {
		return fmt.Errorf("metadata.name: name is required")
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("metadata.name: Invalid value: %q: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

func checkCustomObjectSize(obj *unstructured.Unstructured) error {
	data, err := json.Marshal(obj.Object)
	if err != nil {
		return nil
	}
	if len(data) > crstore.MaxObjectBytes {
		return fmt.Errorf("object exceeds %d bytes", crstore.MaxObjectBytes)
	}
	return nil
}

func normalizeCustomObject(obj *unstructured.Unstructured, group, version, kind string) {
	obj.SetAPIVersion(group + "/" + version)
	obj.SetKind(kind)
}

func filterCustomObjects(items []*unstructured.Unstructured, labelSel k8slabels.Selector, fieldSel fieldSelector) []*unstructured.Unstructured {
	if labelSel.Empty() && fieldSel.empty() {
		return items
	}
	out := make([]*unstructured.Unstructured, 0, len(items))
	for _, item := range items {
		if !matchesSelector(item.GetLabels(), labelSel) {
			continue
		}
		if !fieldSel.matches(item) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) serveCustomWatch(w http.ResponseWriter, r *http.Request, def *crstore.Definition, version *crstore.Version, namespace, name string) {
	q := r.URL.Query()
	startRV := 0
	hasRV := false
	if values, ok := q["resourceVersion"]; ok && len(values) > 0 {
		hasRV = true
		if values[0] != "" {
			n, err := strconv.Atoi(values[0])
			if err != nil || n < 0 {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid resourceVersion %q", values[0])
				return
			}
			startRV = n
		}
	}
	labelSel, err := parseLabelSelector(q.Get("labelSelector"))
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "unable to parse labelSelector: %s", err.Error())
		return
	}
	fieldSel, err := parseFieldSelector(q.Get("fieldSelector"), "")
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
	sendInitial := q.Get("sendInitialEvents") == "true"
	events, err := s.config.CRStore.Watch(r.Context(), def.Group, def.Plural, namespace, crstore.WatchOptions{
		StartRV:           startRV,
		NoStartRV:         !hasRV,
		SendInitialEvents: sendInitial,
		APIVersion:        def.Group + "/" + version.Name,
		Kind:              def.Kind,
	})
	if err != nil {
		switch {
		case errors.Is(err, crstore.ErrExpired):
			s.respondStatus(w, http.StatusGone, "Expired", "too old resource version: %s (%s)", q.Get("resourceVersion"), s.config.CRStore.ResourceVersionString())
		case errors.Is(err, crstore.ErrFuture):
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "too large resource version: %s", q.Get("resourceVersion"))
		default:
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		}
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	tableWatch := isTableRequest(r)
	wroteColumns := false
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if tableWatch && ev.Type == "BOOKMARK" {
				continue
			}
			if ev.Type != "BOOKMARK" {
				normalizeCustomObject(ev.Object, def.Group, version.Name, def.Kind)
				if name != "" && ev.Object.GetName() != name {
					continue
				}
				if !matchesSelector(ev.Object.GetLabels(), labelSel) {
					continue
				}
				if !fieldSel.matches(ev.Object) {
					continue
				}
			}
			var raw []byte
			if tableWatch && ev.Type != "BOOKMARK" {
				t := customResourcesToTable(def, version, []*unstructured.Unstructured{ev.Object}, ev.Object.GetResourceVersion())
				if wroteColumns {
					t.ColumnDefinitions = nil
				}
				raw, _ = json.Marshal(t)
				wroteColumns = true
			} else {
				raw, _ = json.Marshal(ev.Object)
			}
			if err := enc.Encode(metav1.WatchEvent{Type: ev.Type, Object: runtime.RawExtension{Raw: raw}}); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// patchUnstructured applies a merge patch or RFC 6902 JSON Patch to existing.
// The apply content type is handled earlier by applyMiddleware.
func (s *Server) patchUnstructured(w http.ResponseWriter, r *http.Request, existing *unstructured.Unstructured) (*unstructured.Unstructured, bool) {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil, false
	}
	patched := existing.DeepCopy()
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "application/json-patch+json" {
		var ops []map[string]interface{}
		if err := json.Unmarshal(body, &ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, false
		}
		if err := applyJSONPatch(patched.Object, ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, false
		}
		return patched, true
	}
	var overlay map[string]interface{}
	if err := json.Unmarshal(body, &overlay); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return nil, false
	}
	mergePatch(patched.Object, overlay)
	return patched, true
}

// mergePatch applies an RFC 7386 JSON merge patch. Unlike jsonMerge it
// replaces arrays and removes members whose value is null.
func mergePatch(dst, patch map[string]interface{}) {
	for key, value := range patch {
		if value == nil {
			delete(dst, key)
			continue
		}
		if child, ok := value.(map[string]interface{}); ok {
			existing, _ := dst[key].(map[string]interface{})
			if existing == nil {
				existing = map[string]interface{}{}
			}
			mergePatch(existing, child)
			dst[key] = existing
			continue
		}
		dst[key] = value
	}
}

func (s *Server) respondCustomError(w http.ResponseWriter, err error, code int, reason string) {
	msg := cleanCustomError(err)
	switch {
	case errors.Is(err, crstore.ErrNotFound):
		code, reason = http.StatusNotFound, "NotFound"
	case errors.Is(err, crstore.ErrAlreadyExists):
		code, reason = http.StatusConflict, "AlreadyExists"
	case errors.Is(err, crstore.ErrConflict):
		code, reason = http.StatusConflict, "Conflict"
	case errors.Is(err, crstore.ErrInvalid):
		code, reason = http.StatusUnprocessableEntity, "Invalid"
	case errors.Is(err, crstore.ErrPersist):
		code, reason = http.StatusInternalServerError, "InternalError"
	}
	s.respondStatus(w, code, reason, "%s", msg)
}

func cleanCustomError(err error) string {
	msg := err.Error()
	for _, prefix := range []string{
		"crstore: invalid: ",
		"crstore: not found: ",
		"crstore: already exists: ",
		"crstore: conflict: ",
		"crstore: could not persist change: ",
	} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return msg
}

func writeJSON(w http.ResponseWriter, code int, value interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(value)
}

// --- custom resource table output ---

func customResourcesToTable(def *crstore.Definition, version *crstore.Version, items []*unstructured.Unstructured, rv string) *table {
	columns := []columnDef{{Name: "Name", Type: "string", Format: "name", Description: "Name", Priority: 0}}
	for _, col := range version.Columns {
		columns = append(columns, columnDef{
			Name:        col.Name,
			Type:        col.Type,
			Format:      col.Format,
			Description: col.Description,
			Priority:    col.Priority,
		})
	}
	columns = append(columns, columnDef{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0})
	t := newTable(rv, columns)
	for _, item := range items {
		cells := []interface{}{item.GetName()}
		for _, col := range version.Columns {
			segs, ok := parseJSONPath(col.JSONPath)
			var value interface{}
			found := false
			if ok {
				value, found = lookupJSONPath(item.Object, segs)
			}
			cells = append(cells, printerCell(col, value, found))
		}
		cells = append(cells, age(item.GetCreationTimestamp().Time))
		t.Rows = append(t.Rows, tableRow{
			Cells: cells,
			Object: partialMeta{
				Kind:       def.Kind,
				APIVersion: def.Group + "/" + version.Name,
				Metadata: metav1.ObjectMeta{
					Name:              item.GetName(),
					Namespace:         item.GetNamespace(),
					UID:               item.GetUID(),
					ResourceVersion:   item.GetResourceVersion(),
					CreationTimestamp: item.GetCreationTimestamp(),
				},
			},
		})
	}
	return t
}

func printerCell(col crstore.PrinterColumn, value interface{}, found bool) interface{} {
	if !found || value == nil {
		return "<none>"
	}
	switch col.Type {
	case "integer":
		switch n := value.(type) {
		case float64:
			return int64(n)
		case int64:
			return n
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i
			}
		}
	case "number":
		switch n := value.(type) {
		case float64:
			return n
		case int64:
			return n
		case json.Number:
			if f, err := n.Float64(); err == nil {
				return f
			}
		}
	case "boolean":
		if b, ok := value.(bool); ok {
			return b
		}
	case "date":
		if s, ok := value.(string); ok {
			if parsed, err := time.Parse(time.RFC3339, s); err == nil {
				return parsed.UTC().Format(time.RFC3339)
			}
			return s
		}
	}
	if s, ok := value.(string); ok {
		return s
	}
	if m, ok := value.(map[string]interface{}); ok {
		data, _ := json.Marshal(m)
		return string(data)
	}
	return fmt.Sprint(value)
}

type jsonPathSegment struct {
	field string
	index int
	array bool
}

func parseJSONPath(path string) ([]jsonPathSegment, bool) {
	if !strings.HasPrefix(path, ".") {
		return nil, false
	}
	var out []jsonPathSegment
	for i := 0; i < len(path); {
		switch path[i] {
		case '.':
			i++
			start := i
			for i < len(path) && path[i] != '.' && path[i] != '[' {
				i++
			}
			if start == i {
				return nil, false
			}
			out = append(out, jsonPathSegment{field: path[start:i]})
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil, false
			}
			index, err := strconv.Atoi(path[i+1 : i+end])
			if err != nil || index < 0 {
				return nil, false
			}
			out = append(out, jsonPathSegment{index: index, array: true})
			i += end + 1
		default:
			return nil, false
		}
	}
	return out, len(out) > 0
}

func lookupJSONPath(obj map[string]interface{}, segs []jsonPathSegment) (interface{}, bool) {
	var current interface{} = obj
	for _, seg := range segs {
		if seg.array {
			list, ok := current.([]interface{})
			if !ok || seg.index >= len(list) {
				return nil, false
			}
			current = list[seg.index]
			continue
		}
		m, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		value, ok := m[seg.field]
		if !ok {
			return nil, false
		}
		current = value
	}
	return current, true
}

// customAPIGroups returns the discovery entries for user API groups.
func (s *Server) customAPIGroups() []metav1.APIGroup {
	store := s.config.CRStore
	if store == nil {
		return nil
	}
	var groups []metav1.APIGroup
	for _, group := range store.Groups() {
		versions := store.GroupVersions(group)
		if len(versions) == 0 {
			continue
		}
		groupVersions := make([]metav1.GroupVersionForDiscovery, 0, len(versions))
		for _, version := range versions {
			groupVersions = append(groupVersions, metav1.GroupVersionForDiscovery{
				GroupVersion: group + "/" + version,
				Version:      version,
			})
		}
		groups = append(groups, metav1.APIGroup{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"},
			Name:     group,
			Versions: groupVersions,
			PreferredVersion: metav1.GroupVersionForDiscovery{
				GroupVersion: group + "/" + versions[0],
				Version:      versions[0],
			},
		})
	}
	return groups
}
