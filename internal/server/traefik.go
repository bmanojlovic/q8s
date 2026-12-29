package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	"q8s/internal/fsutil"
	"q8s/internal/names"
	"q8s/internal/traefik"
)

// --- strict decoding ---

// decodeTraefikStrict decodes a create/update body into one of the Traefik
// subset types. DisallowUnknownFields makes a field outside the subset a 422
// naming it, rather than silently dropping configuration the user asked for.
func (s *Server) decodeTraefikStrict(w http.ResponseWriter, r *http.Request, obj interface{}) bool {
	body, ok := s.readBody(w, r)
	if !ok {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(obj); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "failed to decode %T: %s", obj, err.Error())
		return false
	}
	return true
}

func unmarshalTraefikStrict(data []byte, obj interface{}) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(obj)
}

// --- Middleware API ---

func (s *Server) handleMiddlewares(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*traefik.Middleware { return s.config.Store.Middlewares(ns) }, middlewaresToTable,
				func(items []traefik.Middleware) *traefik.MiddlewareList {
					return &traefik.MiddlewareList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "MiddlewareList"}, Items: items}
				})
			return
		}
		mw, err := s.config.Store.GetMiddleware(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if isTableRequest(r) {
			encodeTable(w, middlewaresToTable([]*traefik.Middleware{mw}, s.rv()))
			return
		}
		encode(w, mw, http.StatusOK)
	case http.MethodPost:
		var mw traefik.Middleware
		if !s.decodeTraefikStrict(w, r, &mw) {
			return
		}
		mw.APIVersion = traefik.APIVersion
		mw.Kind = "Middleware"
		if !s.objectIdentityMatchesURL(w, &mw, ns, "") {
			return
		}
		if err := validateName("namespace", mw.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", mw.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateMiddleware(&mw); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Middleware", ns, mw.Name, forwardAuthHostAccessReasons(&mw)) {
			return
		}
		if dry {
			if _, err := s.config.Store.GetMiddleware(ns, mw.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"middleware %q already exists in namespace %q", mw.Name, ns)
				return
			}
			s.dryRunCreated(&mw)
			encode(w, &mw, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateMiddleware(&mw)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.generateMiddlewareConfig(created)
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		var mw traefik.Middleware
		if !s.decodeTraefikStrict(w, r, &mw) {
			return
		}
		mw.APIVersion = traefik.APIVersion
		mw.Kind = "Middleware"
		if !s.objectIdentityMatchesURL(w, &mw, ns, name) {
			return
		}
		if err := validateName("namespace", mw.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", mw.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateMiddleware(&mw); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Middleware", ns, mw.Name, forwardAuthHostAccessReasons(&mw)) {
			return
		}
		if dry {
			existing, err := s.config.Store.GetMiddleware(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&mw, existing)
			encode(w, &mw, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateMiddleware(&mw)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		s.generateMiddlewareConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		existing, err := s.config.Store.GetMiddleware(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		patched, ok := s.patchTraefikObject(w, r, existing, ns, name, "middleware")
		if !ok {
			return
		}
		mw, ok := patched.(*traefik.Middleware)
		if !ok {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "unexpected patched Middleware type")
			return
		}
		mw.APIVersion = traefik.APIVersion
		mw.Kind = "Middleware"
		if err := validateMiddleware(mw); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Middleware", ns, mw.Name, forwardAuthHostAccessReasons(mw)) {
			return
		}
		if dry {
			s.dryRunUpdated(mw, existing)
			encode(w, mw, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateMiddleware(mw)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.generateMiddlewareConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Middlewares(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, mw := range s.config.Store.Middlewares(ns) {
						names = append(names, mw.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Middleware", ns, n, s.deleteMiddlewareByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetMiddleware(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Middleware", ns, name, s.deleteMiddlewareByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- TLSOption API ---

func (s *Server) handleTLSOptions(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*traefik.TLSOption { return s.config.Store.TLSOptions(ns) }, tlsOptionsToTable,
				func(items []traefik.TLSOption) *traefik.TLSOptionList {
					return &traefik.TLSOptionList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "TLSOptionList"}, Items: items}
				})
			return
		}
		opt, err := s.config.Store.GetTLSOption(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if isTableRequest(r) {
			encodeTable(w, tlsOptionsToTable([]*traefik.TLSOption{opt}, s.rv()))
			return
		}
		encode(w, opt, http.StatusOK)
	case http.MethodPost:
		var opt traefik.TLSOption
		if !s.decodeTraefikStrict(w, r, &opt) {
			return
		}
		opt.APIVersion = traefik.APIVersion
		opt.Kind = "TLSOption"
		if !s.objectIdentityMatchesURL(w, &opt, ns, "") {
			return
		}
		if err := validateName("namespace", opt.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", opt.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateTLSOption(&opt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			if _, err := s.config.Store.GetTLSOption(ns, opt.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"tlsoption %q already exists in namespace %q", opt.Name, ns)
				return
			}
			s.dryRunCreated(&opt)
			encode(w, &opt, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateTLSOption(&opt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.generateTLSOptionConfig(created)
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		var opt traefik.TLSOption
		if !s.decodeTraefikStrict(w, r, &opt) {
			return
		}
		opt.APIVersion = traefik.APIVersion
		opt.Kind = "TLSOption"
		if !s.objectIdentityMatchesURL(w, &opt, ns, name) {
			return
		}
		if err := validateName("namespace", opt.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", opt.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateTLSOption(&opt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			existing, err := s.config.Store.GetTLSOption(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&opt, existing)
			encode(w, &opt, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateTLSOption(&opt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		s.generateTLSOptionConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		existing, err := s.config.Store.GetTLSOption(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		patched, ok := s.patchTraefikObject(w, r, existing, ns, name, "tlsoption")
		if !ok {
			return
		}
		opt, ok := patched.(*traefik.TLSOption)
		if !ok {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "unexpected patched TLSOption type")
			return
		}
		opt.APIVersion = traefik.APIVersion
		opt.Kind = "TLSOption"
		if err := validateTLSOption(opt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(opt, existing)
			encode(w, opt, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateTLSOption(opt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.generateTLSOptionConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.TLSOptions(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, opt := range s.config.Store.TLSOptions(ns) {
						names = append(names, opt.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "TLSOption", ns, n, s.deleteTLSOptionByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetTLSOption(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "TLSOption", ns, name, s.deleteTLSOptionByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- IngressRouteTCP API ---

func (s *Server) handleIngressRouteTCPs(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*traefik.IngressRouteTCP { return s.config.Store.IngressRouteTCPs(ns) }, ingressRouteTCPsToTable,
				func(items []traefik.IngressRouteTCP) *traefik.IngressRouteTCPList {
					return &traefik.IngressRouteTCPList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "IngressRouteTCPList"}, Items: items}
				})
			return
		}
		irt, err := s.config.Store.GetIngressRouteTCP(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if isTableRequest(r) {
			encodeTable(w, ingressRouteTCPsToTable([]*traefik.IngressRouteTCP{irt}, s.rv()))
			return
		}
		encode(w, irt, http.StatusOK)
	case http.MethodPost:
		var irt traefik.IngressRouteTCP
		if !s.decodeTraefikStrict(w, r, &irt) {
			return
		}
		irt.APIVersion = traefik.APIVersion
		irt.Kind = "IngressRouteTCP"
		if !s.objectIdentityMatchesURL(w, &irt, ns, "") {
			return
		}
		if err := validateName("namespace", irt.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", irt.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateIngressRouteTCP(&irt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.ingressRouteTCPConflict(&irt); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if dry {
			if _, err := s.config.Store.GetIngressRouteTCP(ns, irt.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"ingressroutetcp %q already exists in namespace %q", irt.Name, ns)
				return
			}
			s.dryRunCreated(&irt)
			encode(w, &irt, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateIngressRouteTCP(&irt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.generateTCPConfig(created)
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		var irt traefik.IngressRouteTCP
		if !s.decodeTraefikStrict(w, r, &irt) {
			return
		}
		irt.APIVersion = traefik.APIVersion
		irt.Kind = "IngressRouteTCP"
		if !s.objectIdentityMatchesURL(w, &irt, ns, name) {
			return
		}
		if err := validateName("namespace", irt.Namespace); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", irt.Name); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateIngressRouteTCP(&irt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.ingressRouteTCPConflict(&irt); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if dry {
			existing, err := s.config.Store.GetIngressRouteTCP(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&irt, existing)
			encode(w, &irt, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateIngressRouteTCP(&irt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		s.generateTCPConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		existing, err := s.config.Store.GetIngressRouteTCP(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		patched, ok := s.patchTraefikObject(w, r, existing, ns, name, "ingressroutetcp")
		if !ok {
			return
		}
		irt, ok := patched.(*traefik.IngressRouteTCP)
		if !ok {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "unexpected patched IngressRouteTCP type")
			return
		}
		irt.APIVersion = traefik.APIVersion
		irt.Kind = "IngressRouteTCP"
		if err := validateIngressRouteTCP(irt); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.ingressRouteTCPConflict(irt); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(irt, existing)
			encode(w, irt, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateIngressRouteTCP(irt)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.generateTCPConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.IngressRouteTCPs(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, irt := range s.config.Store.IngressRouteTCPs(ns) {
						names = append(names, irt.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "IngressRouteTCP", ns, n, s.deleteIngressRouteTCPByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetIngressRouteTCP(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "IngressRouteTCP", ns, name, s.deleteIngressRouteTCPByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// patchTraefikObject applies a merge or JSON patch to an object's JSON view,
// decodes the result strictly into a fresh value of the same type, and checks
// that the patch did not change its identity. It returns the patched object
// as an interface; the caller type-asserts it back.
func (s *Server) patchTraefikObject(w http.ResponseWriter, r *http.Request, existing interface{}, ns, name, kind string) (interface{}, bool) {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil, false
	}
	base, err := toJSONMap(existing)
	if err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		return nil, false
	}
	if isJSONPatch(r) {
		var ops []map[string]interface{}
		if err := json.Unmarshal(body, &ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, false
		}
		if err := applyJSONPatch(base, ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, false
		}
	} else {
		var overlay map[string]interface{}
		if err := json.Unmarshal(body, &overlay); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, false
		}
		applyPatchOverlay(r, base, overlay)
	}
	merged, err := json.Marshal(base)
	if err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		return nil, false
	}

	var patched interface{}
	switch kind {
	case "middleware":
		patched = &traefik.Middleware{}
	case "tlsoption":
		patched = &traefik.TLSOption{}
	case "ingressroutetcp":
		patched = &traefik.IngressRouteTCP{}
	default:
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "unknown object kind %q", kind)
		return nil, false
	}
	if err := unmarshalTraefikStrict(merged, patched); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return nil, false
	}
	meta, ok := patched.(metav1.Object)
	if !ok {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "patched object has no metadata")
		return nil, false
	}
	if !s.objectIdentityMatchesURL(w, meta, ns, name) {
		return nil, false
	}
	if err := validateName("namespace", meta.GetNamespace()); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return nil, false
	}
	if err := validateName("name", meta.GetName()); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return nil, false
	}
	return patched, true
}

func toJSONMap(obj interface{}) (map[string]interface{}, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var base map[string]interface{}
	if err := json.Unmarshal(data, &base); err != nil {
		return nil, err
	}
	return base, nil
}

// --- routing entry points ---

func (s *Server) handleTraefikNamespaced(w http.ResponseWriter, r *http.Request) {
	ns, resource, name, ok := parseTraefikNamespaceResource(r.URL.Path)
	if !ok {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid traefik.io namespace resource path")
		return
	}
	switch resource {
	case "middlewares":
		s.handleMiddlewares(w, r, ns, name)
	case "tlsoptions":
		s.handleTLSOptions(w, r, ns, name)
	case "ingressroutetcps":
		s.handleIngressRouteTCPs(w, r, ns, name)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource %q not found", resource)
	}
}

func (s *Server) handleTraefikClusterList(w http.ResponseWriter, r *http.Request, resource string) {
	switch resource {
	case "middlewares":
		respondList(w, r, s, s.config.Store.AllMiddlewares, middlewaresToTable,
			func(items []traefik.Middleware) *traefik.MiddlewareList {
				return &traefik.MiddlewareList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "MiddlewareList"}, Items: items}
			})
	case "tlsoptions":
		respondList(w, r, s, s.config.Store.AllTLSOptions, tlsOptionsToTable,
			func(items []traefik.TLSOption) *traefik.TLSOptionList {
				return &traefik.TLSOptionList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "TLSOptionList"}, Items: items}
			})
	case "ingressroutetcps":
		respondList(w, r, s, s.config.Store.AllIngressRouteTCPs, ingressRouteTCPsToTable,
			func(items []traefik.IngressRouteTCP) *traefik.IngressRouteTCPList {
				return &traefik.IngressRouteTCPList{TypeMeta: metav1.TypeMeta{APIVersion: traefik.APIVersion, Kind: "IngressRouteTCPList"}, Items: items}
			})
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource %q not found", resource)
	}
}

// --- Traefik dynamic config rendering ---

type middlewareDocument struct {
	HTTP middlewareHTTP `json:"http"`
}

type middlewareHTTP struct {
	Middlewares map[string]middlewareBody `json:"middlewares"`
}

type middlewareBody struct {
	IPAllowList      *traefik.IPAllowList      `json:"ipAllowList,omitempty"`
	RedirectRegex    *traefik.RedirectRegex    `json:"redirectRegex,omitempty"`
	RedirectScheme   *traefik.RedirectScheme   `json:"redirectScheme,omitempty"`
	Headers          *traefik.Headers          `json:"headers,omitempty"`
	ReplacePath      *traefik.ReplacePath      `json:"replacePath,omitempty"`
	ReplacePathRegex *traefik.ReplacePathRegex `json:"replacePathRegex,omitempty"`
	StripPrefix      *traefik.StripPrefix      `json:"stripPrefix,omitempty"`
	StripPrefixRegex *traefik.StripPrefixRegex `json:"stripPrefixRegex,omitempty"`
	AddPrefix        *traefik.AddPrefix        `json:"addPrefix,omitempty"`
	ForwardAuth      *traefik.ForwardAuth      `json:"forwardAuth,omitempty"`
	BasicAuth        *basicAuthFileSpec        `json:"basicAuth,omitempty"`
}

// basicAuthFileSpec is the file-provider shape of a basicAuth Middleware:
// users are inline user:hash strings and there is no Secret reference or
// usersFile path.
type basicAuthFileSpec struct {
	Users        []string `json:"users"`
	Realm        string   `json:"realm,omitempty"`
	RemoveHeader bool     `json:"removeHeader"`
	HeaderField  string   `json:"headerField,omitempty"`
}

type tlsOptionDocument struct {
	TLS tlsOptionConfig `json:"tls"`
}

type tlsOptionConfig struct {
	Options map[string]tlsOptionFileSpec `json:"options"`
}

// tlsOptionFileSpec is the file-provider shape of a TLSOption. It differs
// from traefik.TLSOptionSpec only in clientAuth: the file provider has no
// Secret references and takes the CA PEM content in caFiles instead.
type tlsOptionFileSpec struct {
	MinVersion               string                   `json:"minVersion,omitempty"`
	MaxVersion               string                   `json:"maxVersion,omitempty"`
	CipherSuites             []string                 `json:"cipherSuites,omitempty"`
	CurvePreferences         []string                 `json:"curvePreferences,omitempty"`
	ALPNProtocols            []string                 `json:"alpnProtocols,omitempty"`
	SNIStrict                bool                     `json:"sniStrict,omitempty"`
	PreferServerCipherSuites bool                     `json:"preferServerCipherSuites,omitempty"`
	ClientAuth               *tlsOptionFileClientAuth `json:"clientAuth,omitempty"`
}

type tlsOptionFileClientAuth struct {
	CAFiles        []string `json:"caFiles,omitempty"`
	ClientAuthType string   `json:"clientAuthType,omitempty"`
}

type tcpDocument struct {
	TCP tcpConfig `json:"tcp"`
}

type tcpConfig struct {
	Routers           map[string]tcpRouter           `json:"routers"`
	Services          map[string]tcpService          `json:"services"`
	ServersTransports map[string]tcpServersTransport `json:"serversTransports,omitempty"`
}

// tcpServersTransport carries the PROXY protocol setting for a TCP service.
// Traefik v3 deprecates loadBalancer.proxyProtocol in favour of a
// serversTransport that the service references.
type tcpServersTransport struct {
	ProxyProtocol *traefik.ProxyProtocol `json:"proxyProtocol,omitempty"`
}

type tcpRouter struct {
	EntryPoints []string      `json:"entryPoints,omitempty"`
	Rule        string        `json:"rule"`
	Service     string        `json:"service"`
	TLS         *tcpRouterTLS `json:"tls,omitempty"`
}

type tcpRouterTLS struct {
	Passthrough  bool             `json:"passthrough,omitempty"`
	CertResolver string           `json:"certResolver,omitempty"`
	Domains      []traefik.Domain `json:"domains,omitempty"`
	Options      string           `json:"options,omitempty"`
}

type tcpService struct {
	LoadBalancer tcpLoadBalancer `json:"loadBalancer"`
}

type tcpLoadBalancer struct {
	ServersTransport string      `json:"serversTransport,omitempty"`
	Servers          []tcpServer `json:"servers"`
}

type tcpServer struct {
	Address string `json:"address"`
}

func middlewareFilename(ns, name string) string {
	return names.Host(names.KindMiddlewareFile, ns, name)
}

func legacyMiddlewareFilename(ns, name string) string {
	return names.LegacyHost(names.KindMiddlewareFile, ns, name)
}

func tlsOptionFilename(ns, name string) string {
	return names.Host(names.KindTLSOptionFile, ns, name)
}

func legacyTLSOptionFilename(ns, name string) string {
	return names.LegacyHost(names.KindTLSOptionFile, ns, name)
}

func tcpFilename(ns, name string) string {
	return names.Host(names.KindIngressRouteTCPFile, ns, name)
}

func legacyTCPFilename(ns, name string) string {
	return names.LegacyHost(names.KindIngressRouteTCPFile, ns, name)
}

// generateMiddlewareConfig writes the file-provider config for one
// Middleware. Traefik's file provider names the object <namespace>-<name>,
// which is also what an Ingress middleware reference is rewritten to.
func (s *Server) generateMiddlewareConfig(mw *traefik.Middleware) {
	if s.config.TraefikDir == "" {
		return
	}
	body := middlewareBody{
		IPAllowList:      mw.Spec.IPAllowList,
		RedirectRegex:    mw.Spec.RedirectRegex,
		RedirectScheme:   mw.Spec.RedirectScheme,
		Headers:          mw.Spec.Headers,
		ReplacePath:      mw.Spec.ReplacePath,
		ReplacePathRegex: mw.Spec.ReplacePathRegex,
		StripPrefix:      mw.Spec.StripPrefix,
		StripPrefixRegex: mw.Spec.StripPrefixRegex,
		AddPrefix:        mw.Spec.AddPrefix,
	}
	if mw.Spec.ForwardAuth != nil {
		// The rendered address is the resolved backend, so it must be a copy:
		// the stored object keeps the Service-shaped address the user wrote.
		forwardAuth := *mw.Spec.ForwardAuth
		forwardAuth.Address = s.renderForwardAuthAddress(mw)
		body.ForwardAuth = &forwardAuth
	}
	if mw.Spec.BasicAuth != nil {
		users, err := s.basicAuthUsers(mw.Namespace, mw.Spec.BasicAuth.Secret)
		if err != nil {
			s.basicAuthUsersProblem(mw, err)
			s.removeTraefikConfigFile(middlewareFilename(mw.Namespace, mw.Name))
			s.removeTraefikConfigFile(legacyMiddlewareFilename(mw.Namespace, mw.Name))
			return
		}
		removeHeader := true
		if mw.Spec.BasicAuth.RemoveHeader != nil {
			removeHeader = *mw.Spec.BasicAuth.RemoveHeader
		}
		body.BasicAuth = &basicAuthFileSpec{
			Users:        users,
			Realm:        mw.Spec.BasicAuth.Realm,
			RemoveHeader: removeHeader,
			HeaderField:  mw.Spec.BasicAuth.HeaderField,
		}
	}
	doc := middlewareDocument{HTTP: middlewareHTTP{
		Middlewares: map[string]middlewareBody{
			// The object key stays <ns>-<name>: users write it in Ingress
			// annotations as <ns>-<name>@kubernetescrd.
			names.Host(names.KindMiddlewareKey, mw.Namespace, mw.Name): body,
		},
	}}
	content, err := yaml.Marshal(doc)
	if err != nil {
		fmt.Printf("traefik config: marshal middleware %s/%s: %v\n", mw.Namespace, mw.Name, err)
		return
	}
	perm := os.FileMode(0644)
	if body.BasicAuth != nil {
		// The rendered file carries password hashes, so keep it private.
		perm = 0600
	}
	s.writeTraefikConfigFile(middlewareFilename(mw.Namespace, mw.Name), content, perm)
	s.removeTraefikConfigFile(legacyMiddlewareFilename(mw.Namespace, mw.Name))
}

// basicAuthUsers reads and validates the users key of a basicAuth Secret.
// Errors never include a line or hash.
func (s *Server) basicAuthUsers(ns, name string) ([]string, error) {
	secret, err := s.config.Store.GetSecret(ns, name)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %v", ns, name, err)
	}
	data, ok := secret.Data["users"]
	if !ok {
		return nil, fmt.Errorf("secret %s/%s has no users key", ns, name)
	}
	users, err := parseBasicAuthUsers(data)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s key \"users\": %v", ns, name, err)
	}
	return users, nil
}

// basicAuthUsersProblem records one middleware whose basicAuth users are
// unavailable or invalid. The middleware is not rendered, so Traefik disables
// every router that references it and fails closed.
func (s *Server) basicAuthUsersProblem(mw *traefik.Middleware, err error) {
	message := fmt.Sprintf("basicAuth users unavailable, middleware not rendered: %v", err)
	fmt.Printf("traefik config: middleware %s/%s: %s\n", mw.Namespace, mw.Name, message)
	if s.config.Store == nil {
		return
	}
	s.config.Store.RecordEvent("Middleware", mw.Namespace, mw.Name, mw.UID,
		corev1.EventTypeWarning, "BasicAuthUsersUnavailable", message)
}

// validateSecretBasicAuth rejects an invalid users key when a Middleware in
// the namespace already references the Secret through basicAuth. A Secret no
// Middleware references is not checked.
func (s *Server) validateSecretBasicAuth(secret *corev1.Secret) error {
	data, ok := secret.Data["users"]
	if !ok {
		return nil
	}
	referenced := false
	for _, mw := range s.config.Store.Middlewares(secret.Namespace) {
		if mw.Spec.BasicAuth != nil && mw.Spec.BasicAuth.Secret == secret.Name {
			referenced = true
			break
		}
	}
	if !referenced {
		return nil
	}
	if _, err := parseBasicAuthUsers(data); err != nil {
		return fmt.Errorf("data[users]: Invalid value: %v", err)
	}
	return nil
}

// regenerateBasicAuthMiddlewares rewrites the Middleware files in ns whose
// basicAuth references the named Secret.
func (s *Server) regenerateBasicAuthMiddlewares(ns, secretName string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, mw := range s.config.Store.Middlewares(ns) {
		if mw.Spec.BasicAuth != nil && mw.Spec.BasicAuth.Secret == secretName {
			s.generateMiddlewareConfig(mw)
		}
	}
}

// generateTLSOptionConfig writes the file-provider config for one TLSOption.
// The object key is <namespace>-<name>, the same form Traefik's Kubernetes
// provider uses and the same form a route reference is written with.
//
// clientAuth is rendered fail closed: the clientAuthType is always written,
// and only the CA bundles that could actually be read and parsed are added to
// caFiles. A missing Secret, a missing tls.ca/ca.crt key or invalid PEM never
// drops the block or weakens the type, so Traefik keeps verifying clients
// (with no trusted CA, which rejects them) instead of quietly accepting them.
func (s *Server) generateTLSOptionConfig(opt *traefik.TLSOption) {
	if s.config.TraefikDir == "" {
		return
	}
	spec := tlsOptionFileSpec{
		MinVersion:               opt.Spec.MinVersion,
		MaxVersion:               opt.Spec.MaxVersion,
		CipherSuites:             opt.Spec.CipherSuites,
		CurvePreferences:         opt.Spec.CurvePreferences,
		ALPNProtocols:            opt.Spec.ALPNProtocols,
		SNIStrict:                opt.Spec.SNIStrict,
		PreferServerCipherSuites: opt.Spec.PreferServerCipherSuites,
	}
	if auth := opt.Spec.ClientAuth; auth != nil {
		spec.ClientAuth = &tlsOptionFileClientAuth{ClientAuthType: auth.ClientAuthType}
		for _, secretName := range auth.SecretNames {
			ca, err := s.clientAuthCA(opt.Namespace, secretName)
			if err != nil {
				s.tlsOptionClientAuthProblem(opt, err)
				continue
			}
			spec.ClientAuth.CAFiles = append(spec.ClientAuth.CAFiles, string(ca))
		}
		if clientAuthVerifies(auth.ClientAuthType) && len(spec.ClientAuth.CAFiles) == 0 {
			// An empty caFiles is not "trust nobody": Go's TLS stack then
			// verifies client certificates against the system roots of the
			// Traefik image, so any publicly issued client certificate would
			// pass. A CA whose key no longer exists keeps the option closed.
			spec.ClientAuth.CAFiles = []string{denyAllClientCA()}
		}
	}
	doc := tlsOptionDocument{TLS: tlsOptionConfig{
		Options: map[string]tlsOptionFileSpec{
			names.Host(names.KindTLSOptionKey, opt.Namespace, opt.Name): spec,
		},
	}}
	content, err := yaml.Marshal(doc)
	if err != nil {
		fmt.Printf("traefik config: marshal tlsoption %s/%s: %v\n", opt.Namespace, opt.Name, err)
		return
	}
	s.writeTraefikConfigFile(tlsOptionFilename(opt.Namespace, opt.Name), content, 0644)
	s.removeTraefikConfigFile(legacyTLSOptionFilename(opt.Namespace, opt.Name))
}

// clientAuthCA returns the CA PEM bundle from one Secret named by
// TLSOption.clientAuth. Traefik's Kubernetes provider reads tls.ca and falls
// back to ca.crt; nothing else in the Secret is read, so tls.key and tls.crt
// never reach a Traefik file.
func (s *Server) clientAuthCA(ns, name string) ([]byte, error) {
	secret, err := s.config.Store.GetSecret(ns, name)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %v", ns, name, err)
	}
	ca, ok := secret.Data["tls.ca"]
	key := "tls.ca"
	if !ok || len(ca) == 0 {
		ca, ok = secret.Data["ca.crt"]
		key = "ca.crt"
	}
	if !ok || len(ca) == 0 {
		return nil, fmt.Errorf("secret %s/%s has neither a tls.ca nor a ca.crt key", ns, name)
	}
	if err := validateCAPEM(ca); err != nil {
		return nil, fmt.Errorf("secret %s/%s key %q: %v", ns, name, key, err)
	}
	return ca, nil
}

// validateCAPEM checks that data holds one or more PEM CERTIFICATE blocks and
// that every block parses as an X.509 certificate. Traefik's caFiles accepts
// a bundle, so a Secret may hold several certificates, but anything else must
// not be rendered as a CA.
func validateCAPEM(data []byte) error {
	rest := data
	count := 0
	for {
		rest = bytes.TrimSpace(rest)
		if len(rest) == 0 {
			break
		}
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return fmt.Errorf("is not a PEM CERTIFICATE block")
		}
		block, tail := pem.Decode(rest)
		if block == nil {
			return fmt.Errorf("contains a malformed PEM block")
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("contains a %q block, want CERTIFICATE", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("contains an invalid certificate: %v", err)
		}
		count++
		rest = tail
	}
	if count == 0 {
		return fmt.Errorf("contains no PEM CERTIFICATE block")
	}
	return nil
}

// tlsOptionClientAuthProblem records the fail-closed rendering of one
// clientAuth CA source: a Warning event on the TLSOption naming the Secret
// and key, plus one log line.
func (s *Server) tlsOptionClientAuthProblem(opt *traefik.TLSOption, err error) {
	message := fmt.Sprintf("clientAuth CA unavailable, rendering without it: %v", err)
	fmt.Printf("traefik config: tlsoption %s/%s: %s\n", opt.Namespace, opt.Name, message)
	if s.config.Store == nil {
		return
	}
	s.config.Store.RecordEvent("TLSOption", opt.Namespace, opt.Name, opt.UID,
		corev1.EventTypeWarning, "ClientAuthCAUnavailable", message)
}

// regenerateClientAuthTLSOptions rewrites the TLSOption files in ns whose
// clientAuth references the named Secret. secretNames are namespace local, so
// no other namespace has to be scanned.
func (s *Server) regenerateClientAuthTLSOptions(ns, secretName string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, opt := range s.config.Store.TLSOptions(ns) {
		if opt.Spec.ClientAuth == nil {
			continue
		}
		for _, name := range opt.Spec.ClientAuth.SecretNames {
			if name == secretName {
				s.generateTLSOptionConfig(opt)
				break
			}
		}
	}
}

// generateTCPConfig writes the file-provider config for one IngressRouteTCP:
// one router and one load-balancer service per route, named <ns>_<name>_<i>
// exactly like the Ingress router naming.
func (s *Server) generateTCPConfig(irt *traefik.IngressRouteTCP) {
	if s.config.TraefikDir == "" {
		return
	}
	doc := tcpDocument{TCP: tcpConfig{
		Routers:  make(map[string]tcpRouter),
		Services: make(map[string]tcpService),
	}}
	for i, route := range irt.Spec.Routes {
		name := names.Host(names.KindIngressRouteTCP, irt.Namespace, irt.Name, strconv.Itoa(i))
		router := tcpRouter{
			EntryPoints: irt.Spec.EntryPoints,
			Rule:        route.Match,
			Service:     name,
		}
		if irt.Spec.TLS != nil {
			router.TLS = &tcpRouterTLS{
				Passthrough:  irt.Spec.TLS.Passthrough,
				CertResolver: irt.Spec.TLS.CertResolver,
				Domains:      irt.Spec.TLS.Domains,
			}
			if ref := irt.Spec.TLS.Options; ref != nil {
				optNS := ref.Namespace
				if optNS == "" {
					optNS = irt.Namespace
				}
				router.TLS.Options = names.Host(names.KindTLSOptionKey, optNS, ref.Name)
			}
		}
		doc.TCP.Routers[name] = router

		svc := tcpService{LoadBalancer: tcpLoadBalancer{Servers: []tcpServer{}}}
		if len(route.Services) == 1 {
			backend := route.Services[0]
			svcPort := backend.Port.IntVal
			portName := ""
			if backend.Port.Type == intstr.String {
				svcPort = 0
				portName = backend.Port.StrVal
			}
			if backend.ProxyProtocol != nil {
				// The IngressRouteTCP field stays as Traefik's CRD defines
				// it; the file provider gets the non-deprecated form, a
				// serversTransport of the same name in this file.
				if doc.TCP.ServersTransports == nil {
					doc.TCP.ServersTransports = make(map[string]tcpServersTransport)
				}
				doc.TCP.ServersTransports[name] = tcpServersTransport{ProxyProtocol: backend.ProxyProtocol}
				svc.LoadBalancer.ServersTransport = name
			}
			for _, address := range s.tcpBackendAddresses(irt.Namespace, backend.Name, svcPort, portName) {
				svc.LoadBalancer.Servers = append(svc.LoadBalancer.Servers, tcpServer{Address: address})
			}
		}
		doc.TCP.Services[name] = svc
	}
	content, err := yaml.Marshal(doc)
	if err != nil {
		fmt.Printf("traefik config: marshal ingressroutetcp %s/%s: %v\n", irt.Namespace, irt.Name, err)
		return
	}
	s.writeTraefikConfigFile(tcpFilename(irt.Namespace, irt.Name), content, 0644)
	s.removeTraefikConfigFile(legacyTCPFilename(irt.Namespace, irt.Name))
}

// tcpBackendAddresses resolves a TCP backend's pods the same way the Ingress
// resolver does: a non-hostNetwork pod is dialed by cluster DNS on its
// container port, a hostNetwork pod through an explicit hostPort or else at
// hostNetworkBackendAddress. An ExternalName Service yields exactly one
// address, <externalName>:<port>, as for an Ingress backend (TLS passthrough
// to a server off the host); nil when its port does not resolve.
func (s *Server) tcpBackendAddresses(ns, svcName string, svcPort int32, portName string) []string {
	if svc, err := s.config.Store.GetService(ns, svcName); err == nil && svc.Spec.Type == corev1.ServiceTypeExternalName {
		if addr, ok := externalNameBackendAddress(svc, svcPort, portName); ok {
			return []string{addr}
		}
		return nil
	}
	var addresses []string
	for _, target := range s.serviceBackendTargets(ns, svcName, svcPort, portName) {
		switch {
		case !target.hostNetwork:
			addresses = append(addresses, net.JoinHostPort(fmt.Sprintf("%s.%s", target.podName, ns), strconv.Itoa(int(target.containerPort))))
		default:
			if addr := s.hostNetworkTargetAddress(target); addr != "" {
				addresses = append(addresses, addr)
			}
		}
	}
	return addresses
}

// writeTraefikConfigFile writes content atomically and leaves an unchanged
// file alone: Traefik's file watcher reloads on every write.
func (s *Server) writeTraefikConfigFile(filename string, content []byte, perm os.FileMode) {
	if s.config.TraefikDir == "" {
		return
	}
	path := filepath.Join(s.config.TraefikDir, filename)
	if err := os.MkdirAll(s.config.TraefikDir, 0755); err != nil {
		fmt.Printf("traefik config: mkdir %s: %v\n", s.config.TraefikDir, err)
		return
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, content) {
		return
	}
	if err := fsutil.WriteFileAtomic(path, content, perm); err != nil {
		fmt.Printf("traefik config: write %s: %v\n", path, err)
		return
	}
	fmt.Printf("traefik config: wrote %s\n", filename)
}

func (s *Server) removeTraefikConfigFile(filename string) {
	if s.config.TraefikDir == "" {
		return
	}
	path := filepath.Join(s.config.TraefikDir, filename)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		fmt.Printf("traefik config: remove %s: %v\n", path, err)
	}
}

// regenerateMiddlewareConfigs rewrites every Middleware file in a namespace.
// A forwardAuth address that points at an in-namespace Service is resolved
// from the current pods, so this is how a recreated pod or changed Service
// reaches the middleware file.
func (s *Server) regenerateMiddlewareConfigs(ns string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, mw := range s.config.Store.Middlewares(ns) {
		s.generateMiddlewareConfig(mw)
	}
}

func (s *Server) regenerateTLSOptionConfigs(ns string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, opt := range s.config.Store.TLSOptions(ns) {
		s.generateTLSOptionConfig(opt)
	}
}

func (s *Server) regenerateTCPConfigs(ns string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, irt := range s.config.Store.IngressRouteTCPs(ns) {
		s.generateTCPConfig(irt)
	}
}

func (s *Server) deleteMiddlewareByName(ns, name string) error {
	if err := s.config.Store.DeleteMiddleware(ns, name); err != nil {
		return err
	}
	s.removeTraefikConfigFile(middlewareFilename(ns, name))
	s.removeTraefikConfigFile(legacyMiddlewareFilename(ns, name))
	return nil
}

func (s *Server) deleteTLSOptionByName(ns, name string) error {
	if err := s.config.Store.DeleteTLSOption(ns, name); err != nil {
		return err
	}
	s.removeTraefikConfigFile(tlsOptionFilename(ns, name))
	s.removeTraefikConfigFile(legacyTLSOptionFilename(ns, name))
	return nil
}

func (s *Server) deleteIngressRouteTCPByName(ns, name string) error {
	if err := s.config.Store.DeleteIngressRouteTCP(ns, name); err != nil {
		return err
	}
	s.removeTraefikConfigFile(tcpFilename(ns, name))
	s.removeTraefikConfigFile(legacyTCPFilename(ns, name))
	return nil
}

// --- tables ---

var middlewareColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "Middleware name", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func middlewaresToTable(items []*traefik.Middleware, rv string) *table {
	t := newTable(rv, middlewareColumns)
	for _, mw := range items {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{mw.Name, age(mw.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "Middleware", APIVersion: traefik.APIVersion, Metadata: mw.ObjectMeta},
		})
	}
	return t
}

var tlsOptionColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "TLSOption name", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func tlsOptionsToTable(items []*traefik.TLSOption, rv string) *table {
	t := newTable(rv, tlsOptionColumns)
	for _, opt := range items {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{opt.Name, age(opt.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "TLSOption", APIVersion: traefik.APIVersion, Metadata: opt.ObjectMeta},
		})
	}
	return t
}

var ingressRouteTCPColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "IngressRouteTCP name", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func ingressRouteTCPsToTable(items []*traefik.IngressRouteTCP, rv string) *table {
	t := newTable(rv, ingressRouteTCPColumns)
	for _, irt := range items {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{irt.Name, age(irt.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "IngressRouteTCP", APIVersion: traefik.APIVersion, Metadata: irt.ObjectMeta},
		})
	}
	return t
}

// clientAuthVerifies reports whether a clientAuthType verifies the client
// certificate against caFiles.
func clientAuthVerifies(clientAuthType string) bool {
	return clientAuthType == "VerifyClientCertIfGiven" || clientAuthType == "RequireAndVerifyClientCert"
}

var (
	denyAllCAOnce sync.Once
	denyAllCAPEM  string
)

// denyAllClientCA returns a self-signed CA certificate whose private key was
// discarded right after signing, so no client certificate can ever chain to
// it. It stands in for a clientAuth CA that cannot be read.
func denyAllClientCA() string {
	denyAllCAOnce.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			panic(fmt.Sprintf("deny-all client CA key: %v", err))
		}
		template := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "q8s deny-all client CA"},
			NotBefore:             time.Unix(0, 0),
			NotAfter:              time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		if err != nil {
			panic(fmt.Sprintf("deny-all client CA: %v", err))
		}
		denyAllCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	})
	return denyAllCAPEM
}
