// Package crstore stores user CustomResourceDefinitions and their custom
// resources in a directory of their own, separate from the main q8s store.
//
// Custom resources change often (operators patch status in a loop) and the
// main store is rewritten whole on every change. Keeping CRDs and their
// objects in one JSON file each under <data dir>/crs keeps that churn away
// from store.json.
package crstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"

	"q8s/internal/fsutil"
)

// Errors returned by the store. The HTTP layer maps them to Kubernetes Status
// codes.
var (
	ErrNotFound      = errors.New("crstore: not found")
	ErrAlreadyExists = errors.New("crstore: already exists")
	ErrConflict      = errors.New("crstore: conflict")
	ErrInvalid       = errors.New("crstore: invalid")
	ErrPersist       = errors.New("crstore: could not persist change")
)

// crdGroup and crdPlural address the CRD resource itself in the event
// history and in Watch.
const (
	crdGroup  = "apiextensions.k8s.io"
	crdPlural = "customresourcedefinitions"
)

// clusterNamespace is the directory name used for cluster-scoped objects. It
// cannot collide with a real namespace: namespaces are DNS labels and cannot
// contain an underscore. Addresses in memory use the empty namespace.
const clusterNamespace = "_cluster"

// historyLimit is how many watch events are kept for resuming a watch. A
// resourceVersion older than the retained window answers 410 Gone, like the
// kube-apiserver watch cache. The window is in memory only: after a restart
// only the current state is available.
const historyLimit = 256

// MaxObjectBytes is the size limit for one custom resource as sent by the
// client. Custom resources get more room than ConfigMaps and Secrets because
// operator status sections can be large.
const MaxObjectBytes = 1536 * 1024

// ReservedGroups are the API groups q8s already serves. A CRD may not add a
// kind to one of them.
var ReservedGroups = map[string]bool{
	"":                          true, // core
	"apps":                      true,
	"batch":                     true,
	"networking.k8s.io":         true,
	"traefik.io":                true,
	"rbac.authorization.k8s.io": true,
	"authorization.k8s.io":      true,
	"authentication.k8s.io":     true,
	"apiextensions.k8s.io":      true,
	"metrics.k8s.io":            true,
	"coordination.k8s.io":       true,
	"storage.k8s.io":            true,
}

// PrinterColumn is one additionalPrinterColumns entry of a served version.
type PrinterColumn struct {
	Name        string
	Type        string
	Format      string
	Description string
	JSONPath    string
	Priority    int
}

// Version is one spec.versions entry of a CRD.
type Version struct {
	Name              string
	Served            bool
	Storage           bool
	StatusSubresource bool
	Columns           []PrinterColumn
	Schema            map[string]interface{}
}

// Definition is the parsed, immutable part of a CRD. The raw object is kept
// separately so GET returns exactly what the author sent (plus status).
type Definition struct {
	Name       string
	Group      string
	Plural     string
	Singular   string
	Kind       string
	ListKind   string
	Scope      string
	ShortNames []string
	Categories []string
	Versions   []Version
}

// Version returns the named version of d.
func (d *Definition) Version(name string) (*Version, bool) {
	for i := range d.Versions {
		if d.Versions[i].Name == name {
			return &d.Versions[i], true
		}
	}
	return nil, false
}

// ServedVersion returns the named version only when it is served.
func (d *Definition) ServedVersion(name string) (*Version, bool) {
	v, ok := d.Version(name)
	if !ok || !v.Served {
		return nil, false
	}
	return v, true
}

// StorageVersion returns the single storage version of d.
func (d *Definition) StorageVersion() (*Version, bool) {
	for i := range d.Versions {
		if d.Versions[i].Storage {
			return &d.Versions[i], true
		}
	}
	return nil, false
}

// ServedVersions returns every served version in spec order.
func (d *Definition) ServedVersions() []Version {
	var out []Version
	for _, v := range d.Versions {
		if v.Served {
			out = append(out, v)
		}
	}
	return out
}

// Event is one watch event. Object is a deep copy and its resourceVersion is
// Event.RV.
type Event struct {
	Type   string
	Object *unstructured.Unstructured
	RV     int

	group     string
	plural    string
	namespace string
}

type objectKey struct {
	group     string
	plural    string
	namespace string
	name      string
}

type subscriber struct {
	group     string
	plural    string
	namespace string
	notify    chan struct{}
}

// Store is the custom resource store.
type Store struct {
	mu sync.RWMutex
	// dir is the crs directory, or "" for an in-memory store (tests).
	dir string
	rv  int
	// crdRevision changes whenever a CRD is created, updated or deleted. It
	// lets the server cache the merged OpenAPI document without rebuilding it
	// on every custom resource write.
	crdRevision int

	crds    map[string]*unstructured.Unstructured
	defs    map[string]*Definition
	objects map[objectKey]*unstructured.Unstructured

	// Indexes rebuilt whenever a CRD changes.
	byGroupPlural map[string]*Definition
	byGroupKind   map[string]*Definition
	// removedKinds holds group/kind of CRDs deleted since start. Their
	// objects are gone, so Exists answers known-but-missing and the garbage
	// collector removes what they owned. In memory only: after a restart the
	// kind is unknown again and dependents are kept, the safe side.
	removedKinds map[string]bool

	events []Event
	subs   map[*subscriber]struct{}
}

// New is Open. It exists so callers can use the usual constructor name.
func New(dir string) (*Store, error) {
	return Open(dir)
}

// Open loads a store from dir, creating crs/, crs/crds/ and crs/objects/ as
// needed. An empty dir gives an in-memory store that never writes anything.
// Corrupt JSON files are logged and skipped so one bad object cannot keep q8s
// from starting.
func Open(dir string) (*Store, error) {
	s := &Store{
		dir:           dir,
		crds:          make(map[string]*unstructured.Unstructured),
		defs:          make(map[string]*Definition),
		objects:       make(map[objectKey]*unstructured.Unstructured),
		byGroupPlural: make(map[string]*Definition),
		byGroupKind:   make(map[string]*Definition),
		subs:          make(map[*subscriber]struct{}),
	}
	if dir == "" {
		s.rv = 1
		return s, nil
	}
	for _, sub := range []string{"crds", "objects"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			return nil, fmt.Errorf("create %s: %w", filepath.Join(dir, sub), err)
		}
	}
	rvFile, _ := os.ReadFile(filepath.Join(dir, "rv"))
	if n, err := strconv.Atoi(strings.TrimSpace(string(rvFile))); err == nil && n > s.rv {
		s.rv = n
	}
	s.loadCRDs()
	s.loadObjects()
	if s.rv < 1 {
		s.rv = 1
	}
	s.reindexLocked()
	return s, nil
}

func (s *Store) loadCRDs() {
	entries, err := os.ReadDir(filepath.Join(s.dir, "crds"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(s.dir, "crds", entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("crstore: read CRD %s: %v", path, err)
			continue
		}
		var obj unstructured.Unstructured
		if err := json.Unmarshal(data, &obj.Object); err != nil {
			log.Printf("crstore: corrupt CRD file %s skipped: %v", path, err)
			continue
		}
		setTypeMeta(&obj, "apiextensions.k8s.io/v1", "CustomResourceDefinition")
		if obj.GetName() == "" {
			obj.SetName(strings.TrimSuffix(entry.Name(), ".json"))
		}
		def, err := ValidateCRD(&obj)
		if err != nil {
			log.Printf("crstore: CRD file %s skipped: %v", path, err)
			continue
		}
		s.crds[obj.GetName()] = &obj
		s.defs[obj.GetName()] = def
		s.observeRV(obj.GetResourceVersion())
	}
}

func (s *Store) loadObjects() {
	root := filepath.Join(s.dir, "objects")
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 4 {
			log.Printf("crstore: object file %s skipped: unexpected path shape", path)
			return nil
		}
		clusterScoped := parts[2] == clusterNamespace
		namespace := parts[2]
		if clusterScoped {
			namespace = ""
		}
		key := objectKey{
			group:     parts[0],
			plural:    parts[1],
			namespace: namespace,
			name:      strings.TrimSuffix(parts[3], ".json"),
		}
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("crstore: read object %s: %v", path, err)
			return nil
		}
		var obj unstructured.Unstructured
		if err := json.Unmarshal(data, &obj.Object); err != nil {
			log.Printf("crstore: corrupt object file %s skipped: %v", path, err)
			return nil
		}
		if obj.GetName() == "" {
			obj.SetName(key.name)
		}
		if clusterScoped {
			// Cluster-scoped objects never carry a namespace, even when an
			// older file was written with one.
			obj.SetNamespace("")
		} else if obj.GetNamespace() == "" {
			obj.SetNamespace(key.namespace)
		}
		s.objects[key] = &obj
		s.observeRV(obj.GetResourceVersion())
		return nil
	})
	if err != nil {
		log.Printf("crstore: walk objects: %v", err)
	}
}

func (s *Store) observeRV(rv string) {
	if n, err := strconv.Atoi(rv); err == nil && n > s.rv {
		s.rv = n
	}
}

func setTypeMeta(obj *unstructured.Unstructured, apiVersion, kind string) {
	if obj.GetAPIVersion() == "" {
		obj.SetAPIVersion(apiVersion)
	}
	if obj.GetKind() == "" {
		obj.SetKind(kind)
	}
}

func (s *Store) reindexLocked() {
	s.byGroupPlural = make(map[string]*Definition, len(s.defs))
	s.byGroupKind = make(map[string]*Definition, len(s.defs))
	names := make([]string, 0, len(s.defs))
	for name := range s.defs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def := s.defs[name]
		s.byGroupPlural[def.Group+"/"+def.Plural] = def
		if _, ok := s.byGroupKind[def.Group+"/"+def.Kind]; !ok {
			s.byGroupKind[def.Group+"/"+def.Kind] = def
		}
	}
}

// ResourceVersion returns the current store resourceVersion.
func (s *Store) ResourceVersion() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rv
}

// ResourceVersionString returns the current resourceVersion as a string.
func (s *Store) ResourceVersionString() string {
	return strconv.Itoa(s.ResourceVersion())
}

// CRDRevision returns a counter that changes whenever a CRD is created,
// updated or deleted.
func (s *Store) CRDRevision() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.crdRevision
}

// CRDSnapshot returns the current CRD revision together with deep copies of
// every user CRD, sorted by name. Reading both under one lock means a caller
// that caches data derived from the CRDs gets a revision that matches the
// returned objects.
func (s *Store) CRDSnapshot() (int, []*unstructured.Unstructured) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.crdRevision, s.listCRDsLocked()
}

// Definitions returns the parsed definitions of every user CRD, sorted by
// CRD name.
func (s *Store) Definitions() []*Definition {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.defs))
	for name := range s.defs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*Definition, 0, len(names))
	for _, name := range names {
		out = append(out, s.defs[name])
	}
	return out
}

// DefinitionFor finds the CRD serving group/version/plural.
func (s *Store) DefinitionFor(group, version, plural string) (*Definition, *Version, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	def := s.byGroupPlural[group+"/"+plural]
	if def == nil {
		return nil, nil, false
	}
	v, ok := def.ServedVersion(version)
	if !ok {
		return nil, nil, false
	}
	return def, v, true
}

// DefinitionForKind finds the CRD for a group and kind, regardless of version.
func (s *Store) DefinitionForKind(group, kind string) (*Definition, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	def := s.byGroupKind[group+"/"+kind]
	return def, def != nil
}

// GroupVersions returns the served versions of a user group, sorted by
// version name.
func (s *Store) GroupVersions(group string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]bool{}
	var out []string
	for _, def := range s.defs {
		if def.Group != group {
			continue
		}
		for _, v := range def.Versions {
			if v.Served && !seen[v.Name] {
				seen[v.Name] = true
				out = append(out, v.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Groups returns every user API group, sorted.
func (s *Store) Groups() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]bool{}
	for _, def := range s.defs {
		seen[def.Group] = true
	}
	out := make([]string, 0, len(seen))
	for group := range seen {
		out = append(out, group)
	}
	sort.Strings(out)
	return out
}

// ListCRDs returns deep copies of every user CRD, sorted by name.
func (s *Store) ListCRDs() []*unstructured.Unstructured {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listCRDsLocked()
}

func (s *Store) listCRDsLocked() []*unstructured.Unstructured {
	names := make([]string, 0, len(s.crds))
	for name := range s.crds {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*unstructured.Unstructured, 0, len(names))
	for _, name := range names {
		out = append(out, s.crds[name].DeepCopy())
	}
	return out
}

// GetCRD returns a deep copy of one user CRD.
func (s *Store) GetCRD(name string) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	obj, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	return obj.DeepCopy(), nil
}

// CreateCRD stores a new user CRD and establishes it.
func (s *Store) CreateCRD(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	def, err := ValidateCRD(obj)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := obj.GetName()
	if _, ok := s.crds[name]; ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q already exists", ErrAlreadyExists, name)
	}
	if current := s.byGroupPlural[def.Group+"/"+def.Plural]; current != nil {
		return nil, fmt.Errorf("%w: a CustomResourceDefinition for %s/%s already exists (%s)", ErrAlreadyExists, def.Group, def.Plural, current.Name)
	}
	if current := s.byGroupKind[def.Group+"/"+def.Kind]; current != nil {
		return nil, fmt.Errorf("%w: a CustomResourceDefinition for kind %s in group %s already exists (%s)", ErrAlreadyExists, def.Kind, def.Group, current.Name)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	created := obj.DeepCopy()
	setTypeMeta(created, "apiextensions.k8s.io/v1", "CustomResourceDefinition")
	setMetadataString(created, "creationTimestamp", now)
	setMetadataString(created, "uid", string(types.UID(newUID())))
	setMetadataInt(created, "generation", 1)
	newRV := s.rv + 1
	setMetadataString(created, "resourceVersion", strconv.Itoa(newRV))
	setCRDStatus(created, def, now)
	if err := s.writeCRD(created, newRV); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	s.crds[name] = created
	s.defs[name] = def
	s.crdRevision++
	s.reindexLocked()
	s.appendEventLocked("ADDED", created, newRV, crdGroup, crdPlural, "")
	return created.DeepCopy(), nil
}

// UpdateCRD replaces a user CRD. Fields a client does not own (UID, creation
// timestamp, status) are kept. An expected resourceVersion answers 409 when
// it is stale.
func (s *Store) UpdateCRD(obj *unstructured.Unstructured, expectedRV string) (*unstructured.Unstructured, error) {
	def, err := ValidateCRD(obj)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := obj.GetName()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	if expectedRV != "" && existing.GetResourceVersion() != expectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on customresourcedefinitions.apiextensions.k8s.io %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, name)
	}
	if old := s.defs[name]; old != nil {
		if old.Group != def.Group || old.Plural != def.Plural || old.Kind != def.Kind {
			return nil, fmt.Errorf("%w: spec.group, spec.names.plural and spec.names.kind are immutable", ErrInvalid)
		}
		if old.Scope != def.Scope {
			return nil, fmt.Errorf("%w: spec.scope: Invalid value: %q: field is immutable", ErrInvalid, def.Scope)
		}
	}
	updated := obj.DeepCopy()
	setTypeMeta(updated, "apiextensions.k8s.io/v1", "CustomResourceDefinition")
	updated.SetUID(existing.GetUID())
	setMetadataString(updated, "creationTimestamp", existing.GetCreationTimestamp().UTC().Format(time.RFC3339))
	// Status is server-owned and has its own subresource: a main-resource
	// write keeps the stored status instead of restamping conditions.
	if status, ok := existing.Object["status"]; ok {
		updated.Object["status"] = deepCopyJSON(status)
	} else {
		delete(updated.Object, "status")
	}
	specChanged := !jsonValueEqual(nestedValue(existing.Object, "spec"), nestedValue(updated.Object, "spec"))
	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	generation := int64(1)
	if n, ok := metadataInt(existing.Object, "generation"); ok {
		generation = n
	}
	if specChanged {
		generation++
	}
	setMetadataInt(updated, "generation", generation)
	newRV := s.rv + 1
	setMetadataString(updated, "resourceVersion", strconv.Itoa(newRV))
	if err := s.writeCRD(updated, newRV); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	s.crds[name] = updated
	s.defs[name] = def
	s.crdRevision++
	s.reindexLocked()
	s.appendEventLocked("MODIFIED", updated, newRV, crdGroup, crdPlural, "")
	return updated.DeepCopy(), nil
}

// UpdateCRDStatus changes only status and resourceVersion.
func (s *Store) UpdateCRDStatus(name string, status map[string]interface{}, expectedRV string) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	if expectedRV != "" && existing.GetResourceVersion() != expectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on customresourcedefinitions.apiextensions.k8s.io %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, name)
	}
	updated := existing.DeepCopy()
	if status == nil {
		delete(updated.Object, "status")
	} else {
		updated.Object["status"] = status
	}
	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	newRV := s.rv + 1
	setMetadataString(updated, "resourceVersion", strconv.Itoa(newRV))
	if err := s.writeCRD(updated, newRV); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	s.crds[name] = updated
	s.crdRevision++
	s.appendEventLocked("MODIFIED", updated, newRV, crdGroup, crdPlural, "")
	return updated.DeepCopy(), nil
}

// DeleteCRD removes a user CRD and every object of its group/plural.
func (s *Store) DeleteCRD(name string) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	def := s.defs[name]

	// Delete the objects first, each with its own resourceVersion, so a watch
	// of the custom resource sees the cascade.
	var keys []objectKey
	for key := range s.objects {
		if def != nil && key.group == def.Group && key.plural == def.Plural {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keyString(keys[i]) < keyString(keys[j]) })
	for _, key := range keys {
		obj := s.objects[key]
		delete(s.objects, key)
		s.rv++
		deleted := obj.DeepCopy()
		setMetadataString(deleted, "resourceVersion", strconv.Itoa(s.rv))
		s.appendEventLocked("DELETED", deleted, s.rv, key.group, key.plural, key.namespace)
	}
	if def != nil && s.dir != "" {
		if err := os.RemoveAll(filepath.Join(s.dir, "objects", def.Group, def.Plural)); err != nil {
			log.Printf("crstore: remove objects of %s: %v", name, err)
		}
	}

	if def != nil {
		if s.removedKinds == nil {
			s.removedKinds = make(map[string]bool)
		}
		s.removedKinds[def.Group+"/"+def.Kind] = true
	}
	delete(s.crds, name)
	delete(s.defs, name)
	s.crdRevision++
	s.reindexLocked()
	s.rv++
	deletedCRD := existing.DeepCopy()
	setMetadataString(deletedCRD, "resourceVersion", strconv.Itoa(s.rv))
	if s.dir != "" {
		if err := os.Remove(s.crdFile(name)); err != nil && !os.IsNotExist(err) {
			log.Printf("crstore: remove CRD file %s: %v", name, err)
		}
	}
	s.persistRV()
	s.appendEventLocked("DELETED", deletedCRD, s.rv, crdGroup, crdPlural, "")
	return deletedCRD.DeepCopy(), nil
}

// PreviewCreateCRD computes the CRD a create would store, including its
// server-assigned status, without establishing it or touching the store.
func (s *Store) PreviewCreateCRD(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	def, err := ValidateCRD(obj)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	name := obj.GetName()
	if _, ok := s.crds[name]; ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q already exists", ErrAlreadyExists, name)
	}
	if current := s.byGroupPlural[def.Group+"/"+def.Plural]; current != nil {
		return nil, fmt.Errorf("%w: a CustomResourceDefinition for %s/%s already exists (%s)", ErrAlreadyExists, def.Group, def.Plural, current.Name)
	}
	if current := s.byGroupKind[def.Group+"/"+def.Kind]; current != nil {
		return nil, fmt.Errorf("%w: a CustomResourceDefinition for kind %s in group %s already exists (%s)", ErrAlreadyExists, def.Kind, def.Group, current.Name)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	created := obj.DeepCopy()
	setTypeMeta(created, "apiextensions.k8s.io/v1", "CustomResourceDefinition")
	setMetadataString(created, "creationTimestamp", now)
	setMetadataString(created, "uid", string(types.UID(newUID())))
	setMetadataInt(created, "generation", 1)
	setMetadataString(created, "resourceVersion", strconv.Itoa(s.rv+1))
	setCRDStatus(created, def, now)
	return created, nil
}

// PreviewUpdateCRD computes the CRD an update would store without writing it.
func (s *Store) PreviewUpdateCRD(obj *unstructured.Unstructured, expectedRV string) (*unstructured.Unstructured, error) {
	def, err := ValidateCRD(obj)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	name := obj.GetName()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	if expectedRV != "" && existing.GetResourceVersion() != expectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on customresourcedefinitions.apiextensions.k8s.io %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, name)
	}
	if old := s.defs[name]; old != nil {
		if old.Group != def.Group || old.Plural != def.Plural || old.Kind != def.Kind {
			return nil, fmt.Errorf("%w: spec.group, spec.names.plural and spec.names.kind are immutable", ErrInvalid)
		}
		if old.Scope != def.Scope {
			return nil, fmt.Errorf("%w: spec.scope: Invalid value: %q: field is immutable", ErrInvalid, def.Scope)
		}
	}
	updated := obj.DeepCopy()
	setTypeMeta(updated, "apiextensions.k8s.io/v1", "CustomResourceDefinition")
	updated.SetUID(existing.GetUID())
	setMetadataString(updated, "creationTimestamp", existing.GetCreationTimestamp().UTC().Format(time.RFC3339))
	if status, ok := existing.Object["status"]; ok {
		updated.Object["status"] = deepCopyJSON(status)
	} else {
		delete(updated.Object, "status")
	}
	specChanged := !jsonValueEqual(nestedValue(existing.Object, "spec"), nestedValue(updated.Object, "spec"))
	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	generation := int64(1)
	if n, ok := metadataInt(existing.Object, "generation"); ok {
		generation = n
	}
	if specChanged {
		generation++
	}
	setMetadataInt(updated, "generation", generation)
	setMetadataString(updated, "resourceVersion", existing.GetResourceVersion())
	return updated, nil
}

// PreviewUpdateCRDStatus computes the CRD a status write would store without
// writing it.
func (s *Store) PreviewUpdateCRDStatus(name string, status map[string]interface{}, expectedRV string) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	if expectedRV != "" && existing.GetResourceVersion() != expectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on customresourcedefinitions.apiextensions.k8s.io %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, name)
	}
	updated := existing.DeepCopy()
	if status == nil {
		delete(updated.Object, "status")
	} else {
		updated.Object["status"] = status
	}
	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	setMetadataString(updated, "resourceVersion", existing.GetResourceVersion())
	return updated, nil
}

// PreviewDeleteCRD computes the CRD a delete would return without removing it
// or any of its objects.
func (s *Store) PreviewDeleteCRD(name string) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	existing, ok := s.crds[name]
	if !ok {
		return nil, fmt.Errorf("%w: customresourcedefinitions %q not found", ErrNotFound, name)
	}
	deleted := existing.DeepCopy()
	setMetadataString(deleted, "resourceVersion", existing.GetResourceVersion())
	return deleted, nil
}

// ListObjects returns deep copies of every object of group/plural in namespace.
// An empty namespace lists across all namespaces.
func (s *Store) ListObjects(group, plural, namespace string) []*unstructured.Unstructured {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var keys []objectKey
	for key := range s.objects {
		if key.group != group || key.plural != plural {
			continue
		}
		if namespace != "" && key.namespace != namespace {
			continue
		}
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keyString(keys[i]) < keyString(keys[j]) })
	out := make([]*unstructured.Unstructured, 0, len(keys))
	for _, key := range keys {
		out = append(out, s.objects[key].DeepCopy())
	}
	return out
}

// storageNamespaceLocked returns the namespace an object of group/plural is
// stored under. Cluster-scoped objects always use the empty namespace. The
// caller holds s.mu.
func (s *Store) storageNamespaceLocked(group, plural, namespace string) string {
	if def := s.byGroupPlural[group+"/"+plural]; def != nil && def.Scope == "Cluster" {
		return ""
	}
	return namespace
}

// GetObject returns a deep copy of one custom resource.
func (s *Store) GetObject(group, plural, namespace, name string) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	namespace = s.storageNamespaceLocked(group, plural, namespace)
	obj := s.objects[objectKey{group: group, plural: plural, namespace: namespace, name: name}]
	if obj == nil {
		return nil, fmt.Errorf("%w: %s %q not found", ErrNotFound, plural, name)
	}
	return obj.DeepCopy(), nil
}

// CreateObject stores a new custom resource with server-owned metadata.
func (s *Store) CreateObject(group, plural string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	namespace := s.storageNamespaceLocked(group, plural, obj.GetNamespace())
	key := objectKey{group: group, plural: plural, namespace: namespace, name: obj.GetName()}
	if _, ok := s.objects[key]; ok {
		return nil, fmt.Errorf("%w: %s %q already exists", ErrAlreadyExists, plural, obj.GetName())
	}
	created := obj.DeepCopy()
	created.SetNamespace(namespace)
	now := time.Now().UTC().Format(time.RFC3339)
	setMetadataString(created, "uid", string(types.UID(newUID())))
	setMetadataString(created, "creationTimestamp", now)
	setMetadataInt(created, "generation", 1)
	newRV := s.rv + 1
	setMetadataString(created, "resourceVersion", strconv.Itoa(newRV))
	if err := s.writeObject(key, created); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	s.objects[key] = created
	s.appendEventLocked("ADDED", created, newRV, group, plural, key.namespace)
	return created.DeepCopy(), nil
}

// UpdateOptions controls UpdateObject.
type UpdateOptions struct {
	// ExpectedRV, when set, must match the stored resourceVersion.
	ExpectedRV string
	// StatusOnly writes only status, leaving spec and metadata untouched
	// apart from resourceVersion.
	StatusOnly bool
	// StatusSubresource keeps the stored status on a main-resource write.
	StatusSubresource bool
}

// UpdateObject replaces a custom resource. It preserves the server-owned
// fields and decides whether generation increments. Removing the last
// finalizer from an object that is being deleted completes the delete.
func (s *Store) UpdateObject(group, plural string, obj *unstructured.Unstructured, opts UpdateOptions) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	namespace := s.storageNamespaceLocked(group, plural, obj.GetNamespace())
	key := objectKey{group: group, plural: plural, namespace: namespace, name: obj.GetName()}
	existing, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s %q not found", ErrNotFound, plural, obj.GetName())
	}
	if opts.ExpectedRV != "" && existing.GetResourceVersion() != opts.ExpectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on %s %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, plural, obj.GetName())
	}

	var updated *unstructured.Unstructured
	specChanged := false
	if opts.StatusOnly {
		updated = existing.DeepCopy()
		if status, ok := obj.Object["status"]; ok {
			updated.Object["status"] = deepCopyJSON(status)
		} else {
			delete(updated.Object, "status")
		}
	} else {
		updated = obj.DeepCopy()
		updated.SetName(existing.GetName())
		updated.SetNamespace(existing.GetNamespace())
		updated.SetUID(existing.GetUID())
		setMetadataString(updated, "creationTimestamp", existing.GetCreationTimestamp().UTC().Format(time.RFC3339))
		// With a status subresource the main resource never changes status,
		// and a main-resource write keeps the stored status. Without one,
		// status is an ordinary field of the object.
		if opts.StatusSubresource {
			if status, ok := existing.Object["status"]; ok {
				updated.Object["status"] = deepCopyJSON(status)
			} else {
				delete(updated.Object, "status")
			}
		}
		if ts := existing.GetDeletionTimestamp(); ts != nil {
			setMetadataString(updated, "deletionTimestamp", ts.UTC().Format(time.RFC3339))
		}
		specChanged = !jsonValueEqual(generationContent(existing.Object), generationContent(updated.Object))
	}

	// A finalizer removal on an object that is already being deleted finishes
	// the delete instead of writing the object one more time.
	if existing.GetDeletionTimestamp() != nil && len(updated.GetFinalizers()) == 0 {
		newRV := s.rv + 1
		setMetadataString(updated, "resourceVersion", strconv.Itoa(newRV))
		if err := s.removeObject(key); err != nil {
			return nil, err
		}
		s.rv = newRV
		s.persistRV()
		delete(s.objects, key)
		s.appendEventLocked("DELETED", updated, newRV, group, plural, key.namespace)
		return updated.DeepCopy(), nil
	}

	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	if specChanged {
		generation := int64(1)
		if n, ok := metadataInt(existing.Object, "generation"); ok {
			generation = n
		}
		setMetadataInt(updated, "generation", generation+1)
	}

	newRV := s.rv + 1
	setMetadataString(updated, "resourceVersion", strconv.Itoa(newRV))
	if err := s.writeObject(key, updated); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	s.objects[key] = updated
	s.appendEventLocked("MODIFIED", updated, newRV, group, plural, key.namespace)
	return updated.DeepCopy(), nil
}

// DeleteObject deletes a custom resource. With finalizers present it only sets
// metadata.deletionTimestamp and returns the object; the finalizer removal
// completes the delete in UpdateObject.
func (s *Store) DeleteObject(group, plural, namespace, name string) (*unstructured.Unstructured, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	namespace = s.storageNamespaceLocked(group, plural, namespace)
	key := objectKey{group: group, plural: plural, namespace: namespace, name: name}
	existing, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s %q not found", ErrNotFound, plural, name)
	}
	if len(existing.GetFinalizers()) > 0 {
		if existing.GetDeletionTimestamp() != nil {
			return existing.DeepCopy(), nil
		}
		updated := existing.DeepCopy()
		setMetadataString(updated, "deletionTimestamp", time.Now().UTC().Format(time.RFC3339))
		newRV := s.rv + 1
		setMetadataString(updated, "resourceVersion", strconv.Itoa(newRV))
		if err := s.writeObject(key, updated); err != nil {
			return nil, err
		}
		s.rv = newRV
		s.persistRV()
		s.objects[key] = updated
		s.appendEventLocked("MODIFIED", updated, newRV, group, plural, namespace)
		return updated.DeepCopy(), nil
	}
	deleted := existing.DeepCopy()
	newRV := s.rv + 1
	setMetadataString(deleted, "resourceVersion", strconv.Itoa(newRV))
	if err := s.removeObject(key); err != nil {
		return nil, err
	}
	s.rv = newRV
	s.persistRV()
	delete(s.objects, key)
	s.appendEventLocked("DELETED", deleted, newRV, group, plural, namespace)
	return deleted.DeepCopy(), nil
}

// PreviewCreateObject computes the object a create would store, including
// server-assigned metadata, without changing the store, the resource version,
// the watch or the persisted files.
func (s *Store) PreviewCreateObject(group, plural string, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	namespace := s.storageNamespaceLocked(group, plural, obj.GetNamespace())
	key := objectKey{group: group, plural: plural, namespace: namespace, name: obj.GetName()}
	if _, ok := s.objects[key]; ok {
		return nil, fmt.Errorf("%w: %s %q already exists", ErrAlreadyExists, plural, obj.GetName())
	}
	created := obj.DeepCopy()
	created.SetNamespace(namespace)
	setMetadataString(created, "uid", string(types.UID(newUID())))
	setMetadataString(created, "creationTimestamp", time.Now().UTC().Format(time.RFC3339))
	setMetadataInt(created, "generation", 1)
	setMetadataString(created, "resourceVersion", strconv.Itoa(s.rv+1))
	return created, nil
}

// PreviewUpdateObject computes the object an update would store, including
// server-owned fields and the generation bump, without writing anything.
func (s *Store) PreviewUpdateObject(group, plural string, obj *unstructured.Unstructured, opts UpdateOptions) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	namespace := s.storageNamespaceLocked(group, plural, obj.GetNamespace())
	key := objectKey{group: group, plural: plural, namespace: namespace, name: obj.GetName()}
	existing, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s %q not found", ErrNotFound, plural, obj.GetName())
	}
	if opts.ExpectedRV != "" && existing.GetResourceVersion() != opts.ExpectedRV {
		return nil, fmt.Errorf("%w: Operation cannot be fulfilled on %s %q: the object has been modified; please apply your changes to the latest version and try again", ErrConflict, plural, obj.GetName())
	}

	var updated *unstructured.Unstructured
	specChanged := false
	if opts.StatusOnly {
		updated = existing.DeepCopy()
		if status, ok := obj.Object["status"]; ok {
			updated.Object["status"] = deepCopyJSON(status)
		} else {
			delete(updated.Object, "status")
		}
	} else {
		updated = obj.DeepCopy()
		updated.SetName(existing.GetName())
		updated.SetNamespace(existing.GetNamespace())
		updated.SetUID(existing.GetUID())
		setMetadataString(updated, "creationTimestamp", existing.GetCreationTimestamp().UTC().Format(time.RFC3339))
		if opts.StatusSubresource {
			if status, ok := existing.Object["status"]; ok {
				updated.Object["status"] = deepCopyJSON(status)
			} else {
				delete(updated.Object, "status")
			}
		}
		if ts := existing.GetDeletionTimestamp(); ts != nil {
			setMetadataString(updated, "deletionTimestamp", ts.UTC().Format(time.RFC3339))
		}
		specChanged = !jsonValueEqual(generationContent(existing.Object), generationContent(updated.Object))
	}

	if existing.GetDeletionTimestamp() != nil && len(updated.GetFinalizers()) == 0 {
		setMetadataString(updated, "resourceVersion", existing.GetResourceVersion())
		return updated.DeepCopy(), nil
	}
	if serverObjectUnchanged(existing, updated) {
		return existing.DeepCopy(), nil
	}
	if specChanged {
		generation := int64(1)
		if n, ok := metadataInt(existing.Object, "generation"); ok {
			generation = n
		}
		setMetadataInt(updated, "generation", generation+1)
	}
	setMetadataString(updated, "resourceVersion", existing.GetResourceVersion())
	return updated.DeepCopy(), nil
}

// PreviewDeleteObject computes the object a delete would return, including a
// deletionTimestamp when finalizers keep it around, without deleting it.
func (s *Store) PreviewDeleteObject(group, plural, namespace, name string) (*unstructured.Unstructured, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	namespace = s.storageNamespaceLocked(group, plural, namespace)
	key := objectKey{group: group, plural: plural, namespace: namespace, name: name}
	existing, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s %q not found", ErrNotFound, plural, name)
	}
	deleted := existing.DeepCopy()
	if len(existing.GetFinalizers()) > 0 && existing.GetDeletionTimestamp() == nil {
		setMetadataString(deleted, "deletionTimestamp", time.Now().UTC().Format(time.RFC3339))
	}
	setMetadataString(deleted, "resourceVersion", existing.GetResourceVersion())
	return deleted, nil
}

// DeleteNamespace removes every custom resource in namespace. A namespace
// delete is one logical operation, but each object gets its own DELETED event
// so watches see the cascade.
func (s *Store) DeleteNamespace(namespace string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if namespace == "" {
		// Cluster-scoped objects use the empty namespace and are not part of
		// any namespace's deletion.
		return nil
	}
	var keys []objectKey
	for key := range s.objects {
		if key.namespace == namespace {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keyString(keys[i]) < keyString(keys[j]) })
	for _, key := range keys {
		obj := s.objects[key]
		s.rv++
		deleted := obj.DeepCopy()
		setMetadataString(deleted, "resourceVersion", strconv.Itoa(s.rv))
		if err := s.removeObject(key); err != nil {
			return err
		}
		delete(s.objects, key)
		s.appendEventLocked("DELETED", deleted, s.rv, key.group, key.plural, key.namespace)
	}
	if len(keys) > 0 {
		s.persistRV()
		if s.dir != "" {
			dirs := map[string]bool{}
			for _, key := range keys {
				dirs[filepath.Join(s.dir, "objects", key.group, key.plural, key.namespace)] = true
			}
			for dir := range dirs {
				_ = os.Remove(dir)
			}
		}
	}
	return nil
}

// Exists reports whether a CRD for apiVersion/kind is registered and whether
// the named object exists with uid. It is used by the ownerReference garbage
// collector.
func (s *Store) Exists(apiVersion, kind, namespace, name string, uid types.UID) (known, exists bool) {
	group := apiVersion
	if i := strings.IndexByte(group, '/'); i >= 0 {
		group = group[:i]
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	def := s.byGroupKind[group+"/"+kind]
	if def == nil {
		if s.removedKinds[group+"/"+kind] {
			return true, false
		}
		return false, false
	}
	if def.Scope == "Cluster" {
		// A cluster-scoped owner matches by name and UID; the namespace of
		// the dependent is irrelevant, as in Kubernetes.
		namespace = ""
	}
	obj := s.objects[objectKey{group: def.Group, plural: def.Plural, namespace: namespace, name: name}]
	if obj == nil {
		return true, false
	}
	if uid != "" && obj.GetUID() != uid {
		return true, false
	}
	return true, true
}

// WatchOptions controls Watch.
type WatchOptions struct {
	// StartRV is the requested resourceVersion. 0 means "from now, replaying
	// the current state as ADDED", matching the q8s built-in watch.
	StartRV int
	// NoStartRV is set when the client did not send resourceVersion at all.
	NoStartRV bool
	// SendInitialEvents replays the current state as ADDED and then emits a
	// BOOKMARK carrying the k8s.io/initial-events-end annotation.
	SendInitialEvents bool
	// APIVersion and Kind shape the BOOKMARK object.
	APIVersion string
	Kind       string
}

// ErrExpired is returned when a watch starts from a resourceVersion the
// retained history no longer covers.
var ErrExpired = errors.New("crstore: too old resource version")

// ErrFuture is returned when a watch starts after the current resourceVersion.
var ErrFuture = errors.New("crstore: too large resource version")

// Watch returns a channel of events for one group/plural and, when namespace
// is set, one namespace. The channel closes when ctx is cancelled. A too old
// start resourceVersion is reported before any event is written.
func (s *Store) Watch(ctx context.Context, group, plural, namespace string, opts WatchOptions) (<-chan Event, error) {
	s.mu.Lock()
	start := opts.StartRV
	initial := opts.SendInitialEvents || (start == 0 && !opts.NoStartRV)
	if opts.NoStartRV {
		start = s.rv
	}
	var replay []Event
	if initial && group == crdGroup && plural == crdPlural {
		// CRDs live in s.crds, not s.objects.
		names := make([]string, 0, len(s.crds))
		for name := range s.crds {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			obj := s.crds[name]
			replay = append(replay, Event{Type: "ADDED", Object: obj.DeepCopy(), RV: eventRV(obj)})
		}
	} else if initial {
		for key, obj := range s.objects {
			if key.group != group || key.plural != plural {
				continue
			}
			if namespace != "" && key.namespace != namespace {
				continue
			}
			replay = append(replay, Event{Type: "ADDED", Object: obj.DeepCopy(), RV: eventRV(obj)})
		}
		sort.Slice(replay, func(i, j int) bool {
			return keyString(objectKey{
				group: group, plural: plural,
				namespace: replay[i].Object.GetNamespace(), name: replay[i].Object.GetName(),
			}) < keyString(objectKey{
				group: group, plural: plural,
				namespace: replay[j].Object.GetNamespace(), name: replay[j].Object.GetName(),
			})
		})
	} else {
		if start > s.rv {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: %d", ErrFuture, start)
		}
		if len(s.events) == 0 {
			if start < s.rv {
				s.mu.Unlock()
				return nil, fmt.Errorf("%w: %d", ErrExpired, start)
			}
		} else if start < s.events[0].RV-1 {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: %d", ErrExpired, start)
		} else {
			for _, ev := range s.events {
				if ev.RV <= start {
					continue
				}
				if ev.group != group || ev.plural != plural {
					continue
				}
				if namespace != "" && ev.namespace != namespace {
					continue
				}
				copied := ev
				copied.Object = ev.Object.DeepCopy()
				replay = append(replay, copied)
			}
		}
	}
	lastRV := s.rv
	sub := &subscriber{group: group, plural: plural, namespace: namespace, notify: make(chan struct{}, 1)}
	if !initial && len(s.events) > 0 {
		// Replaying history already covered everything up to the snapshot.
		lastRV = s.rv
	}
	s.subs[sub] = struct{}{}
	currentRV := s.rv
	s.mu.Unlock()

	out := make(chan Event, len(replay)+16)
	go s.watchLoop(ctx, sub, out, replay, lastRV, currentRV, opts)
	return out, nil
}

func (s *Store) watchLoop(ctx context.Context, sub *subscriber, out chan<- Event, replay []Event, lastRV, bookmarkRV int, opts WatchOptions) {
	defer close(out)
	defer func() {
		s.mu.Lock()
		delete(s.subs, sub)
		s.mu.Unlock()
	}()
	send := func(ev Event) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for _, ev := range replay {
		if !send(ev) {
			return
		}
	}
	if opts.SendInitialEvents {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": opts.APIVersion,
			"kind":       opts.Kind,
			"metadata": map[string]interface{}{
				"resourceVersion": strconv.Itoa(bookmarkRV),
				"annotations":     map[string]interface{}{"k8s.io/initial-events-end": "true"},
			},
		}}
		if !send(Event{Type: "BOOKMARK", Object: obj, RV: bookmarkRV}) {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.notify:
		}
		for {
			s.mu.Lock()
			var batch []Event
			for _, ev := range s.events {
				if ev.RV <= lastRV {
					continue
				}
				if ev.group != sub.group || ev.plural != sub.plural {
					continue
				}
				if sub.namespace != "" && ev.namespace != sub.namespace {
					continue
				}
				copied := ev
				copied.Object = ev.Object.DeepCopy()
				batch = append(batch, copied)
			}
			// If the retained window moved past lastRV, this subscriber can no
			// longer be served a gap-free stream. Closing the watch makes the
			// client relist, which is what kube-apiserver does when its watch
			// cache falls behind.
			if len(s.events) > 0 && lastRV < s.events[0].RV-1 {
				s.mu.Unlock()
				return
			}
			if len(batch) > 0 {
				lastRV = batch[len(batch)-1].RV
			} else {
				lastRV = s.rv
			}
			s.mu.Unlock()
			for _, ev := range batch {
				if !send(ev) {
					return
				}
			}
			// No new events for this resource; wait for the next notification.
			if len(batch) == 0 {
				break
			}
		}
	}
}

func (s *Store) appendEventLocked(eventType string, obj *unstructured.Unstructured, rv int, group, plural, namespace string) {
	ev := Event{Type: eventType, Object: obj.DeepCopy(), RV: rv, group: group, plural: plural, namespace: namespace}
	s.events = append(s.events, ev)
	if len(s.events) > historyLimit {
		s.events = append([]Event(nil), s.events[len(s.events)-historyLimit:]...)
	}
	for sub := range s.subs {
		if sub.group != group || sub.plural != plural {
			continue
		}
		if sub.namespace != "" && sub.namespace != namespace {
			continue
		}
		select {
		case sub.notify <- struct{}{}:
		default:
		}
	}
}

func (s *Store) writeCRD(obj *unstructured.Unstructured, rv int) error {
	if s.dir == "" {
		return nil
	}
	data, err := json.Marshal(obj.Object)
	if err != nil {
		return fmt.Errorf("%w: encode CRD: %v", ErrPersist, err)
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "crds"), 0700); err != nil {
		return fmt.Errorf("%w: %v", ErrPersist, err)
	}
	if err := fsutil.WriteFileAtomic(s.crdFile(obj.GetName()), data, 0600); err != nil {
		return fmt.Errorf("%w: %v", ErrPersist, err)
	}
	_ = rv
	return nil
}

func (s *Store) writeObject(key objectKey, obj *unstructured.Unstructured) error {
	if s.dir == "" {
		return nil
	}
	data, err := json.Marshal(obj.Object)
	if err != nil {
		return fmt.Errorf("%w: encode %s: %v", ErrPersist, key.plural, err)
	}
	path := s.objectFile(key)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("%w: %v", ErrPersist, err)
	}
	if err := fsutil.WriteFileAtomic(path, data, 0600); err != nil {
		return fmt.Errorf("%w: %v", ErrPersist, err)
	}
	return nil
}

func (s *Store) removeObject(key objectKey) error {
	if s.dir == "" {
		return nil
	}
	if err := os.Remove(s.objectFile(key)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%w: %v", ErrPersist, err)
	}
	return nil
}

func (s *Store) persistRV() {
	if s.dir == "" {
		return
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(s.dir, "rv"), []byte(strconv.Itoa(s.rv)), 0600); err != nil {
		log.Printf("crstore: persist resourceVersion: %v", err)
	}
}

func (s *Store) crdFile(name string) string {
	return filepath.Join(s.dir, "crds", name+".json")
}

func (s *Store) objectFile(key objectKey) string {
	namespace := key.namespace
	if namespace == "" {
		namespace = clusterNamespace
	}
	return filepath.Join(s.dir, "objects", key.group, key.plural, namespace, key.name+".json")
}

func keyString(key objectKey) string {
	return key.namespace + "/" + key.name
}

func eventRV(obj *unstructured.Unstructured) int {
	n, _ := strconv.Atoi(obj.GetResourceVersion())
	return n
}

// ValidateCRD parses and validates the spec of a CRD object. It is used both
// on create/update and when loading files at startup.
func ValidateCRD(obj *unstructured.Unstructured) (*Definition, error) {
	group, ok := nestedString(obj.Object, "spec", "group")
	if !ok || group == "" {
		return nil, fmt.Errorf("%w: spec.group is required", ErrInvalid)
	}
	if errs := validation.IsDNS1123Subdomain(group); len(errs) > 0 {
		return nil, fmt.Errorf("%w: spec.group: %s", ErrInvalid, strings.Join(errs, "; "))
	}
	if ReservedGroups[group] {
		return nil, fmt.Errorf("%w: spec.group: %q is served by q8s and cannot be extended", ErrInvalid, group)
	}

	plural, ok := nestedString(obj.Object, "spec", "names", "plural")
	if !ok || plural == "" {
		return nil, fmt.Errorf("%w: spec.names.plural is required", ErrInvalid)
	}
	// /apis/<group>/<version>/namespaces/... is the namespaced path prefix,
	// so a resource named "namespaces" would make the routes ambiguous.
	if plural == "namespaces" {
		return nil, fmt.Errorf("%w: spec.names.plural: Invalid value: %q: q8s reserves this name for namespaced paths", ErrInvalid, plural)
	}
	kind, ok := nestedString(obj.Object, "spec", "names", "kind")
	if !ok || kind == "" {
		return nil, fmt.Errorf("%w: spec.names.kind is required", ErrInvalid)
	}
	if !kindRE.MatchString(kind) {
		return nil, fmt.Errorf("%w: spec.names.kind: %q must start with a letter and contain only letters and digits", ErrInvalid, kind)
	}
	singular, _ := nestedString(obj.Object, "spec", "names", "singular")
	if singular == "" {
		singular = strings.ToLower(kind)
	}
	for field, value := range map[string]string{"spec.names.plural": plural, "spec.names.singular": singular} {
		if errs := validation.IsDNS1035Label(value); len(errs) > 0 {
			return nil, fmt.Errorf("%w: %s: %s", ErrInvalid, field, strings.Join(errs, "; "))
		}
	}
	listKind, _ := nestedString(obj.Object, "spec", "names", "listKind")
	if listKind == "" {
		listKind = kind + "List"
	}
	if !kindRE.MatchString(listKind) {
		return nil, fmt.Errorf("%w: spec.names.listKind: %q must start with a letter and contain only letters and digits", ErrInvalid, listKind)
	}
	shortNames, err := stringList(obj.Object, "spec", "names", "shortNames")
	if err != nil {
		return nil, err
	}
	for _, short := range shortNames {
		if errs := validation.IsDNS1035Label(short); len(errs) > 0 {
			return nil, fmt.Errorf("%w: spec.names.shortNames: %q: %s", ErrInvalid, short, strings.Join(errs, "; "))
		}
	}
	categories, err := stringList(obj.Object, "spec", "names", "categories")
	if err != nil {
		return nil, err
	}

	name := plural + "." + group
	if obj.GetName() == "" {
		return nil, fmt.Errorf("%w: metadata.name is required and must be %q", ErrInvalid, name)
	}
	if obj.GetName() != name {
		return nil, fmt.Errorf("%w: metadata.name %q must be %q", ErrInvalid, obj.GetName(), name)
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return nil, fmt.Errorf("%w: metadata.name: %s", ErrInvalid, strings.Join(errs, "; "))
	}

	scope, _ := nestedString(obj.Object, "spec", "scope")
	switch scope {
	case "Namespaced", "Cluster":
	default:
		return nil, fmt.Errorf("%w: spec.scope: Unsupported value: %q: supported values: \"Cluster\", \"Namespaced\"", ErrInvalid, scope)
	}

	if strategy, ok := nestedString(obj.Object, "spec", "conversion", "strategy"); ok && strategy != "" && strategy != "None" {
		return nil, fmt.Errorf("%w: spec.conversion.strategy: only None is supported, got %q", ErrInvalid, strategy)
	}

	versions, ok := obj.Object["spec"].(map[string]interface{})["versions"].([]interface{})
	if !ok || len(versions) == 0 {
		return nil, fmt.Errorf("%w: spec.versions must contain at least one version", ErrInvalid)
	}
	def := &Definition{
		Name:       name,
		Group:      group,
		Plural:     plural,
		Singular:   singular,
		Kind:       kind,
		ListKind:   listKind,
		Scope:      scope,
		ShortNames: shortNames,
		Categories: categories,
	}
	storage := 0
	served := 0
	seenVersions := map[string]bool{}
	for i, raw := range versions {
		vm, ok := raw.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("%w: spec.versions[%d] must be an object", ErrInvalid, i)
		}
		vname, _ := vm["name"].(string)
		if vname == "" {
			return nil, fmt.Errorf("%w: spec.versions[%d].name is required", ErrInvalid, i)
		}
		if errs := validation.IsDNS1035Label(vname); len(errs) > 0 {
			return nil, fmt.Errorf("%w: spec.versions[%d].name: %s", ErrInvalid, i, strings.Join(errs, "; "))
		}
		if seenVersions[vname] {
			return nil, fmt.Errorf("%w: spec.versions[%d].name: duplicate version %q", ErrInvalid, i, vname)
		}
		seenVersions[vname] = true
		v := Version{Name: vname}
		v.Served, _ = vm["served"].(bool)
		v.Storage, _ = vm["storage"].(bool)
		if v.Served {
			served++
		}
		if v.Storage {
			storage++
		}
		if sub, ok := vm["subresources"].(map[string]interface{}); ok {
			_, v.StatusSubresource = sub["status"]
		}
		columns, err := parsePrinterColumns(vm["additionalPrinterColumns"])
		if err != nil {
			return nil, fmt.Errorf("%w: spec.versions[%d].additionalPrinterColumns: %v", ErrInvalid, i, err)
		}
		v.Columns = columns
		if schema, ok := vm["schema"].(map[string]interface{}); ok {
			if openapi, ok := schema["openAPIV3Schema"].(map[string]interface{}); ok {
				v.Schema = openapi
			}
		}
		def.Versions = append(def.Versions, v)
	}
	if storage != 1 {
		return nil, fmt.Errorf("%w: spec.versions must have exactly one storage version, got %d", ErrInvalid, storage)
	}
	if served == 0 {
		return nil, fmt.Errorf("%w: spec.versions must have at least one served version", ErrInvalid)
	}
	return def, nil
}

var kindRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

func parsePrinterColumns(raw interface{}) ([]PrinterColumn, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("must be a list")
	}
	var out []PrinterColumn
	for i, entry := range list {
		m, ok := entry.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("entry %d must be an object", i)
		}
		col := PrinterColumn{}
		col.Name, _ = m["name"].(string)
		col.Type, _ = m["type"].(string)
		col.Format, _ = m["format"].(string)
		col.Description, _ = m["description"].(string)
		col.JSONPath, _ = m["jsonPath"].(string)
		switch n := m["priority"].(type) {
		case float64:
			col.Priority = int(n)
		case int64:
			col.Priority = int(n)
		case int:
			col.Priority = n
		}
		if col.Name == "" {
			return nil, fmt.Errorf("entry %d: name is required", i)
		}
		switch col.Type {
		case "string", "integer", "number", "boolean", "date":
		default:
			return nil, fmt.Errorf("entry %d: type must be one of string, integer, number, boolean or date", i)
		}
		if !strings.HasPrefix(col.JSONPath, ".") {
			return nil, fmt.Errorf("entry %d: jsonPath must start with '.'", i)
		}
		if col.Priority < 0 {
			return nil, fmt.Errorf("entry %d: priority must not be negative", i)
		}
		out = append(out, col)
	}
	return out, nil
}

func setCRDStatus(obj *unstructured.Unstructured, def *Definition, now string) {
	storage, _ := def.StorageVersion()
	storageName := ""
	if storage != nil {
		storageName = storage.Name
	}
	shortNames := make([]interface{}, 0, len(def.ShortNames))
	for _, name := range def.ShortNames {
		shortNames = append(shortNames, name)
	}
	categories := make([]interface{}, 0, len(def.Categories))
	for _, name := range def.Categories {
		categories = append(categories, name)
	}
	obj.Object["status"] = map[string]interface{}{
		"acceptedNames": map[string]interface{}{
			"plural":     def.Plural,
			"singular":   def.Singular,
			"shortNames": shortNames,
			"kind":       def.Kind,
			"listKind":   def.ListKind,
			"categories": categories,
		},
		"conditions": []interface{}{
			map[string]interface{}{
				"type":               "NamesAccepted",
				"status":             "True",
				"reason":             "NoConflicts",
				"message":            "no conflicts found",
				"lastTransitionTime": now,
			},
			map[string]interface{}{
				"type":               "Established",
				"status":             "True",
				"reason":             "InitialNamesAccepted",
				"message":            "the initial names have been accepted",
				"lastTransitionTime": now,
			},
		},
		"storedVersions": []interface{}{storageName},
	}
}

func nestedString(obj map[string]interface{}, fields ...string) (string, bool) {
	value, found, err := unstructured.NestedString(obj, fields...)
	if err != nil {
		return "", false
	}
	return value, found
}

// metadataInt reads a numeric metadata field. JSON decoding gives float64,
// while objects built by hand may carry int or int64, so accept all of them.
func metadataInt(obj map[string]interface{}, field string) (int64, bool) {
	metadata, _ := obj["metadata"].(map[string]interface{})
	value, ok := metadata[field]
	if !ok {
		return 0, false
	}
	switch n := value.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

func nestedValue(obj map[string]interface{}, field string) interface{} {
	return obj[field]
}

func stringList(obj map[string]interface{}, fields ...string) ([]string, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(obj, fields...)
	if err != nil || !found || raw == nil {
		return nil, nil
	}
	if list, ok := raw.([]string); ok {
		return append([]string(nil), list...), nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list of strings", ErrInvalid, strings.Join(fields, "."))
	}
	out := make([]string, 0, len(list))
	for _, entry := range list {
		s, ok := entry.(string)
		if !ok {
			return nil, fmt.Errorf("%w: %s must be a list of strings", ErrInvalid, strings.Join(fields, "."))
		}
		out = append(out, s)
	}
	return out, nil
}

func setMetadataString(obj *unstructured.Unstructured, field, value string) {
	metadata, _ := obj.Object["metadata"].(map[string]interface{})
	if metadata == nil {
		metadata = map[string]interface{}{}
		obj.Object["metadata"] = metadata
	}
	metadata[field] = value
}

func setMetadataInt(obj *unstructured.Unstructured, field string, value int64) {
	metadata, _ := obj.Object["metadata"].(map[string]interface{})
	if metadata == nil {
		metadata = map[string]interface{}{}
		obj.Object["metadata"] = metadata
	}
	metadata[field] = value
}

func generationContent(obj map[string]interface{}) interface{} {
	out := make(map[string]interface{}, len(obj))
	for key, value := range obj {
		switch key {
		case "metadata", "status", "apiVersion", "kind":
			continue
		default:
			out[key] = value
		}
	}
	return out
}

func deepCopyJSON(value interface{}) interface{} {
	data, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var out interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		return value
	}
	return out
}

// serverObjectUnchanged copies the server-owned metadata from existing into
// updated and reports whether the two objects are semantically equal. The
// resourceVersion is compared too: callers run this before assigning the new
// one, so an unchanged write keeps the stored version. Empty maps and slices
// count as absent, matching how a typed object round-trips through JSON.
func serverObjectUnchanged(existing, updated *unstructured.Unstructured) bool {
	updated.SetUID(existing.GetUID())
	updated.SetResourceVersion(existing.GetResourceVersion())
	updated.SetCreationTimestamp(existing.GetCreationTimestamp())
	// GetGeneration only accepts int64, while a number loaded from disk is
	// float64. metadataInt handles every numeric shape, and SetGeneration
	// still writes a value JSON compares as the same number.
	if generation, ok := metadataInt(existing.Object, "generation"); ok {
		updated.SetGeneration(generation)
	} else {
		updated.SetGeneration(0)
	}
	updated.SetManagedFields(existing.GetManagedFields())
	return reflect.DeepEqual(normalizeEmpty(jsonNormalize(existing.Object)), normalizeEmpty(jsonNormalize(updated.Object)))
}

// jsonNormalize round-trips value through JSON so numbers loaded from disk
// (float64) and numbers set by the setters (int64) compare the same.
func jsonValueEqual(a, b interface{}) bool {
	return reflect.DeepEqual(normalizeEmpty(jsonNormalize(a)), normalizeEmpty(jsonNormalize(b)))
}

func jsonNormalize(value interface{}) interface{} {
	data, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var out interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		return value
	}
	return out
}

// normalizeEmpty returns a copy of value with empty maps and slices replaced
// by nil. Decoding the same object twice can yield either an absent field or
// an empty one; for comparison they are the same.
func normalizeEmpty(value interface{}) interface{} {
	switch v := value.(type) {
	case map[string]interface{}:
		if len(v) == 0 {
			return nil
		}
		out := make(map[string]interface{}, len(v))
		for key, item := range v {
			out[key] = normalizeEmpty(item)
		}
		return out
	case []interface{}:
		if len(v) == 0 {
			return nil
		}
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = normalizeEmpty(item)
		}
		return out
	default:
		return value
	}
}

func newUID() string {
	return string(uuid.NewUUID())
}
