package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
)

// leaseStore keeps coordination.k8s.io/v1 Leases in memory only. A lease is
// worthless after a q8s restart: every client simply runs leader election
// again, so persisting the 2-10 second renewals would be pure disk churn.
// The resourceVersion counter is the optimistic concurrency lock.
type leaseStore struct {
	mu      sync.Mutex
	objects map[string]*coordinationv1.Lease
	rv      int64
}

var (
	errLeaseNotFound = errors.New("lease not found")
	errLeaseConflict = errors.New("lease conflict")
)

func leaseKey(namespace, name string) string {
	return namespace + "/" + name
}

func (st *leaseStore) currentRVLocked() int64 {
	if st.rv < 1 {
		return 1
	}
	return st.rv
}

func (st *leaseStore) nextRVLocked() string {
	st.rv++
	if st.rv < 1 {
		st.rv = 1
	}
	return strconv.FormatInt(st.rv, 10)
}

// currentRV is the list metadata.resourceVersion. It starts at 1 in a fresh
// q8s process, whether or not any lease exists yet.
func (st *leaseStore) currentRV() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return strconv.FormatInt(st.currentRVLocked(), 10)
}

func (st *leaseStore) get(namespace, name string) (*coordinationv1.Lease, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	lease, ok := st.objects[leaseKey(namespace, name)]
	if !ok {
		return nil, false
	}
	return lease.DeepCopy(), true
}

// list returns copies sorted by namespace and name so callers never share an
// object with a concurrent update.
func (st *leaseStore) list(namespace string) []*coordinationv1.Lease {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*coordinationv1.Lease, 0, len(st.objects))
	for _, lease := range st.objects {
		if namespace != "" && lease.Namespace != namespace {
			continue
		}
		out = append(out, lease.DeepCopy())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (st *leaseStore) create(lease *coordinationv1.Lease) (*coordinationv1.Lease, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := leaseKey(lease.Namespace, lease.Name)
	if _, exists := st.objects[key]; exists {
		return nil, false
	}
	created := lease.DeepCopy()
	created.UID = uuid.NewUUID()
	created.CreationTimestamp = metav1.Now()
	created.ResourceVersion = st.nextRVLocked()
	if st.objects == nil {
		st.objects = make(map[string]*coordinationv1.Lease)
	}
	st.objects[key] = created
	return created.DeepCopy(), true
}

func (st *leaseStore) update(lease *coordinationv1.Lease) (*coordinationv1.Lease, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := leaseKey(lease.Namespace, lease.Name)
	existing, ok := st.objects[key]
	if !ok {
		return nil, errLeaseNotFound
	}
	// An empty resourceVersion is an unconditional update, as in Kubernetes.
	if lease.ResourceVersion != "" && lease.ResourceVersion != existing.ResourceVersion {
		return nil, errLeaseConflict
	}
	updated := lease.DeepCopy()
	updated.UID = existing.UID
	updated.CreationTimestamp = existing.CreationTimestamp
	updated.ResourceVersion = st.nextRVLocked()
	st.objects[key] = updated
	return updated.DeepCopy(), nil
}

func (st *leaseStore) delete(namespace, name string) (*coordinationv1.Lease, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := leaseKey(namespace, name)
	lease, ok := st.objects[key]
	if !ok {
		return nil, false
	}
	delete(st.objects, key)
	return lease.DeepCopy(), true
}

// purgeNamespace drops every lease of a namespace. The caller already holds
// the Namespace lock, so no new lease can be created in it concurrently.
func (st *leaseStore) purgeNamespace(namespace string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	removed := 0
	for key, lease := range st.objects {
		if lease.Namespace == namespace {
			delete(st.objects, key)
			removed++
		}
	}
	return removed
}

// handleLease serves /apis/coordination.k8s.io/v1/namespaces/{ns}/leases[/{name}].
func (s *Server) handleLease(w http.ResponseWriter, r *http.Request) {
	const prefix = "/apis/coordination.k8s.io/v1/namespaces/"
	path := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] != "leases" || len(parts) > 3 {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource not found")
		return
	}
	name := ""
	if len(parts) == 3 {
		name = parts[2]
	}
	s.serveLeases(w, r, parts[0], name)
}

// handleLeaseCluster serves the all-namespaces collection
// /apis/coordination.k8s.io/v1/leases.
func (s *Server) handleLeaseCluster(w http.ResponseWriter, r *http.Request) {
	const prefix = "/apis/coordination.k8s.io/v1/leases"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if rest != "" {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource not found")
		return
	}
	if r.Method != http.MethodGet {
		s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "the server does not allow this method on the requested resource")
		return
	}
	s.serveLeases(w, r, "", "")
}

func (s *Server) serveLeases(w http.ResponseWriter, r *http.Request, namespace, name string) {
	if r.Method == http.MethodGet && watchRequested(r) {
		s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
			"watch is not supported for leases in q8s")
		return
	}
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		// Share the Namespace lock with every other namespaced write, so a
		// namespace delete cannot purge this namespace's leases while a new
		// one is being written.
		release, ok := s.beginNamespacedWrite(w, namespace, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}

	switch r.Method {
	case http.MethodGet:
		if name == "" {
			s.listLeases(w, namespace)
			return
		}
		s.getLease(w, namespace, name)
	case http.MethodPost:
		if name != "" {
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
				"the server does not allow this method on the requested resource")
			return
		}
		s.createLease(w, r, namespace, dry)
	case http.MethodPut:
		if name == "" {
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
				"the server does not allow this method on the requested resource")
			return
		}
		s.updateLease(w, r, namespace, name, dry)
	case http.MethodPatch:
		if name == "" {
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
				"the server does not allow this method on the requested resource")
			return
		}
		s.patchLease(w, r, namespace, name, dry)
	case http.MethodDelete:
		if name == "" {
			s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
				"the server does not allow this method on the requested resource")
			return
		}
		s.deleteLease(w, namespace, name, dry)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// nodeLease is the synthetic Lease that makes kubectl describe node work. It
// is never stored: the in-memory map holds only real leases.
func nodeLease(hostname string, now time.Time) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "Lease",
		"metadata": map[string]interface{}{
			"name":              hostname,
			"namespace":         "kube-node-lease",
			"creationTimestamp": now.Format(time.RFC3339),
		},
		"spec": map[string]interface{}{
			"holderIdentity":       hostname,
			"leaseDurationSeconds": 40,
			"renewTime":            now.Format("2006-01-02T15:04:05.000000Z"),
		},
	}
}

func isSyntheticNodeLease(namespace, name string) bool {
	if namespace != "kube-node-lease" || name == "" {
		return false
	}
	hostname, _ := os.Hostname()
	return name == hostname
}

func (s *Server) getLease(w http.ResponseWriter, namespace, name string) {
	if isSyntheticNodeLease(namespace, name) {
		hostname, _ := os.Hostname()
		data, _ := json.Marshal(nodeLease(hostname, time.Now().UTC()))
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
		return
	}
	lease, ok := s.leases.get(namespace, name)
	if !ok {
		s.leaseNotFound(w, name)
		return
	}
	encode(w, lease, http.StatusOK)
}

func (s *Server) listLeases(w http.ResponseWriter, namespace string) {
	now := time.Now().UTC()
	type listItem struct {
		name  string
		value interface{}
	}
	items := make([]listItem, 0)
	if namespace == "kube-node-lease" {
		hostname, _ := os.Hostname()
		items = append(items, listItem{name: hostname, value: nodeLease(hostname, now)})
	}
	for _, lease := range s.leases.list(namespace) {
		items = append(items, listItem{name: lease.Name, value: lease})
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].name < items[j].name
	})
	values := make([]interface{}, len(items))
	for i, item := range items {
		values[i] = item.value
	}
	data, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "LeaseList",
		"metadata":   map[string]interface{}{"resourceVersion": s.leases.currentRV()},
		"items":      values,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) createLease(w http.ResponseWriter, r *http.Request, namespace string, dry bool) {
	var lease coordinationv1.Lease
	if !s.decodeOrRespond(w, r, &lease) {
		return
	}
	lease.APIVersion = "coordination.k8s.io/v1"
	lease.Kind = "Lease"
	if lease.Namespace == "" {
		lease.Namespace = namespace
	} else if lease.Namespace != namespace {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest",
			"the namespace of the provided object does not match the namespace sent on the request")
		return
	}
	if lease.Name == "" {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid",
			"metadata.name: Required value: name is required")
		return
	}
	if err := validateName("namespace", lease.Namespace); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return
	}
	if err := validateName("name", lease.Name); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return
	}
	if lease.Namespace == "kube-node-lease" && isSyntheticNodeLease(lease.Namespace, lease.Name) {
		s.leaseAlreadyExists(w, lease.Name)
		return
	}
	if dry {
		if _, exists := s.leases.get(lease.Namespace, lease.Name); exists {
			s.leaseAlreadyExists(w, lease.Name)
			return
		}
		lease.UID = uuid.NewUUID()
		lease.CreationTimestamp = metav1.Now()
		lease.ResourceVersion = s.leases.currentRV()
		encode(w, &lease, http.StatusCreated)
		return
	}
	created, ok := s.leases.create(&lease)
	if !ok {
		s.leaseAlreadyExists(w, lease.Name)
		return
	}
	encode(w, created, http.StatusCreated)
}

func (s *Server) updateLease(w http.ResponseWriter, r *http.Request, namespace, name string, dry bool) {
	var lease coordinationv1.Lease
	if !s.decodeOrRespond(w, r, &lease) {
		return
	}
	lease.APIVersion = "coordination.k8s.io/v1"
	lease.Kind = "Lease"
	if !s.objectIdentityMatchesURL(w, &lease, namespace, name) {
		return
	}
	if err := s.validateLeaseIdentity(w, &lease); err != nil {
		return
	}
	existing, ok := s.leases.get(namespace, name)
	if !ok {
		s.leaseNotFound(w, name)
		return
	}
	if s.leaseConflicts(&lease, existing) {
		s.leaseConflict(w, name)
		return
	}
	if dry {
		s.dryRunUpdated(&lease, existing)
		encode(w, &lease, http.StatusOK)
		return
	}
	updated, err := s.leases.update(&lease)
	if err != nil {
		s.respondLeaseStoreError(w, err, name)
		return
	}
	encode(w, updated, http.StatusOK)
}

func (s *Server) patchLease(w http.ResponseWriter, r *http.Request, namespace, name string, dry bool) {
	switch leasePatchContentType(r) {
	case "", "application/merge-patch+json", "application/strategic-merge-patch+json", "application/json-patch+json":
	default:
		s.respondStatus(w, http.StatusUnsupportedMediaType, "UnsupportedMediaType",
			"unsupported patch content type %q", leasePatchContentType(r))
		return
	}

	existing, ok := s.leases.get(namespace, name)
	if !ok {
		s.leaseNotFound(w, name)
		return
	}
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	baseJSON, _ := json.Marshal(existing)
	var base map[string]interface{}
	if err := json.Unmarshal(baseJSON, &base); err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		return
	}
	if isJSONPatch(r) {
		var ops []map[string]interface{}
		if err := json.Unmarshal(body, &ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
		if err := applyJSONPatch(base, ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
	} else {
		var overlay map[string]interface{}
		if err := json.Unmarshal(body, &overlay); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
		// A Lease has no keyed lists, so a strategic merge patch is exactly
		// an RFC 7386 merge patch.
		mergePatch(base, overlay)
	}
	merged, _ := json.Marshal(base)
	var patched coordinationv1.Lease
	if err := json.Unmarshal(merged, &patched); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
	patched.APIVersion = "coordination.k8s.io/v1"
	patched.Kind = "Lease"
	if !s.objectIdentityMatchesURL(w, &patched, namespace, name) {
		return
	}
	if err := s.validateLeaseIdentity(w, &patched); err != nil {
		return
	}
	if s.leaseConflicts(&patched, existing) {
		s.leaseConflict(w, name)
		return
	}
	if dry {
		s.dryRunUpdated(&patched, existing)
		encode(w, &patched, http.StatusOK)
		return
	}
	updated, err := s.leases.update(&patched)
	if err != nil {
		s.respondLeaseStoreError(w, err, name)
		return
	}
	encode(w, updated, http.StatusOK)
}

func (s *Server) deleteLease(w http.ResponseWriter, namespace, name string, dry bool) {
	if _, ok := s.leases.get(namespace, name); !ok {
		s.leaseNotFound(w, name)
		return
	}
	if !dry {
		if _, ok := s.leases.delete(namespace, name); !ok {
			s.leaseNotFound(w, name)
			return
		}
	}
	encode(w, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   "Success",
	}, http.StatusOK)
}

func (s *Server) validateLeaseIdentity(w http.ResponseWriter, lease *coordinationv1.Lease) error {
	if err := validateName("namespace", lease.Namespace); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return err
	}
	if err := validateName("name", lease.Name); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return err
	}
	return nil
}

func (s *Server) leaseConflicts(lease, existing *coordinationv1.Lease) bool {
	return lease.ResourceVersion != "" && lease.ResourceVersion != existing.ResourceVersion
}

func (s *Server) respondLeaseStoreError(w http.ResponseWriter, err error, name string) {
	switch {
	case errors.Is(err, errLeaseNotFound):
		s.leaseNotFound(w, name)
	case errors.Is(err, errLeaseConflict):
		s.leaseConflict(w, name)
	default:
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
	}
}

func (s *Server) leaseNotFound(w http.ResponseWriter, name string) {
	s.respondStatus(w, http.StatusNotFound, "NotFound",
		"leases.coordination.k8s.io %q not found", name)
}

func (s *Server) leaseAlreadyExists(w http.ResponseWriter, name string) {
	s.respondStatus(w, http.StatusConflict, "AlreadyExists",
		"leases.coordination.k8s.io %q already exists", name)
}

func (s *Server) leaseConflict(w http.ResponseWriter, name string) {
	s.respondStatus(w, http.StatusConflict, "Conflict",
		"Operation cannot be fulfilled on leases.coordination.k8s.io %q: the object has been modified; please apply your changes to the latest version and try again", name)
}

// leasePatchContentType returns the media type without parameters.
func leasePatchContentType(r *http.Request) string {
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}
