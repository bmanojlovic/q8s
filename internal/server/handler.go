package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	jsonser "k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/uuid"
	"q8s/internal/fsutil"
	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
)

var scheme = runtime.NewScheme()
var codecs serializer.CodecFactory

func init() {
	corev1.AddToScheme(scheme)
	discoveryv1.AddToScheme(scheme)
	appsv1.AddToScheme(scheme)
	batchv1.AddToScheme(scheme)
	networkingv1.AddToScheme(scheme)
	rbacv1.AddToScheme(scheme)
	authorizationv1.AddToScheme(scheme)
	authenticationv1.AddToScheme(scheme)
	codecs = serializer.NewCodecFactory(scheme)
}

func encoder() *jsonser.Serializer {
	return jsonser.NewSerializerWithOptions(jsonser.SimpleMetaFactory{}, scheme, scheme, jsonser.SerializerOptions{})
}

// podmanCommand runs one podman invocation and returns its stdout. Tests
// replace it to record the calls (and to fake listings) without reaching a
// real podman. A failed call carries podman's stderr in the error, so callers
// can tell an already-absent object ("network not found") from a real failure.
var podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.Env = podmanEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
	}
	return out, err
}

// stopContainerHook stops one container with an explicit podman stop timeout.
// Tests replace it so they never reach a real podman.
var stopContainerHook = func(ctx context.Context, container string, timeout int64) error {
	_, err := podmanCommand(ctx, "stop", "-t", strconv.FormatInt(timeout, 10), container)
	return err
}

// podmanEnv drops the variables systemd gives the q8s service itself. With
// NOTIFY_SOCKET set, `podman run` behaves as if systemd had started it and
// sets up sd_notify handling for the new container, and the LISTEN_* socket
// activation variables describe q8s's own listening sockets. A container q8s
// starts directly (an ephemeral debug container) must not inherit either.
func podmanEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "NOTIFY_SOCKET", "LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES", "LISTEN_PIDFDID":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// readBody reads the request body, mapping MaxBytesReader overflow to a
// 413 Status the way real kube-apiserver does. Returns ok=false (and has
// already written the response) when reading failed.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.respondStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge",
				"request body exceeds %d bytes", maxRequestBodyBytes)
			return nil, false
		}
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "failed to read request body: %s", err.Error())
		return nil, false
	}
	return body, true
}

// decodeOrRespond decodes a create/update body, writing a 413/400 Status
// and returning false on failure. POST/PUT handlers that would otherwise
// repeat this block use it.
func (s *Server) decodeOrRespond(w http.ResponseWriter, r *http.Request, obj runtime.Object) bool {
	body, ok := s.readBody(w, r)
	if !ok {
		return false
	}
	return s.decodeChecked(w, r, body, obj)
}

func encode(w http.ResponseWriter, obj runtime.Object, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	encoder().Encode(obj, w)
}

func (s *Server) respondStatus(w http.ResponseWriter, code int, reason string, format string, args ...interface{}) {
	encode(w, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   "Failure",
		Message:  fmt.Sprintf(format, args...),
		Reason:   metav1.StatusReason(reason),
		Code:     int32(code),
	}, code)
}

// respondStoreError maps a store mutation error to an HTTP Status. A failed
// disk write is a server-side failure and answers 500 InternalError. An
// invalid Service ClusterIP is always 422 Invalid, as Kubernetes answers. A
// generated-name conflict is always 409 Conflict, even on an update whose
// handler would otherwise report a generic 500. Any other store error keeps
// the handler's usual create/update/delete mapping (for example 409
// AlreadyExists or 404 NotFound).
func (s *Server) respondStoreError(w http.ResponseWriter, err error, code int, reason string) {
	if errors.Is(err, store.ErrPersist) {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidClusterIP) {
		code, reason = http.StatusUnprocessableEntity, "Invalid"
	}
	if errors.Is(err, store.ErrGeneratedNameConflict) {
		code, reason = http.StatusConflict, "Conflict"
	}
	s.respondStatus(w, code, reason, "%s", err.Error())
}

// deleteStoreError adds the retry instruction a delete needs when its final
// store write failed. The units and files are already gone by then, so the
// object stays in the store and a retried DELETE finishes the job. Other store
// errors are returned unchanged for respondStoreError's not-found mapping.
func deleteStoreError(kind, name string, err error) error {
	if !errors.Is(err, store.ErrPersist) {
		return err
	}
	return fmt.Errorf("%s %q was stopped but could not be removed from the store (%w); retry the delete", kind, name, err)
}

func writeQuadletFile(dir, filename string, content []byte) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, filename), content, 0644)
}

// writeQuadletFileIfChanged writes a quadlet file only when its bytes differ
// from what is already on disk. Timer files carry no template-hash label, so
// the tracked writer would rewrite one on every CronJob render; comparing the
// content keeps an unchanged timer's mtime and avoids a needless reload.
func writeQuadletFileIfChanged(dir, filename string, content []byte) (bool, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return false, err
	}
	return fsutil.WriteFileAtomicIfChanged(filepath.Join(dir, filename), content, 0644)
}

func (s *Server) rv() string {
	return fmt.Sprintf("%d", s.config.Store.ResourceVersion())
}

func boolPtr(b bool) *bool { return &b }

// isDryRun reports whether the request asks for a server-side dry run.
// Kubernetes accepts only the literal value All: any other value, including
// an empty one, is a bad request.
func isDryRun(r *http.Request) (bool, error) {
	values, ok := r.URL.Query()["dryRun"]
	if !ok {
		return false, nil
	}
	for _, value := range values {
		if value != "All" {
			return false, fmt.Errorf("dryRun value %q is not supported: only %q is allowed", value, "All")
		}
	}
	return true, nil
}

// dryRunWrite validates the dryRun query parameter for a write request and
// reports whether the handler must avoid every store write and side effect.
// It returns ok=false after answering 400 for an unsupported dryRun value, so
// callers return immediately. Read requests ignore dryRun entirely.
func (s *Server) dryRunWrite(w http.ResponseWriter, r *http.Request) (dry bool, ok bool) {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false, true
	}
	dry, err := isDryRun(r)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return false, false
	}
	return dry, true
}

// dryRunCreated marks a to-be-created object the way the store would, so a
// dry-run response carries the same server-generated metadata as a real
// create without incrementing the resource version or recording an event.
func (s *Server) dryRunCreated(obj metav1.Object) {
	if obj.GetResourceVersion() == "" {
		obj.SetResourceVersion(s.rv())
	}
	if created := obj.GetCreationTimestamp(); created.IsZero() {
		obj.SetCreationTimestamp(metav1.Now())
	}
}

// respondDryRunDeleteCollection answers a dry-run collection delete without
// touching the stored objects.
func (s *Server) respondDryRunDeleteCollection(w http.ResponseWriter, count int) {
	encode(w, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   "Success",
		Message:  fmt.Sprintf("deleted %d object(s)", count),
	}, http.StatusOK)
}

// dryRunUpdated marks a to-be-updated object the way the store would,
// preserving the UID and creation timestamp of existing.
func (s *Server) dryRunUpdated(obj, existing metav1.Object) {
	obj.SetUID(existing.GetUID())
	// A dry run persists nothing, so the object keeps the resourceVersion it
	// has, as in Kubernetes. Answering with the store's current version made
	// kubectl diff report a change on an unchanged object.
	obj.SetResourceVersion(existing.GetResourceVersion())
	if created := obj.GetCreationTimestamp(); created.IsZero() {
		obj.SetCreationTimestamp(existing.GetCreationTimestamp())
	}
}

// dryRunDeploymentCreated stamps a to-be-created Deployment the way
// Store.CreateDeployment does: metadata plus generation 1.
func (s *Server) dryRunDeploymentCreated(dep *appsv1.Deployment) {
	s.dryRunCreated(dep)
	if dep.Generation == 0 {
		dep.Generation = 1
	}
}

// dryRunDeploymentUpdated stamps a to-be-updated Deployment the way
// Store.UpdateDeployment does: metadata plus a generation bumped only when the
// spec changed.
func (s *Server) dryRunDeploymentUpdated(dep, existing *appsv1.Deployment) {
	s.dryRunUpdated(dep, existing)
	if dep.Generation == 0 {
		dep.Generation = existing.Generation
	}
	if !reflect.DeepEqual(dep.Spec, existing.Spec) {
		dep.Generation = existing.Generation + 1
	}
}

// dryRunPVCDefaults applies the defaults Store.CreatePVC applies to a new
// claim, so a dry-run response reports the same storage class, volume name and
// bound phase as a real create.
func dryRunPVCDefaults(pvc *corev1.PersistentVolumeClaim) {
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		class := quadlet.StorageClassStandard
		pvc.Spec.StorageClassName = &class
	}
	pvc.Status.Phase = corev1.ClaimBound
	if pvc.UID == "" {
		pvc.UID = uuid.NewUUID()
	}
	if *pvc.Spec.StorageClassName != quadlet.StorageClassHostPath {
		if pvc.Spec.VolumeName == "" {
			pvc.Spec.VolumeName = quadlet.PVCVolumeNameWithUID(pvc.Namespace, pvc.Name, string(pvc.UID))
		}
	}
}

// watchItem constrains a watch-eligible resource to a pointer type whose
// element is Item, satisfying both runtime.Object (for encoding) and
// metav1.Object (for reading name/namespace/resourceVersion when diffing).
type watchItem[Item any] interface {
	*Item
	runtime.Object
	metav1.Object
}

// respondList handles the table/list/watch response pattern common to all
// list endpoints. listFn is called once for a plain list or table response;
// for a watch request (?watch=true) it is called repeatedly to diff
// successive snapshots into ADDED/MODIFIED/DELETED events.
func respondList[Item any, PI watchItem[Item], List runtime.Object](
	w http.ResponseWriter,
	r *http.Request,
	s *Server,
	listFn func() []PI,
	toTable func([]PI, string) *table,
	makeList func([]Item) List,
) {
	respondListCompare(w, r, s, listFn, toTable, makeList, nil)
}

// respondDerivedList is respondList for a view that is recomputed from other
// objects on every request, such as Endpoints and EndpointSlices. A derived
// object has no resourceVersion of its own, so a watch detects a change by
// comparing content instead of resourceVersion. Every object and list still
// carries the current store resourceVersion.
func respondDerivedList[Item any, PI watchItem[Item], List runtime.Object](
	w http.ResponseWriter,
	r *http.Request,
	s *Server,
	listFn func() []PI,
	toTable func([]PI, string) *table,
	makeList func([]Item) List,
) {
	same := func(a, b PI) bool { return derivedContentEqual(a, b) }
	respondListCompare(w, r, s, listFn, toTable, makeList, same)
}

func respondListCompare[Item any, PI watchItem[Item], List runtime.Object](
	w http.ResponseWriter,
	r *http.Request,
	s *Server,
	listFn func() []PI,
	toTable func([]PI, string) *table,
	makeList func([]Item) List,
	same func(PI, PI) bool,
) {
	// Applying the labelSelector here, once, covers every resource type and
	// both plain-list and watch (serveWatch calls listFn repeatedly, so the
	// filter re-applies on every snapshot) without each of the ~17 call
	// sites needing to know about it.
	labelSel, err := parseLabelSelector(r.URL.Query().Get("labelSelector"))
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "unable to parse labelSelector: %s", err.Error())
		return
	}
	if !labelSel.Empty() {
		inner := listFn
		listFn = func() []PI {
			all := inner()
			filtered := make([]PI, 0, len(all))
			for _, item := range all {
				if matchesSelector(item.GetLabels(), labelSel) {
					filtered = append(filtered, item)
				}
			}
			return filtered
		}
	}
	gvk := makeList(nil).GetObjectKind().GroupVersionKind()
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	fieldSel, err := parseFieldSelector(r.URL.Query().Get("fieldSelector"), gvk.Kind)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
	if !fieldSel.empty() {
		inner := listFn
		listFn = func() []PI {
			all := inner()
			filtered := make([]PI, 0, len(all))
			for _, item := range all {
				if fieldSel.matches(item) {
					filtered = append(filtered, item)
				}
			}
			return filtered
		}
	}
	if r.URL.Query().Get("watch") == "true" {
		serveWatch(w, r, s, listFn, toTable, gvk.GroupVersion().String(), gvk.Kind, same)
		return
	}
	items := listFn()
	if isTableRequest(r) {
		encodeTable(w, toTable(items, s.rv()))
		return
	}
	plain := make([]Item, len(items))
	for i, p := range items {
		plain[i] = *p
	}
	encode(w, makeList(plain), http.StatusOK)
}

// derivedContentEqual reports whether two derived objects have the same
// content, ignoring metadata.resourceVersion. The objects are deep-copied so
// clearing the version never changes a stored object.
func derivedContentEqual[Item any, PI watchItem[Item]](a, b PI) bool {
	ac, ok := a.DeepCopyObject().(metav1.Object)
	if !ok {
		return false
	}
	bc, ok := b.DeepCopyObject().(metav1.Object)
	if !ok {
		return false
	}
	ac.SetResourceVersion("")
	bc.SetResourceVersion("")
	return reflect.DeepEqual(ac, bc)
}

// respondListMerged is respondList with synthetic objects appended to the
// plain-list/table snapshot. extra is nil when the resource has none. A
// watch request always goes through listFn alone: a watch relists on every
// store change and sync tick, and runs must never be read on a timer.
func respondListMerged[Item any, PI watchItem[Item], List runtime.Object](
	w http.ResponseWriter,
	r *http.Request,
	s *Server,
	listFn func() []PI,
	extra func() []PI,
	toTable func([]PI, string) *table,
	makeList func([]Item) List,
) {
	if extra == nil || r.URL.Query().Get("watch") == "true" {
		respondList(w, r, s, listFn, toTable, makeList)
		return
	}
	merged := func() []PI {
		items := listFn()
		seen := make(map[string]bool, len(items))
		for _, o := range items {
			seen[o.GetNamespace()+"/"+o.GetName()] = true
		}
		for _, o := range extra() {
			key := o.GetNamespace() + "/" + o.GetName()
			if seen[key] {
				continue
			}
			seen[key] = true
			items = append(items, o)
		}
		return items
	}
	respondList(w, r, s, merged, toTable, makeList)
}

// serveWatch streams ADDED/MODIFIED/DELETED WatchEvents for a resource
// collection. q8s has no per-object event log, so it diffs successive
// snapshots taken each time Store.Changed() fires (any mutation, or the 5s
// sync-loop reconciliation) against the last-seen state per watcher. This is
// enough to satisfy clients that open watches for live updates (Freelens,
// k9s, client-go informers) even though it can't replay history from a
// specific resourceVersion the way a real apiserver's watch cache can.
//
// listFn returns pointers straight out of the Store's maps, not copies —
// same as every other read path in this file. write() must therefore only
// read from o, never mutate it (e.g. via GetObjectKind().Set...); doing so
// would race with concurrent requests touching the same stored object. Every
// create handler already sets APIVersion/Kind before storing, so encoding o
// as-is is enough.
//
// When the client asked for a Table (isTableRequest), each event's object is
// a meta.k8s.io/v1 Table built from toTable, matching kube-apiserver: the
// first event carries columnDefinitions and later events only rows, so
// kubectl keeps the header it learned from the first one.
func serveWatch[Item any, PI watchItem[Item]](w http.ResponseWriter, r *http.Request, s *Server, listFn func() []PI, toTable func([]PI, string) *table, apiVersion, kind string, same func(PI, PI) bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "streaming not supported")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	key := func(o PI) string { return o.GetNamespace() + "/" + o.GetName() }

	type entry struct {
		rv  string
		obj PI
	}
	seen := make(map[string]entry)
	// Take the change channel before every list: a write that lands between
	// the list and a later Changed() call would close a channel this loop
	// never saw, and the event would wait for the next unrelated write.
	changed := s.config.Store.Changed()
	initial := listFn()
	for _, o := range initial {
		seen[key(o)] = entry{rv: o.GetResourceVersion(), obj: o}
	}

	enc := json.NewEncoder(w)
	tableWatch := isTableRequest(r) && toTable != nil
	wroteColumns := false
	write := func(evType string, o PI) bool {
		var raw []byte
		var err error
		if tableWatch {
			t := toTable([]PI{o}, o.GetResourceVersion())
			if wroteColumns {
				t.ColumnDefinitions = nil
			}
			raw, err = json.Marshal(t)
		} else {
			raw, err = json.Marshal(o)
		}
		if err != nil {
			return true
		}
		if err := enc.Encode(metav1.WatchEvent{Type: evType, Object: runtime.RawExtension{Raw: raw}}); err != nil {
			return false
		}
		if tableWatch {
			wroteColumns = true
		}
		flusher.Flush()
		return true
	}

	// resourceVersion=0 means "start at any version": kube-apiserver then
	// sends the current state as synthetic ADDED events first, and kubectl
	// get -w relies on that: it drops the first watch event as the copy of
	// the object it just printed. Without the replay it dropped the first
	// real change instead (a pod's ready=false after a restart went missing).
	// Other values (an informer's list resourceVersion) start from now.
	// sendInitialEvents=true is the watch-list protocol (client-go
	// informers, kubectl run/wait): the current state as ADDED, then a
	// BOOKMARK annotated k8s.io/initial-events-end. Without the bookmark the
	// client waits for it until its timeout.
	q := r.URL.Query()
	sendInitial := q.Get("sendInitialEvents") == "true"
	if q.Get("resourceVersion") == "0" || sendInitial {
		for _, o := range initial {
			if !write("ADDED", o) {
				return
			}
		}
	}
	if sendInitial && !tableWatch {
		raw, _ := json.Marshal(map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]any{
				"resourceVersion": s.rv(),
				"annotations":     map[string]string{"k8s.io/initial-events-end": "true"},
			},
		})
		if err := enc.Encode(metav1.WatchEvent{Type: "BOOKMARK", Object: runtime.RawExtension{Raw: raw}}); err != nil {
			return
		}
		flusher.Flush()
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}

		changed = s.config.Store.Changed()
		current := listFn()
		currentKeys := make(map[string]bool, len(current))
		for _, o := range current {
			k := key(o)
			currentKeys[k] = true
			prev, existed := seen[k]
			if existed {
				if same != nil {
					if same(prev.obj, o) {
						continue
					}
				} else if prev.rv == o.GetResourceVersion() {
					continue
				}
			}
			evType := "MODIFIED"
			if !existed {
				evType = "ADDED"
			}
			if !write(evType, o) {
				return
			}
			seen[k] = entry{rv: o.GetResourceVersion(), obj: o}
		}
		for k, e := range seen {
			if !currentKeys[k] {
				// As in Kubernetes, the DELETED event carries the
				// resourceVersion of the delete, not the object's last one.
				e.obj.SetResourceVersion(s.rv())
				if !write("DELETED", e.obj) {
					return
				}
				delete(seen, k)
			}
		}
	}
}

// deployUnit writes a quadlet file, daemon-reloads, then starts unitName (if non-empty).
func (s *Server) deployUnit(dir, filename string, content []byte, unitName string) {
	var units []string
	if unitName != "" {
		units = []string{unitName}
	}
	s.deployFiles(dir, map[string][]byte{filename: content}, units)
}

// deployFiles writes every file of one workload (a pod may need a .pod plus
// one .container per container), daemon-reloads once, then starts each unit.
func (s *Server) deployFiles(dir string, files map[string][]byte, units []string) {
	changed, err := writeQuadletFilesTracked(dir, files)
	if err != nil {
		fmt.Printf("%v\n", err)
		return
	}
	s.reloadAndRun(units, false, false, false, changed)
}

// deployPodFiles is deployFiles for a pod or Deployment instance. In addition
// to writing the files, it removes units q8s generated for that same pod
// earlier and no longer renders (a container was renamed or removed, or the
// pod changed between the standalone and Podman-pod shapes). With restart set
// it restarts only the services whose unit content actually changed; force
// restarts them even when only a socket unit changed, because the service
// must pick up the new listening fds.
//
// A file whose only difference from the one on disk is the pod's own user
// Label=/Annotation= lines is rewritten (and the daemon is reloaded) but does
// not restart its unit: podman cannot change labels on a running container,
// and in Kubernetes a label or annotation change on a pod never restarts it.
// The container keeps the labels it started with until it restarts for
// another reason. A Deployment pod-template change is not metadata-only: it
// goes through deployDeploymentInstance, which replaces the whole instance.
func (s *Server) deployPodFiles(dir, ns, podName string, files map[string][]byte, units []string, restart, force bool) {
	oldFiles := readExistingQuadletFiles(dir, files)
	changed, metadataOnly, hostsOnly, err := writeQuadletFilesTrackedSplit(dir, files)
	if err != nil {
		fmt.Printf("%v\n", err)
		return
	}
	removed := s.removeStaleOwnedUnits(dir, ns, podName, filenameSet(files))
	if restart && len(changed) == 0 && !removed && !force {
		return
	}
	restartChanged := changed
	if restart && (len(metadataOnly) > 0 || len(hostsOnly) > 0) {
		restartChanged = make(map[string]bool, len(changed))
		for name := range changed {
			if !metadataOnly[name] && !hostsOnly[name] {
				restartChanged[name] = true
			}
		}
	}
	s.reloadAndRun(units, restart, removed, force, restartChanged)
	if len(hostsOnly) > 0 {
		s.updateHostsFiles(ns, podName, hostsOnly, oldFiles, files)
	}
}

// reloadAndRun daemon-reloads and then starts (or restarts) units. skipReload
// is set when removeStaleOwnedUnits already reloaded after removing files.
// removeUnitContainer force-removes the container a q8s container unit runs
// (its ContainerName is the unit name without .service). A unit without such
// a container (a .pod service) is left alone. Tests replace it.
var removeUnitContainer = func(name string) error {
	if strings.HasSuffix(name, "-pod") {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// -t 0: the container is replaced anyway; do not wait for SIGTERM.
	out, err := exec.CommandContext(ctx, "podman", "rm", "-f", "-t", "0", "--ignore", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Server) reloadAndRun(units []string, restart, skipReload, force bool, changed map[string]bool) {
	mgr := s.config.Manager
	if mgr == nil && s.startUnitHook == nil && s.restartUnitHook == nil && s.daemonReloadHook == nil {
		return
	}
	if !skipReload {
		if err := s.daemonReload(); err != nil {
			fmt.Printf("daemon-reload: %v\n", err)
			return
		}
	}
	podChanged := false
	for name := range changed {
		if strings.HasSuffix(name, ".pod") {
			podChanged = true
			break
		}
	}
	for _, unit := range units {
		if unit == "" {
			continue
		}
		if restart {
			base := strings.TrimSuffix(unit, ".service")
			if !force && !podChanged && !changed[base+".container"] {
				continue
			}
			if s.restartUnitHook != nil {
				s.restartUnitHook(unit)
			}
			if mgr == nil {
				s.startUnit(unit)
				continue
			}
			if s.startUnitHook != nil {
				s.startUnitHook(unit)
			}
			if state, err := mgr.UnitState(unit); err == nil && state != nil && state.Active == "activating" {
				// A restart of a unit that is still starting (ExecStartPre or
				// ExecStartPost running, e.g. a pod patched right after it was
				// created) skips ExecStop: systemd only sends SIGTERM and waits
				// out the stop timeout for a container that ignores it. Remove
				// the container first so the restart is immediate.
				if err := removeUnitContainer(base); err != nil {
					fmt.Printf("restart %s: remove the starting container: %v\n", unit, err)
				}
			}
			if err := mgr.RestartUnit(unit); err != nil {
				fmt.Printf("restart %s: %v\n", unit, err)
			}
			continue
		}
		s.startUnit(unit)
	}
}

// writeQuadletFilesTracked writes files into dir in a stable (sorted) order
// and returns the set of filenames it actually wrote. A file whose on-disk template hash already equals the hash
// of the rendered content is left untouched, so an unchanged re-apply does not
// rewrite it. Files without a template hash (network, timer, volume) are
// always written, as before.
func writeQuadletFilesTracked(dir string, files map[string][]byte) (map[string]bool, error) {
	changed, _, _, err := writeQuadletFilesTrackedSplit(dir, files)
	return changed, err
}

// writeQuadletFilesTrackedSplit is writeQuadletFilesTracked and also reports,
// for every written file, whether the previous file on disk differed only in
// the pod's own user labels and annotations (see quadlet.UserMetadataOnly),
// only in AddHost= lines (see quadlet.HostAliasesOnly), or only in stop
// timeout lines (see quadlet.StopTimeoutOnly). Stop-timeout-only files are
// reported with the metadata-only set. Callers that restart units use the
// sets to rewrite such files without restarting the running container.
func writeQuadletFilesTrackedSplit(dir string, files map[string][]byte) (map[string]bool, map[string]bool, map[string]bool, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	changed := make(map[string]bool, len(files))
	metadataOnly := make(map[string]bool)
	hostsOnly := make(map[string]bool)
	for _, name := range names {
		path := filepath.Join(dir, name)
		existing, readErr := os.ReadFile(path)
		if readErr == nil && sameTemplateHash(existing, files[name]) {
			continue
		}
		if readErr == nil {
			metadata := quadlet.UserMetadataOnly(existing, files[name])
			hosts := quadlet.HostAliasesOnly(existing, files[name])
			stop := quadlet.StopTimeoutOnly(existing, files[name]) && !stopTimeoutValueChanged(existing, files[name])
			if stop && !metadata && !hosts {
				metadataOnly[name] = true
			} else if metadata && !hosts {
				metadataOnly[name] = true
			} else if hosts && !metadata {
				hostsOnly[name] = true
			}
		}
		if err := writeQuadletFile(dir, name, files[name]); err != nil {
			return changed, metadataOnly, hostsOnly, fmt.Errorf("write %s: %w", name, err)
		}
		changed[name] = true
	}
	return changed, metadataOnly, hostsOnly, nil
}

// readExistingQuadletFiles snapshots the files this render will replace, so a
// hosts-only rewrite can compare the old and new AddHost entries after the new
// files are on disk.
func readExistingQuadletFiles(dir string, files map[string][]byte) map[string][]byte {
	existing := make(map[string][]byte, len(files))
	for name := range files {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			existing[name] = data
		}
	}
	return existing
}

// templateHashFromContent returns the value of the template-hash label line,
// or empty when the file has none (an older q8s file, or a unit kind that
// never carries one).
func templateHashFromContent(content []byte) string {
	prefix := "Label=" + quadlet.TemplateHashLabel + "="
	for _, line := range strings.Split(string(content), "\n") {
		line = quadlet.LabelLine(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}

// sameTemplateHash reports whether existing already holds exactly this
// content. The template-hash label alone is not enough: a file edited by hand keeps its
// old label, and comparing only the label would leave the edit in place for
// good. Comparing the bytes repairs it, and an unchanged file is still left
// alone. A missing or unhashed file never matches.
func sameTemplateHash(existing, content []byte) bool {
	if templateHashFromContent(content) == "" {
		return false
	}
	return bytes.Equal(existing, content)
}

// stopTimeoutValues returns the stop timeout values present in a unit. A
// missing key means an older unit rendered before the lines existed.
func stopTimeoutValues(content []byte) map[string]string {
	values := make(map[string]string)
	for _, line := range strings.Split(string(content), "\n") {
		switch {
		case strings.HasPrefix(line, "PodmanArgs=--stop-timeout="):
			values["PodmanArgs=--stop-timeout="] = strings.TrimPrefix(line, "PodmanArgs=--stop-timeout=")
		case strings.HasPrefix(line, "TimeoutStopSec="):
			values["TimeoutStopSec="] = strings.TrimPrefix(line, "TimeoutStopSec=")
		}
	}
	return values
}

// stopTimeoutValueChanged reports whether a stop timeout key that existed in
// old changed in new. A key only present in new is the upgrade adding the
// line, not a template change of the grace period.
func stopTimeoutValueChanged(oldContent, newContent []byte) bool {
	oldValues := stopTimeoutValues(oldContent)
	newValues := stopTimeoutValues(newContent)
	for key, oldValue := range oldValues {
		if newValue, ok := newValues[key]; !ok || newValue != oldValue {
			return true
		}
	}
	return false
}

// filenameSet turns a rendered file map into the keep set for stale cleanup.
func filenameSet(files map[string][]byte) map[string]bool {
	keep := make(map[string]bool, len(files))
	for name := range files {
		keep[name] = true
	}
	return keep
}

// removeStaleOwnedUnits removes quadlet files in dir that q8s generated for
// the same pod but that this render no longer produces, and stops their units.
// A file is only a candidate when it is owned by the exact workload labels (see
// ownedByExactLabels). Matching is by exact line, never by filename prefix or
// substring, because an old-format file and a current one can be close in
// name; ownership is the exact label set, never the filename.
//
// Returns true when it removed something; in that case it has already run the
// usual daemon-reload.
func (s *Server) removeStaleOwnedUnits(dir, ns, podName string, keep map[string]bool) bool {
	return s.removeStaleUnits(dir, keep,
		func(content []byte) bool {
			return ownedByExactLabels(content, ns, "Label=io.kubernetes.pod.name="+podName)
		},
		func() { s.stopAndRemovePod(ns, podName) })
}

// removeStaleJobUnits removes the Job pod files a previous render produced and
// this one no longer does, such as the .pod and init units after an init
// container was removed.
func (s *Server) removeStaleJobUnits(dir, ns, jobName string, keep map[string]bool) bool {
	return s.removeStaleUnits(dir, keep,
		func(content []byte) bool {
			return ownedByExactLabels(content, ns, "Label=io.kubernetes.job.name="+jobName)
		},
		func() {
			s.stopAndRemoveNamedPod(names.Host(names.KindJobPodUnit, ns, jobName), names.Host(names.KindJobPod, ns, jobName))
		})
}

// removeStaleCronJobUnits is removeStaleJobUnits for a CronJob.
func (s *Server) removeStaleCronJobUnits(dir, ns, cronJobName string, keep map[string]bool) bool {
	return s.removeStaleUnits(dir, keep,
		func(content []byte) bool {
			return ownedByExactLabels(content, ns, "Label=io.kubernetes.cronjob.name="+cronJobName)
		},
		func() {
			s.stopAndRemoveNamedPod(names.Host(names.KindCronJobPodUnit, ns, cronJobName), names.Host(names.KindCronJobPod, ns, cronJobName))
		})
}

// removeStaleUnits is the shared stale-file sweep. owned decides ownership and
// removePod tears down the Podman pod when a stale .pod file is found.
func (s *Server) removeStaleUnits(dir string, keep map[string]bool, owned func([]byte) bool, removePod func()) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	type staleFile struct {
		name string
		path string
	}
	var stale []staleFile
	hasPod := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		// Temporary files from an atomic write start with a dot; they are
		// not units and must never be treated as one.
		if strings.HasPrefix(name, ".") || keep[name] {
			continue
		}
		path := filepath.Join(dir, name)
		content, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if !owned(content) {
			continue
		}
		stale = append(stale, staleFile{name: name, path: path})
		if strings.HasSuffix(name, ".pod") {
			hasPod = true
		}
	}
	if len(stale) == 0 {
		return false
	}
	// Stop every stale member unit first. A stale .pod means the workload
	// changed from a Podman pod to a single container; stop the pod service
	// and force-remove the pod while both still exist, because the quadlet
	// file is about to disappear and the daemon reload would drop the
	// quadlet-generated ExecStopPost that normally removes it.
	for _, f := range stale {
		if strings.HasSuffix(f.name, ".pod") {
			continue
		}
		s.stopUnit(strings.TrimSuffix(f.name, filepath.Ext(f.name)) + ".service")
	}
	if hasPod && removePod != nil {
		removePod()
	}
	removed := false
	for _, f := range stale {
		if err := os.Remove(f.path); err != nil {
			continue
		}
		removed = true
	}
	if removed {
		if mgr := s.config.Manager; mgr != nil {
			if err := mgr.DaemonReload(); err != nil {
				fmt.Printf("daemon-reload after stale unit cleanup: %v\n", err)
			}
		}
	}
	return removed
}

// ownedByExactLabels reports whether content carries q8s's managed-by marker,
// the exact namespace line and the exact workload owner label line (pod name,
// Job name or CronJob name).
func ownedByExactLabels(content []byte, ns, ownerLabel string) bool {
	return hasExactLine(content, quadlet.ManagedByLabel) &&
		hasExactLine(content, "Label=io.kubernetes.pod.namespace="+ns) &&
		hasExactLine(content, ownerLabel)
}

// hasExactLine matches a whole line, not a substring: pod.name=duo must not
// match pod.name=duo-0.
func hasExactLine(content []byte, want string) bool {
	for _, line := range strings.Split(string(content), "\n") {
		if quadlet.LabelLine(line) == want {
			return true
		}
	}
	return false
}

// podQuadletFiles renders every quadlet file for one pod object. A
// single-container pod keeps today's single .container; a multi-container
// pod becomes a Podman pod (.pod plus one .container per container).
func podQuadletFiles(name string, pod *corev1.Pod, configDir string, serviceAliases []string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, networks []quadlet.NetworkAttachment, devices map[string]string, workload quadlet.WorkloadMount) (map[string][]byte, error) {
	if quadlet.IsPodShape(&pod.Spec) {
		return quadlet.PodUnitsWithDevices(name, pod, configDir, serviceAliases, pvcMap, envFile, networks, devices, workload)
	}
	content, err := quadlet.ContainerWithDevices(name, pod, configDir, serviceAliases, pvcMap, envFile, networks, devices, workload)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		names.Host(names.KindPodContainerFile, pod.Namespace, name, ""): content,
	}, nil
}

// podUnitNames returns the systemd services that make a pod object run. For
// a Podman pod each member container and init container service is started;
// Quadlet's Pod= adds the Requires=/After= that pulls the .pod service in.
func podUnitNames(ns, name string, spec *corev1.PodSpec) []string {
	if quadlet.IsPodShape(spec) {
		containers := quadlet.AllContainers(spec)
		units := make([]string, 0, len(containers))
		for _, c := range containers {
			units = append(units, names.Host(names.KindPodContainerService, ns, name, c.Name))
		}
		return units
	}
	return []string{names.Host(names.KindPodService, ns, name)}
}

// podQuadletPaths returns every quadlet file q8s writes for a pod object.
func podQuadletPaths(quadletDir, ns, name string, spec *corev1.PodSpec) []string {
	if quadlet.IsPodShape(spec) {
		paths := []string{filepath.Join(quadletDir, names.Host(names.KindPodFile, ns, name))}
		for _, c := range quadlet.AllContainers(spec) {
			paths = append(paths, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, ns, name, c.Name)))
		}
		return paths
	}
	return []string{filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, ns, name, ""))}
}

// reloadAfterRemove deletes paths then triggers a daemon-reload.
func (s *Server) reloadAfterRemove(paths ...string) {
	s.waitForPreStopUnits(paths)
	for _, p := range paths {
		os.Remove(p)
	}
	if mgr := s.config.Manager; mgr != nil {
		mgr.DaemonReload()
	}
}

// --- Namespaced router ---

func (s *Server) handleNamespaced(w http.ResponseWriter, r *http.Request) {
	ns, resource, name, ok := parseNamespaceResource(r.URL.Path)
	if !ok {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", "invalid namespace resource path")
		return
	}

	if resource == "" {
		switch r.Method {
		case http.MethodGet:
			s.handleNamespaceGet(w, r, ns)
		case http.MethodPatch:
			s.handleNamespacePatch(w, r, ns)
		case http.MethodDelete:
			s.handleNamespaceDelete(w, r, ns)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	switch resource {
	case "pods":
		s.handlePods(w, r, ns, name)
	case "services":
		s.handleServices(w, r, ns, name)
	case "endpoints":
		s.handleEndpoints(w, r, ns, name)
	case "persistentvolumeclaims":
		s.handlePVCs(w, r, ns, name)
	case "configmaps":
		s.handleConfigMaps(w, r, ns, name)
	case "secrets":
		s.handleSecrets(w, r, ns, name)
	case "serviceaccounts":
		s.handleServiceAccounts(w, r, ns, name)
	case "events":
		s.handleEvents(w, r, ns)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

// --- Pods ---

func (s *Server) handlePods(w http.ResponseWriter, r *http.Request, ns, name string) {
	if i := strings.IndexByte(name, '/'); i >= 0 {
		podName, sub := name[:i], name[i+1:]
		switch sub {
		case "log":
			s.handlePodLogs(w, r, ns, podName)
		case "exec":
			s.handlePodExec(w, r, ns, podName)
		case "attach":
			s.handlePodAttach(w, r, ns, podName)
		case "ephemeralcontainers":
			s.handlePodEphemeralContainers(w, r, ns, podName)
		default:
			s.respondStatus(w, http.StatusNotFound, "NotFound", "subresource %q not supported", sub)
		}
		return
	}

	if s.rejectCronRunPodWrite(w, r, ns, name) {
		return
	}
	if s.rejectJobPodWrite(w, r, ns, name) {
		return
	}
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}

	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondListMerged(w, r, s, func() []*corev1.Pod { return s.servedPods(s.config.Store.Pods(ns)) }, s.derivedPodsExtra(r.Context(), ns), podsToTable,
				func(items []corev1.Pod) *corev1.PodList {
					return &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: items}
				})
		} else {
			pod, err := s.getPod(r.Context(), ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			pod = s.servedPod(pod)
			if isTableRequest(r) {
				encodeTable(w, podsToTable([]*corev1.Pod{pod}, s.rv()))
				return
			}
			encode(w, pod, http.StatusOK)
		}
	case http.MethodPost:
		var pod corev1.Pod
		if !s.decodeOrRespond(w, r, &pod) {
			return
		}
		pod.APIVersion = "v1"
		pod.Kind = "Pod"
		if !s.objectIdentityMatchesURL(w, &pod, ns, "") {
			return
		}
		s.warnNodeSelectorNotEnforced(w, &pod.Spec)
		defaultPod(&pod)
		if err := validateName("namespace", pod.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", pod.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		// A new pod starts with no ephemeral containers. They are added only
		// through the pods/<name>/ephemeralcontainers subresource.
		pod.Spec.EphemeralContainers = nil
		if err := validateSingleContainer("pod spec", &pod.Spec, true, true); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("pod", &pod.Spec, pod.Labels, pod.Annotations, 0); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec", &pod.Spec, s.downwardEnvFactsForPod(&pod)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.admitPodSecurity(w, r, ns, pod.Name, &pod.ObjectMeta, &pod.Spec) {
			return
		}
		if s.rejectServiceAccountEscalation(w, r, "pods", ns, pod.Name, &pod.Spec, "run a workload as ServiceAccount") {
			return
		}
		// Fail fast with a proper 400 instead of storing the pod and only
		// discovering at quadlet-generation time (after the fact, logged
		// server-side only) that its spec can't be safely turned into a
		// unit file — e.g. an image reference or env value containing
		// characters that would corrupt the generated quadlet.
		if _, err := podQuadletFiles(pod.Name, &pod, s.config.ConfigDir, s.matchingServiceAliases(pod.Namespace, pod.Labels), s.podPVCMap(pod.Namespace, pod.Spec), "", s.networkAttachments(&pod), s.config.Devices, s.workloadMount(pod.Namespace, &pod.Spec)); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		// A NodePort Service publishes its nodePort on 0.0.0.0, the same
		// host binding a hostPort wants - reject a real collision.
		if port, svc, conflict := s.podNodePortConflict(&pod); conflict {
			s.respondStatus(w, http.StatusConflict, "Conflict",
				"hostPort %d collides with nodePort of Service %s", port, svc)
			return
		}
		if err := s.podHostPortConflict(&pod); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if pod.Labels == nil {
			pod.Labels = make(map[string]string)
		}
		// Set initial status before storing: the store hands the pointer to
		// any concurrent reader (watch, other requests) the moment it's
		// inserted, so mutating fields on it afterwards would race. The pod
		// address is server-owned: a client cannot pin one on create.
		pod.Status.PodIP = ""
		pod.Status.PodIPs = nil
		pod.Status.Phase = corev1.PodPending
		pod.Status.StartTime = &metav1.Time{Time: time.Now()}
		unlock := s.lockObject("Pod", ns, pod.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetPod(ns, pod.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists", "pod %q already exists in namespace %q", pod.Name, ns)
				return
			}
			s.previewPodIP(&pod)
			s.dryRunCreated(&pod)
			encode(w, &pod, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreatePod(&pod)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		// The fixed address is part of the pod from creation, before any
		// container runs. A full namespace subnet keeps the pod Pending and
		// no unit is written; falling back to a dynamic address would bring
		// back the restart-changes-address bug this allocation prevents.
		stored, ready := s.ensurePodIP(ns, created.Name)
		if stored != nil {
			created = stored
		}
		if ready {
			s.generatePodQuadlet(created)
		}
		// The render path can mark the pod unschedulable (device, address or
		// configuration wait), which also removes its node binding. Answer with
		// the stored object so the create response reports what a following GET
		// would return.
		if current, err := s.config.Store.GetPod(ns, created.Name); err == nil {
			created = current
		}
		s.regenerateIngressConfigs(ns)
		s.serviceNetworkChanged(ns)
		encode(w, created, http.StatusCreated)
	case http.MethodPatch:
		unlock := s.lockObject("Pod", ns, name)
		defer unlock()
		pod, err := s.config.Store.GetPod(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(pod)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.Pod
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		// ephemeralContainers are owned by the ephemeralcontainers subresource.
		// A regular pod update keeps the stored list and can neither add nor
		// remove an entry.
		patched.Spec.EphemeralContainers = append([]corev1.EphemeralContainer(nil), pod.Spec.EphemeralContainers...)
		// The fixed pod address belongs to the pod, not to a patch body.
		patched.Status.PodIP = pod.Status.PodIP
		patched.Status.PodIPs = pod.Status.PodIPs
		defaultPod(&patched)
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		s.warnNodeSelectorNotEnforced(w, &patched.Spec)
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("pod spec", &patched.Spec, true, true); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("pod", &patched.Spec, patched.Labels, patched.Annotations, 0); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec", &patched.Spec, s.downwardEnvFactsForPod(&patched)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodNetworkImmutable(pod.Spec.PodNetwork, patched.Spec.PodNetwork); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.podHostPortConflict(&patched); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if s.admitPodSecurity(w, r, ns, patched.Name, &patched.ObjectMeta, &patched.Spec) {
			return
		}
		if s.rejectServiceAccountEscalation(w, r, "pods", ns, patched.Name, &patched.Spec, "run a workload as ServiceAccount") {
			return
		}
		// Same fail-fast dry-run as create: a patch whose merged spec can't
		// be rendered into a unit file must be rejected here, not stored and
		// then silently left unapplied (200 OK while the running container
		// keeps the old spec).
		if _, err := podQuadletFiles(patched.Name, &patched, s.config.ConfigDir, s.matchingServiceAliases(patched.Namespace, patched.Labels), s.podPVCMap(patched.Namespace, patched.Spec), "", s.networkAttachments(&patched), s.config.Devices, s.workloadMount(patched.Namespace, &patched.Spec)); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(&patched, pod)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdatePod(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.refreshDownwardAPIVolumesForPod(updated)
		s.redeployPodQuadlet(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, grace, ok := s.deletePodOptions(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Pods(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, p := range s.config.Store.Pods(ns) {
						names = append(names, p.Name)
					}
					return names
				},
				func(n string) error { _, err := s.deletePodWithPropagation(policy, grace, ns, n); return err })
			return
		}
		// Like Kubernetes, a pod DELETE answers with the deleted Pod (its uid
		// and a deletionTimestamp). kubectl waits for that uid to disappear;
		// with a bare Status it would look the name up again and wait for a
		// recreated Deployment replica with a new uid forever.
		if dry {
			pod, err := s.config.Store.GetPod(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, deletedPodResponse(pod), http.StatusOK)
			return
		}
		pod, err := s.deletePodWithPropagation(policy, grace, ns, name)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, deletedPodResponse(pod), http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// podContainerName resolves the container selector of a logs/exec request
// to the Podman container name q8s gives that member. A single-container pod
// uses the same <ns>_<pod> name (so -c changes nothing there); a
// multi-container pod maps -c <container> to <ns>_<pod>_<container>, and
// without -c to its first container, like kubectl's default-container
// behaviour.
func (s *Server) podContainerName(ns, podName, requested string) string {
	pod, err := s.config.Store.GetPod(ns, podName)
	if err != nil {
		return names.Host(names.KindPodContainer, ns, podName, "")
	}
	// An ephemeral container is not part of the quadlet pod shape: it has
	// its own Podman name, whether the pod is single-container or a pod.
	if requested != "" && ephemeralContainerExists(pod, requested) {
		return ephemeralContainerName(pod, requested)
	}
	if !quadlet.IsPodShape(&pod.Spec) {
		return names.Host(names.KindPodContainer, ns, podName, "")
	}
	if requested == "" {
		requested = pod.Spec.Containers[0].Name
	}
	return names.Host(names.KindPodContainer, ns, podName, requested)
}

// validateRequestedContainer answers a logs/exec/attach ?container= query
// the way Kubernetes does: it must name one of the pod's containers (or
// initContainers) when it is present. Without this, an arbitrary string
// reached the Podman container name and could address a container in another
// namespace whose flattened name happened to match.
func validateRequestedContainer(pod *corev1.Pod, requested string) error {
	if requested == "" {
		return nil
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == requested {
			return nil
		}
	}
	for _, c := range pod.Spec.InitContainers {
		if c.Name == requested {
			return nil
		}
	}
	for _, c := range pod.Spec.EphemeralContainers {
		if c.Name == requested {
			return nil
		}
	}
	return fmt.Errorf("container %s is not valid for pod %s", requested, pod.Name)
}

// podLogUnit returns the systemd unit and Podman container name whose
// journal output belongs to one container of a stored pod. It mirrors
// podUnitNames and podContainerName: a single-container pod keeps the
// pod-only names, a multi-container pod names the requested member.
func podLogUnit(pod *corev1.Pod, requested string) (unit, container string) {
	if requested != "" && ephemeralContainerExists(pod, requested) {
		// An ephemeral container is not a systemd unit and has no journal
		// invocation. The empty unit makes the caller stay on podman logs.
		return "", ephemeralContainerName(pod, requested)
	}
	container = names.Host(names.KindPodContainer, pod.Namespace, pod.Name, "")
	unit = names.Host(names.KindPodService, pod.Namespace, pod.Name)
	if !quadlet.IsPodShape(&pod.Spec) {
		return unit, container
	}
	if requested == "" {
		requested = pod.Spec.Containers[0].Name
	}
	container = names.Host(names.KindPodContainer, pod.Namespace, pod.Name, requested)
	return names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, requested), container
}

// podmanContainerExists reports whether podman still has the named
// container. A podman that cannot answer counts as gone, because the journal
// still holds the output of a container that ran.
func podmanContainerExists(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "podman", "container", "exists", name).Run() == nil
}

// ephemeralContainerLogSource reports whether the pod's status has an entry
// for the named ephemeral container, and when that container started. The
// start time floors the journal selection so a debug container of an earlier
// pod with the same name is not shown.
func ephemeralContainerLogSource(pod *corev1.Pod, name string) (time.Time, bool, bool) {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name != name {
			continue
		}
		var startedAt time.Time
		running := false
		if cs.State.Running != nil {
			startedAt = cs.State.Running.StartedAt.Time
			running = true
		} else if cs.State.Terminated != nil {
			startedAt = cs.State.Terminated.StartedAt.Time
		}
		if startedAt.IsZero() {
			startedAt = pod.CreationTimestamp.Time
		}
		return startedAt, running, true
	}
	return time.Time{}, false, false
}

func (s *Server) handlePodLogs(w http.ResponseWriter, r *http.Request, ns, name string) {
	q := r.URL.Query()
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		if jobPod, ok := s.jobPodFindPod(r.Context(), ns, name); ok {
			if verr := validateRequestedContainer(jobPod, q.Get("container")); verr != nil {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", verr.Error())
				return
			}
			s.handleJobPodLogs(w, r, jobPod)
			return
		}
		if cronPod, ok := s.cronRunFindPod(r.Context(), ns, name); ok {
			if verr := validateRequestedContainer(cronPod, q.Get("container")); verr != nil {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", verr.Error())
				return
			}
			s.handleCronRunPodLogs(w, r, cronPod)
			return
		}
		s.respondStatus(w, http.StatusNotFound, "NotFound", "pods %q not found", name)
		return
	}
	if verr := validateRequestedContainer(pod, q.Get("container")); verr != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", verr.Error())
		return
	}
	requested := q.Get("container")
	containerName := s.podContainerName(ns, name, requested)
	isEphemeral := requested != "" && ephemeralContainerExists(pod, requested)
	ephemeralStart, ephemeralRunning, ephemeralInStatus := time.Time{}, false, false
	if isEphemeral {
		ephemeralStart, ephemeralRunning, ephemeralInStatus = ephemeralContainerLogSource(pod, requested)
	}

	// A removed debug container keeps its logs in the journal, like every
	// other container. The Podman container is gone but its journal entries
	// carry CONTAINER_NAME, so serve those for the pod's lifetime. Follow on
	// a terminated debug container returns what exists and ends.
	journalEphemeral := func() {
		notBefore := time.Time{}
		if !ephemeralStart.IsZero() {
			notBefore = ephemeralStart.Add(-2 * time.Second)
		}
		s.handleJournalContainerLogs(w, r, containerName, notBefore,
			q.Get("follow") == "true" && ephemeralRunning)
	}
	if isEphemeral && ephemeralInStatus && s.config.CronRuns != nil &&
		!podmanContainerExists(r.Context(), containerName) {
		journalEphemeral()
		return
	}

	// q8s runs containers with --rm, so a finished pod's container is gone
	// while Kubernetes keeps serving its logs. The journald log driver tags
	// every line with CONTAINER_NAME, so read those lines instead. A Pending
	// pod has not run anything yet and keeps the podman error.
	if pod != nil && s.config.CronRuns != nil && pod.Status.Phase != corev1.PodPending &&
		!isEphemeral && !podmanContainerExists(r.Context(), containerName) {
		unit, container := podLogUnit(pod, requested)
		if unit != "" {
			s.handleJournalPodLogs(w, r, pod, unit, container,
				pod.CreationTimestamp.Time.Truncate(time.Second))
			return
		}
	}

	args := []string{"logs"}
	follow := q.Get("follow") == "true"
	if follow {
		args = append(args, "--follow")
	}
	if tail := q.Get("tailLines"); tail != "" {
		if _, err := strconv.Atoi(tail); err == nil {
			args = append(args, "--tail", tail)
		}
	}
	if since := podLogsSince(q, time.Now()); !since.IsZero() {
		args = append(args, "--since", since.UTC().Format(time.RFC3339Nano))
	}
	if q.Get("timestamps") == "true" {
		args = append(args, "--timestamps")
	}
	args = append(args, containerName)

	if !follow {
		out, err := exec.CommandContext(r.Context(), "podman", args...).CombinedOutput()
		podRunning := pod != nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
		// The unit can create the container between the failed logs call
		// and the existence check below. Read once more then, or podman's
		// "no container" error would be the answer for a container that
		// exists.
		if err != nil && podRunning && !isEphemeral && podmanContainerExists(r.Context(), containerName) {
			out, err = exec.CommandContext(r.Context(), "podman", args...).CombinedOutput()
		}
		if err != nil {
			// The container can disappear between the existence check and
			// the logs call. A debug container with a recorded status still
			// has its journal entries.
			if isEphemeral && ephemeralInStatus && s.config.CronRuns != nil {
				journalEphemeral()
				return
			}
			// A pod whose container does not exist yet answers like the
			// kubelet: 400, waiting to start. Before, podman's error text was
			// returned as the log with 200.
			// The phase can already be Running while the unit creates the
			// container (image pull, hook pre), so any pod that has not
			// finished counts.
			if podRunning && !podmanContainerExists(r.Context(), containerName) {
				name := requested
				if name == "" && len(pod.Spec.Containers) > 0 {
					name = pod.Spec.Containers[0].Name
				}
				s.respondStatus(w, http.StatusBadRequest, "BadRequest",
					"container %q in pod %q is waiting to start: %s", name, pod.Name, podWaitingReason(pod, name))
				return
			}
			// A failed podman logs is never served as the log itself.
			s.respondStatus(w, http.StatusInternalServerError, "InternalError",
				"podman logs: %v: %s", err, strings.TrimSpace(string(out)))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(out)
		return
	}

	cmd := exec.CommandContext(r.Context(), "podman", args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		if isEphemeral && ephemeralInStatus && s.config.CronRuns != nil {
			journalEphemeral()
			return
		}
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "podman logs: %v", err)
		return
	}
	go func() {
		cmd.Wait()
		pw.Close()
	}()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, err := pr.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
}

// --- Services ---

// matchingServiceAliases returns the names of every headless Service in ns
// whose equality selector matches labels. A headless Service has no ClusterIP,
// so the pod keeps a Podman NetworkAlias and aardvark-dns resolves the Service
// name to the pod. A Service with a ClusterIP resolves through q8s's synthetic
// aardvark record instead, and the alias is dropped so the name can never
// resolve to a pod behind the ClusterIP.
func (s *Server) matchingServiceAliases(ns string, labels map[string]string) []string {
	var aliases []string
	for _, svc := range s.config.Store.Services(ns) {
		// An ExternalName Service names a host outside the pod network; it
		// is not a selector-based alias for q8s pods, even if a selector
		// was left on the object.
		if svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		if svcnet.HasClusterIP(svc.Spec.ClusterIP) {
			continue
		}
		if matchesEqualitySelector(labels, svc.Spec.Selector) {
			aliases = append(aliases, svc.Name)
		}
	}
	// Stable order keeps the rendered unit (and its template hash) identical
	// across deploys of an unchanged pod.
	sort.Strings(aliases)
	return aliases
}

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*corev1.Service { return s.config.Store.Services(ns) }, svcsToTable,
				func(items []corev1.Service) *corev1.ServiceList {
					return &corev1.ServiceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceList"}, Items: items}
				})
		} else {
			svc, err := s.config.Store.GetService(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, svcsToTable([]*corev1.Service{svc}, s.rv()))
				return
			}
			encode(w, svc, http.StatusOK)
		}
	case http.MethodPost:
		var svc corev1.Service
		if !s.decodeOrRespond(w, r, &svc) {
			return
		}
		svc.APIVersion = "v1"
		svc.Kind = "Service"
		if !s.objectIdentityMatchesURL(w, &svc, ns, "") {
			return
		}
		defaultService(&svc)
		if err := validateName("namespace", svc.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", svc.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateService(&svc); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Service", ns, svc.Name, serviceHostAccessReasons(&svc)) {
			return
		}
		unlock := s.lockObject("Service", ns, svc.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetService(ns, svc.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"service %q already exists in namespace %q", svc.Name, ns)
				return
			}
			prepared := svc.DeepCopy()
			if err := s.prepareServiceNodePorts(prepared); err != nil {
				s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
				return
			}
			s.dryRunCreated(prepared)
			encode(w, prepared, http.StatusCreated)
			return
		}
		if err := s.prepareServiceNodePorts(&svc); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		created, err := s.config.Store.CreateService(&svc)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		// The nodePorts were already assigned and validated on the object
		// that was stored; reconciling now only publishes them to the backing
		// pod's quadlet, where the stored Service is visible to the renderer.
		if err := s.reconcileNodePort(created); err != nil {
			s.config.Store.DeleteService(ns, created.Name)
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		s.rerenderHostNetworkPods(ns)
		s.regenerateIngressConfigs(ns)
		s.svcProxyChanged()
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		unlock := s.lockObject("Service", ns, name)
		defer unlock()
		svc, err := s.config.Store.GetService(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		var updated corev1.Service
		if !s.decodeOrRespond(w, r, &updated) {
			return
		}
		updated.APIVersion = "v1"
		updated.Kind = "Service"
		if !s.objectIdentityMatchesURL(w, &updated, ns, name) {
			return
		}
		defaultService(&updated)
		if err := validateName("namespace", updated.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", updated.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateService(&updated); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Service", ns, updated.Name, serviceHostAccessReasons(&updated)) {
			return
		}
		if dry {
			prepared := updated.DeepCopy()
			if err := s.prepareServiceNodePorts(prepared); err != nil {
				s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
				return
			}
			s.dryRunUpdated(prepared, svc)
			encode(w, prepared, http.StatusOK)
			return
		}
		s.updateService(w, ns, name, svc, &updated)
	case http.MethodPatch:
		unlock := s.lockObject("Service", ns, name)
		defer unlock()
		svc, err := s.config.Store.GetService(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(svc)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.Service
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		defaultService(&patched)
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateService(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "Service", ns, patched.Name, serviceHostAccessReasons(&patched)) {
			return
		}
		if dry {
			prepared := patched.DeepCopy()
			if err := s.prepareServiceNodePorts(prepared); err != nil {
				s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
				return
			}
			s.dryRunUpdated(prepared, svc)
			encode(w, prepared, http.StatusOK)
			return
		}
		s.updateService(w, ns, name, svc, &patched)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Services(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, svc := range s.config.Store.Services(ns) {
						names = append(names, svc.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Service", ns, n, s.deleteServiceByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetService(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Service", ns, name, s.deleteServiceByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// prepareServiceNodePorts runs every nodePort and host-port validation and
// assigns missing nodePorts on the copy that will be stored. A refused write
// therefore never reaches the store; the old order stored first and left a
// rejected nodePort behind on the 409 path.
func (s *Server) prepareServiceNodePorts(svc *corev1.Service) error {
	// An explicit nodePort is checked before allocation so a collision
	// is reported as such; the check is repeated after allocation to
	// cover auto-assigned nodePorts.
	if port, pod, conflict := s.serviceNodePortConflict(svc); conflict {
		return fmt.Errorf("nodePort %d collides with hostPort of Pod %s", port, pod)
	}
	if err := s.assignNodePorts(svc); err != nil {
		return err
	}
	if port, pod, conflict := s.serviceNodePortConflict(svc); conflict {
		return fmt.Errorf("nodePort %d collides with hostPort of Pod %s", port, pod)
	}
	if err := s.serviceHostPortConflict(svc); err != nil {
		return err
	}
	return s.nodePortBackingConflict(svc)
}

// updateService validates a Service update on a copy and stores it only when
// every nodePort and host-port check passed. previous is restored only for a
// race between validation and publishing an already stored Service.
func (s *Server) updateService(w http.ResponseWriter, ns, name string, previous, patched *corev1.Service) {
	updated := patched.DeepCopy()
	if err := s.prepareServiceNodePorts(updated); err != nil {
		s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
		return
	}
	stored, err := s.config.Store.UpdateService(updated)
	if err != nil {
		s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	if err := s.reconcileNodePort(stored); err != nil {
		// A pod may have appeared between validation and publishing. Restore
		// the previous Service so the refused nodePort does not persist.
		if _, restoreErr := s.config.Store.UpdateService(previous); restoreErr != nil {
			fmt.Printf("restore service %s/%s after conflict: %v\n", ns, name, restoreErr)
		}
		s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
		return
	}
	// Clean up legacy per-port socket files (see removeLegacyServiceSockets).
	s.removeLegacyServiceSockets(previous)
	s.rerenderHostNetworkPods(ns)
	s.regenerateIngressConfigs(ns)
	s.serviceNetworkChanged(ns)
	encode(w, stored, http.StatusOK)
}

// --- PVCs ---

func (s *Server) handlePVCs(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*corev1.PersistentVolumeClaim { return s.config.Store.PVCs(ns) }, pvcsToTable,
				func(items []corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaimList {
					return &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}, Items: items}
				})
		} else {
			pvc, err := s.config.Store.GetPVC(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, pvcsToTable([]*corev1.PersistentVolumeClaim{pvc}, s.rv()))
				return
			}
			encode(w, pvc, http.StatusOK)
		}
	case http.MethodPost:
		var pvc corev1.PersistentVolumeClaim
		if !s.decodeOrRespond(w, r, &pvc) {
			return
		}
		pvc.APIVersion = "v1"
		pvc.Kind = "PersistentVolumeClaim"
		if !s.objectIdentityMatchesURL(w, &pvc, ns, "") {
			return
		}
		if err := validateName("namespace", pvc.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", pvc.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", pvc.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "PersistentVolumeClaim", ns, pvc.Name, pvcHostAccessReasons(&pvc)) {
			return
		}
		unlock := s.lockObject("PersistentVolumeClaim", ns, pvc.Name)
		defer unlock()
		if reason := s.staticPVCBindingError(&pvc); reason != "" {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid",
				"PersistentVolumeClaim %q is invalid: spec.volumeName: Invalid value: %q: %s",
				pvc.Name, pvc.Spec.VolumeName, reason)
			return
		}
		if dry {
			if _, err := s.config.Store.GetPVC(ns, pvc.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"persistentvolumeclaim %q already exists in namespace %q", pvc.Name, ns)
				return
			}
			dryRunPVCDefaults(&pvc)
			s.dryRunCreated(&pvc)
			encode(w, &pvc, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreatePVC(&pvc)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.generatePVCVolume(created)
		encode(w, created, http.StatusCreated)
	case http.MethodPatch:
		unlock := s.lockObject("PersistentVolumeClaim", ns, name)
		defer unlock()
		pvc, err := s.config.Store.GetPVC(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(pvc)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.PersistentVolumeClaim
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", patched.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "PersistentVolumeClaim", ns, patched.Name, pvcHostAccessReasons(&patched)) {
			return
		}
		if dry {
			s.dryRunUpdated(&patched, pvc)
			encode(w, &patched, http.StatusOK)
			return
		}
		if preparePVCUpdate(pvc, &patched) {
			// Dropping the protection finalizer is an explicit request to
			// finish the delete, even if a user appeared in between.
			patched.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"}
			patched.UID = pvc.UID
			patched.CreationTimestamp = pvc.CreationTimestamp
			if err := s.deletePVCAndVolume(pvc); err != nil {
				s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
				return
			}
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdatePVC(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		encode(w, updated, http.StatusOK)
	case http.MethodPut:
		unlock := s.lockObject("PersistentVolumeClaim", ns, name)
		defer unlock()
		existing, err := s.config.Store.GetPVC(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		var pvc corev1.PersistentVolumeClaim
		if !s.decodeOrRespond(w, r, &pvc) {
			return
		}
		pvc.APIVersion = "v1"
		pvc.Kind = "PersistentVolumeClaim"
		if !s.objectIdentityMatchesURL(w, &pvc, ns, name) {
			return
		}
		if err := validateName("namespace", pvc.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", pvc.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", pvc.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if s.rejectHostAccess(w, r, "PersistentVolumeClaim", ns, pvc.Name, pvcHostAccessReasons(&pvc)) {
			return
		}
		if dry {
			s.dryRunUpdated(&pvc, existing)
			encode(w, &pvc, http.StatusOK)
			return
		}
		if preparePVCUpdate(existing, &pvc) {
			// Dropping the protection finalizer is an explicit request to
			// finish the delete, even if a user appeared in between.
			pvc.UID = existing.UID
			pvc.CreationTimestamp = existing.CreationTimestamp
			if err := s.deletePVCAndVolume(existing); err != nil {
				s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
				return
			}
			encode(w, &pvc, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdatePVC(&pvc)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.PVCs(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, pvc := range s.config.Store.PVCs(ns) {
						names = append(names, pvc.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "PersistentVolumeClaim", ns, n, s.deletePVCByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetPVC(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "PersistentVolumeClaim", ns, name, s.deletePVCByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		// A claim that is still Terminating is returned as the updated object,
		// the way Kubernetes answers a DELETE of an object with finalizers.
		// An immediate delete has nothing left to return, so keep the Status.
		if pvc, err := s.config.Store.GetPVC(ns, name); err == nil && pvc.DeletionTimestamp != nil {
			pvc.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"}
			encode(w, pvc, http.StatusOK)
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) rejectVirtualConfigMapWrite(w http.ResponseWriter) {
	s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s is managed by q8s", kubeRootCAName)
}

// --- ConfigMaps ---

func (s *Server) handleConfigMaps(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			watch := r.URL.Query().Get("watch") == "true"
			rv := s.rootCAConfigMapVersion(watch)
			respondList(w, r, s, func() []*corev1.ConfigMap {
				return s.configMapsWithRootCA(ns, s.config.Store.ConfigMaps(ns), rv)
			}, configMapsToTable,
				func(items []corev1.ConfigMap) *corev1.ConfigMapList {
					return &corev1.ConfigMapList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"}, Items: items}
				})
		} else {
			if name == kubeRootCAName {
				cm := s.rootCAConfigMap(ns, s.rv())
				if isTableRequest(r) {
					encodeTable(w, configMapsToTable([]*corev1.ConfigMap{cm}, s.rv()))
					return
				}
				encode(w, cm, http.StatusOK)
				return
			}
			cm, err := s.config.Store.GetConfigMap(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, configMapsToTable([]*corev1.ConfigMap{cm}, s.rv()))
				return
			}
			encode(w, cm, http.StatusOK)
		}
	case http.MethodPost:
		var cm corev1.ConfigMap
		if !s.decodeOrRespond(w, r, &cm) {
			return
		}
		if cm.Name == kubeRootCAName {
			s.rejectVirtualConfigMapWrite(w)
			return
		}
		cm.APIVersion = "v1"
		cm.Kind = "ConfigMap"
		if !s.objectIdentityMatchesURL(w, &cm, ns, "") {
			return
		}
		if err := validateName("namespace", cm.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", cm.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", cm.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(cm.Data, cm.BinaryData); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateConfigMapSize(&cm); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		unlock := s.lockObject("ConfigMap", ns, cm.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetConfigMap(ns, cm.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"configmap %q already exists in namespace %q", cm.Name, ns)
				return
			}
			s.dryRunCreated(&cm)
			encode(w, &cm, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateConfigMap(&cm)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.writeConfigMapFiles(created)
		s.refreshProjectedVolumes("ConfigMap", created.Namespace, created.Name)
		// Release the ConfigMap lock before refreshing CronJobs: objlock.go
		// orders CronJob before ConfigMap, so the refresh must not run under
		// this lock. The shared Namespace lock is still held.
		s.unlockAndRefreshCronJobs(unlock, ns, "", created.Name)
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		if name == kubeRootCAName {
			s.rejectVirtualConfigMapWrite(w)
			return
		}
		unlock := s.lockObject("ConfigMap", ns, name)
		defer unlock()
		var cm corev1.ConfigMap
		if !s.decodeOrRespond(w, r, &cm) {
			return
		}
		cm.APIVersion = "v1"
		cm.Kind = "ConfigMap"
		if !s.objectIdentityMatchesURL(w, &cm, ns, name) {
			return
		}
		if err := validateName("namespace", cm.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", cm.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", cm.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(cm.Data, cm.BinaryData); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateConfigMapSize(&cm); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			existing, err := s.config.Store.GetConfigMap(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&cm, existing)
			encode(w, &cm, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateConfigMap(&cm)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		s.writeConfigMapFiles(updated)
		s.refreshProjectedVolumes("ConfigMap", updated.Namespace, updated.Name)
		// See the POST branch: unlock before the CronJob refresh.
		s.unlockAndRefreshCronJobs(unlock, ns, "", updated.Name)
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		if name == kubeRootCAName {
			s.rejectVirtualConfigMapWrite(w)
			return
		}
		unlock := s.lockObject("ConfigMap", ns, name)
		defer unlock()
		cm, err := s.config.Store.GetConfigMap(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(cm)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.ConfigMap
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", patched.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(patched.Data, patched.BinaryData); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateConfigMapSize(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(&patched, cm)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateConfigMap(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.writeConfigMapFiles(updated)
		s.refreshProjectedVolumes("ConfigMap", updated.Namespace, updated.Name)
		// See the POST branch: unlock before the CronJob refresh.
		s.unlockAndRefreshCronJobs(unlock, ns, "", updated.Name)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		if name == kubeRootCAName {
			s.rejectVirtualConfigMapWrite(w)
			return
		}
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.ConfigMaps(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, cm := range s.config.Store.ConfigMaps(ns) {
						names = append(names, cm.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "ConfigMap", ns, n, s.deleteConfigMapByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetConfigMap(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "ConfigMap", ns, name, s.deleteConfigMapByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Secrets ---

func (s *Server) handleSecrets(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*corev1.Secret { return s.config.Store.Secrets(ns) }, secretsToTable,
				func(items []corev1.Secret) *corev1.SecretList {
					return &corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}, Items: items}
				})
		} else {
			secret, err := s.config.Store.GetSecret(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, secretsToTable([]*corev1.Secret{secret}, s.rv()))
				return
			}
			encode(w, secret, http.StatusOK)
		}
	case http.MethodPost:
		var secret corev1.Secret
		if !s.decodeOrRespond(w, r, &secret) {
			return
		}
		secret.APIVersion = "v1"
		secret.Kind = "Secret"
		if !s.objectIdentityMatchesURL(w, &secret, ns, "") {
			return
		}
		if err := validateName("namespace", secret.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", secret.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", secret.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(secret.StringData, secret.Data); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSecretSize(&secret); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		normalizeSecret(&secret)
		if err := s.validateSecretBasicAuth(&secret); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "Secret %q is invalid: %s", secret.Name, err.Error())
			return
		}
		unlock := s.lockObject("Secret", ns, secret.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetSecret(ns, secret.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"secret %q already exists in namespace %q", secret.Name, ns)
				return
			}
			s.dryRunCreated(&secret)
			encode(w, &secret, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateSecret(&secret)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.writeSecretFiles(created)
		s.regenerateClientAuthTLSOptions(created.Namespace, created.Name)
		s.regenerateBasicAuthMiddlewares(created.Namespace, created.Name)
		s.refreshProjectedVolumes("Secret", created.Namespace, created.Name)
		// Release the Secret lock before refreshing CronJobs: objlock.go
		// orders CronJob before Secret, so the refresh must not run under
		// this lock. The shared Namespace lock is still held.
		s.unlockAndRefreshCronJobs(unlock, ns, created.Name, "")
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		// Controllers update Secrets they own (controller-runtime Update);
		// before this branch a PUT answered 405.
		unlock := s.lockObject("Secret", ns, name)
		defer unlock()
		var secret corev1.Secret
		if !s.decodeOrRespond(w, r, &secret) {
			return
		}
		secret.APIVersion = "v1"
		secret.Kind = "Secret"
		if !s.objectIdentityMatchesURL(w, &secret, ns, name) {
			return
		}
		if err := validateName("namespace", secret.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", secret.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", secret.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(secret.StringData, secret.Data); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSecretSize(&secret); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		existing, err := s.config.Store.GetSecret(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "secrets %q not found", name)
			return
		}
		normalizeSecret(&secret)
		// A Secret stored before q8s defaulted the type has type "": the
		// same as Opaque.
		existingType := existing.Type
		if existingType == "" {
			existingType = corev1.SecretTypeOpaque
		}
		if secret.Type != existingType {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid",
				"Secret %q is invalid: type: Invalid value: %q: field is immutable", name, secret.Type)
			return
		}
		if err := s.validateSecretBasicAuth(&secret); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "Secret %q is invalid: %s", secret.Name, err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(&secret, existing)
			encode(w, &secret, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateSecret(&secret)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.removeStaleSecretFiles(updated)
		s.writeSecretFiles(updated)
		s.regenerateClientAuthTLSOptions(updated.Namespace, updated.Name)
		s.regenerateBasicAuthMiddlewares(updated.Namespace, updated.Name)
		s.refreshProjectedVolumes("Secret", updated.Namespace, updated.Name)
		// See the POST branch: unlock before the CronJob refresh.
		s.unlockAndRefreshCronJobs(unlock, ns, updated.Name, "")
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		unlock := s.lockObject("Secret", ns, name)
		defer unlock()
		sec, err := s.config.Store.GetSecret(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(sec)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
		if isJSONPatch(r) {
			// RFC 6902 JSON Patch — an array of ops (Terraform's provider
			// patches Secret data keys this way, since merge patches cannot
			// delete map entries).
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.Secret
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", patched.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDataKeys(patched.StringData, patched.Data); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSecretSize(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		normalizeSecret(&patched)
		if err := s.validateSecretBasicAuth(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "Secret %q is invalid: %s", patched.Name, err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(&patched, sec)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateSecret(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.removeStaleSecretFiles(updated)
		s.writeSecretFiles(updated)
		s.regenerateClientAuthTLSOptions(updated.Namespace, updated.Name)
		s.regenerateBasicAuthMiddlewares(updated.Namespace, updated.Name)
		s.refreshProjectedVolumes("Secret", updated.Namespace, updated.Name)
		// See the POST branch: unlock before the CronJob refresh.
		s.unlockAndRefreshCronJobs(unlock, ns, updated.Name, "")
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Secrets(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, sec := range s.config.Store.Secrets(ns) {
						names = append(names, sec.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Secret", ns, n, s.deleteSecretByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetSecret(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Secret", ns, name, s.deleteSecretByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- ServiceAccounts ---

// handleServiceAccounts serves core v1 ServiceAccount objects. q8s stores no
// token Secrets for them: a ServiceAccount is only the identity a pod's
// credential request is checked against.
func (s *Server) handleServiceAccounts(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*corev1.ServiceAccount { return s.config.Store.ServiceAccounts(ns) }, serviceAccountsToTable,
				func(items []corev1.ServiceAccount) *corev1.ServiceAccountList {
					return &corev1.ServiceAccountList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccountList"}, Items: items}
				})
			return
		}
		sa, err := s.config.Store.GetServiceAccount(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if isTableRequest(r) {
			encodeTable(w, serviceAccountsToTable([]*corev1.ServiceAccount{sa}, s.rv()))
			return
		}
		encode(w, sa, http.StatusOK)
	case http.MethodPost:
		var sa corev1.ServiceAccount
		if !s.decodeOrRespond(w, r, &sa) {
			return
		}
		sa.APIVersion = "v1"
		sa.Kind = "ServiceAccount"
		if !s.objectIdentityMatchesURL(w, &sa, ns, "") {
			return
		}
		if err := validateName("namespace", sa.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", sa.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", sa.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			if _, err := s.config.Store.GetServiceAccount(ns, sa.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"serviceaccount %q already exists in namespace %q", sa.Name, ns)
				return
			}
			s.dryRunCreated(&sa)
			encode(w, &sa, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateServiceAccount(&sa)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		var sa corev1.ServiceAccount
		if !s.decodeOrRespond(w, r, &sa) {
			return
		}
		sa.APIVersion = "v1"
		sa.Kind = "ServiceAccount"
		if !s.objectIdentityMatchesURL(w, &sa, ns, name) {
			return
		}
		if err := validateName("namespace", sa.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", sa.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", sa.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			existing, err := s.config.Store.GetServiceAccount(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&sa, existing)
			encode(w, &sa, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateServiceAccount(&sa)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		sa, err := s.config.Store.GetServiceAccount(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(sa)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched corev1.ServiceAccount
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateLabels("metadata.labels", patched.Labels); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(&patched, sa)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateServiceAccount(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.ServiceAccounts(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, sa := range s.config.Store.ServiceAccounts(ns) {
						names = append(names, sa.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "ServiceAccount", ns, n, s.config.Store.DeleteServiceAccount)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetServiceAccount(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "ServiceAccount", ns, name, s.config.Store.DeleteServiceAccount); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Events ---

// handleEvents is GET/watch-only: events are synthetic, generated by the
// store as a side effect of other resources' lifecycle, never created,
// patched, or deleted directly by a client.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, ns string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	involved := eventInvolvedObjectFilter(r.URL.Query().Get("fieldSelector"))
	respondList(w, r, s, func() []*corev1.Event {
		events := s.config.Store.Events(ns)
		if len(involved) == 0 {
			return events
		}
		out := events[:0]
		for _, ev := range events {
			if eventMatchesInvolved(ev, involved) {
				out = append(out, ev)
			}
		}
		return out
	}, eventsToTable,
		func(items []corev1.Event) *corev1.EventList {
			return &corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}, Items: items}
		})
}

// eventInvolvedObjectFilter keeps the involvedObject.name, .namespace and
// .kind equality terms of an events fieldSelector; kubectl describe selects an
// object's events with them. It is an early filter only: respondList validates
// the whole selector and applies every other supported event field.
// involvedObject.uid is ignored: q8s records some events before the object's
// UID is known, and name plus kind is unique.
func eventInvolvedObjectFilter(sel string) map[string]string {
	terms := map[string]string{}
	parsed, err := fields.ParseSelector(sel)
	if err != nil {
		return terms
	}
	for _, field := range []string{"involvedObject.name", "involvedObject.namespace", "involvedObject.kind"} {
		if value, found := parsed.RequiresExactMatch(field); found {
			terms[field] = value
		}
	}
	return terms
}

func eventMatchesInvolved(ev *corev1.Event, terms map[string]string) bool {
	for field, value := range terms {
		got := ev.InvolvedObject.Name
		switch field {
		case "involvedObject.namespace":
			got = ev.InvolvedObject.Namespace
		case "involvedObject.kind":
			got = ev.InvolvedObject.Kind
		}
		if got != value {
			return false
		}
	}
	return true
}

// --- apps/v1 ---

func (s *Server) handleAppsNamespaced(w http.ResponseWriter, r *http.Request) {
	parts := strings.TrimPrefix(r.URL.Path, "/apis/apps/v1/namespaces/")
	parts = strings.TrimSuffix(parts, "/")
	pieces := strings.SplitN(parts, "/", 3)
	if len(pieces) < 2 {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid apps namespace resource path")
		return
	}
	ns, resource := pieces[0], pieces[1]
	name := ""
	if len(pieces) == 3 {
		name = pieces[2]
	}
	switch resource {
	case "deployments":
		s.handleDeployments(w, r, ns, name)
	case "daemonsets":
		s.handleDaemonSets(w, r, ns, name)
	case "statefulsets", "replicasets":
		s.handleAppsStub(w, r, resource)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource %q not found", resource)
	}
}

func (s *Server) handleAppsClusterList(w http.ResponseWriter, r *http.Request, resource string) {
	switch resource {
	case "deployments":
		respondList(w, r, s, func() []*appsv1.Deployment {
			return deploymentsWithoutDaemonSets(s.config.Store.AllDeployments())
		}, deploymentsToTable,
			func(items []appsv1.Deployment) *appsv1.DeploymentList {
				return &appsv1.DeploymentList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DeploymentList"}, Items: items}
			})
	case "daemonsets":
		respondList(w, r, s, func() []*appsv1.DaemonSet { return s.daemonSetsWithStatus("") }, daemonsetsToTable,
			func(items []appsv1.DaemonSet) *appsv1.DaemonSetList {
				return &appsv1.DaemonSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSetList"}, Items: items}
			})
	case "statefulsets", "replicasets":
		s.handleAppsStub(w, r, resource)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "resource %q not found", resource)
	}
}

// handleAppsStub serves statefulsets/replicasets as permanently empty,
// GET/watch-only collections — see the comment in server.go for why.
func (s *Server) handleAppsStub(w http.ResponseWriter, r *http.Request, resource string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch resource {
	case "statefulsets":
		respondList(w, r, s, func() []*appsv1.StatefulSet { return nil }, statefulsetsToTable,
			func(items []appsv1.StatefulSet) *appsv1.StatefulSetList {
				return &appsv1.StatefulSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSetList"}, Items: items}
			})
	case "replicasets":
		respondList(w, r, s, func() []*appsv1.ReplicaSet { return nil }, replicasetsToTable,
			func(items []appsv1.ReplicaSet) *appsv1.ReplicaSetList {
				return &appsv1.ReplicaSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSetList"}, Items: items}
			})
	}
}

// withDeploymentStatus returns a copy of dep with its .status populated from
// live pod state: ReadyReplicas is the number of matching Running pods, and
// ObservedGeneration is set to the current Generation. Real Kubernetes has a
// controller writing this; q8s derives it on read instead, which is what lets
// `kubectl rollout status` (gated on observedGeneration >= generation, then on
// replica readiness) actually terminate. See tic-773b.
func (s *Server) withDeploymentStatus(dep *appsv1.Deployment) *appsv1.Deployment {
	d := dep.DeepCopy()
	desired := deploymentReplicas(d)
	var ready int32
	for i := int32(0); i < desired; i++ {
		instanceName := quadlet.DeploymentInstanceName(d.Name, i)
		pod, err := s.config.Store.GetPod(d.Namespace, instanceName)
		if err == nil && pod.Status.Phase == corev1.PodRunning && store.PodReady(pod) {
			ready++
		}
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.Replicas = desired
	d.Status.ReadyReplicas = ready
	d.Status.AvailableReplicas = ready
	d.Status.UpdatedReplicas = desired
	// Conditions are derived on read, like the rest of the status: q8s has
	// no Deployment controller. Progressing is deliberately absent because
	// q8s has no progress deadline to report against.
	since := d.CreationTimestamp
	available := appsv1.DeploymentCondition{
		Type:               appsv1.DeploymentAvailable,
		LastUpdateTime:     since,
		LastTransitionTime: since,
	}
	if ready >= desired {
		available.Status = corev1.ConditionTrue
		available.Reason = "MinimumReplicasAvailable"
	} else {
		available.Status = corev1.ConditionFalse
		available.Reason = "MinimumReplicasUnavailable"
	}
	d.Status.Conditions = []appsv1.DeploymentCondition{available}
	if message := podSecurityBlockedMessage(d); message != "" {
		d.Status.Conditions = append(d.Status.Conditions, deploymentReplicaFailureCondition(d, message))
	}
	return d
}

// deploymentsWithoutDaemonSets hides the stored Deployments that are served
// as DaemonSets. Internal machinery keeps reading them through the store.
func deploymentsWithoutDaemonSets(deps []*appsv1.Deployment) []*appsv1.Deployment {
	out := make([]*appsv1.Deployment, 0, len(deps))
	for _, dep := range deps {
		if isDaemonSetDeployment(dep) {
			continue
		}
		out = append(out, dep)
	}
	return out
}

func (s *Server) handleDeployments(w http.ResponseWriter, r *http.Request, ns, name string) {
	// Route subresources: deployments/{name}/scale
	if i := strings.IndexByte(name, '/'); i >= 0 {
		depName, sub := name[:i], name[i+1:]
		if sub == "scale" {
			s.handleDeploymentScale(w, r, ns, depName)
		} else {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "subresource %q not supported", sub)
		}
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}

	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}

	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*appsv1.Deployment {
				deps := deploymentsWithoutDaemonSets(s.config.Store.Deployments(ns))
				for i, d := range deps {
					deps[i] = s.withDeploymentStatus(d)
				}
				return deps
			}, deploymentsToTable,
				func(items []appsv1.Deployment) *appsv1.DeploymentList {
					return &appsv1.DeploymentList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DeploymentList"}, Items: items}
				})
		} else {
			dep, err := s.config.Store.GetDeployment(ns, name)
			if err != nil || isDaemonSetDeployment(dep) {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "deployment %q not found in namespace %q", name, ns)
				return
			}
			dep = s.withDeploymentStatus(dep)
			if isTableRequest(r) {
				encodeTable(w, deploymentsToTable([]*appsv1.Deployment{dep}, s.rv()))
				return
			}
			encode(w, dep, http.StatusOK)
		}
	case http.MethodPost:
		var dep appsv1.Deployment
		if !s.decodeOrRespond(w, r, &dep) {
			return
		}
		dep.APIVersion = "apps/v1"
		dep.Kind = "Deployment"
		if !s.objectIdentityMatchesURL(w, &dep, ns, "") {
			return
		}
		defaultDeployment(&dep)
		s.warnNodeSelectorNotEnforced(w, &dep.Spec.Template.Spec)
		if err := validateName("namespace", dep.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", dep.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("deployment spec.template.spec", &dep.Spec.Template.Spec, true); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDeploymentLabels(&dep); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("deployment spec.template", &dep.Spec.Template.Spec, dep.Spec.Template.Labels, dep.Spec.Template.Annotations, deploymentReplicas(&dep)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &dep.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.deploymentHostPortConflict(&dep); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Deployment", ns, dep.Name, &dep.Spec.Template.ObjectMeta, &dep.Spec.Template.Spec)
		setPodSecurityBlocked(&dep, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "deployments", ns, dep.Name, &dep.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		unlock := s.lockObject("Deployment", ns, dep.Name)
		defer unlock()
		if dry {
			if existing, gerr := s.config.Store.GetDeployment(dep.Namespace, dep.Name); gerr == nil {
				if isDaemonSetDeployment(existing) {
					s.respondStatus(w, http.StatusConflict, "AlreadyExists",
						"a DaemonSet named %q already exists in namespace %q; a DaemonSet and a Deployment cannot share a name", dep.Name, dep.Namespace)
					return
				}
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"deployment %q already exists in namespace %q", dep.Name, dep.Namespace)
				return
			}
			s.dryRunDeploymentCreated(&dep)
			encode(w, &dep, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateDeployment(&dep)
		if err != nil {
			if existing, gerr := s.config.Store.GetDeployment(dep.Namespace, dep.Name); gerr == nil && isDaemonSetDeployment(existing) {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"a DaemonSet named %q already exists in namespace %q; a DaemonSet and a Deployment cannot share a name", dep.Name, dep.Namespace)
				return
			}
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("Deployment", ns, created.Name, deploymentPodName(created.Name), created.UID, blockedMessage)
		} else {
			s.generateDeploymentQuadlets(created)
		}
		s.regenerateIngressConfigs(ns)
		s.svcProxyChanged()
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		// Full-resource replace (kubectl replace / client-go Update()).
		// Mirrors the Ingress and ConfigMap PUT handlers. Latent until a
		// client uses PUT rather than PATCH for Deployment updates, but a
		// real Kubernetes API server always accepts it, so implement it
		// for spec-compliance.
		unlock := s.lockObject("Deployment", ns, name)
		defer unlock()
		var dep appsv1.Deployment
		if !s.decodeOrRespond(w, r, &dep) {
			return
		}
		dep.APIVersion = "apps/v1"
		dep.Kind = "Deployment"
		if !s.objectIdentityMatchesURL(w, &dep, ns, name) {
			return
		}
		defaultDeployment(&dep)
		s.warnNodeSelectorNotEnforced(w, &dep.Spec.Template.Spec)
		if err := validateName("namespace", dep.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", dep.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("deployment spec.template.spec", &dep.Spec.Template.Spec, true); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDeploymentLabels(&dep); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("deployment spec.template", &dep.Spec.Template.Spec, dep.Spec.Template.Labels, dep.Spec.Template.Annotations, deploymentReplicas(&dep)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &dep.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.deploymentHostPortConflict(&dep); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Deployment", ns, dep.Name, &dep.Spec.Template.ObjectMeta, &dep.Spec.Template.Spec)
		setPodSecurityBlocked(&dep, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "deployments", ns, dep.Name, &dep.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		existing, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || isDaemonSetDeployment(existing) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "deployment %q not found in namespace %q", name, ns)
			return
		}
		if dry {
			s.dryRunDeploymentUpdated(&dep, existing)
			encode(w, &dep, http.StatusOK)
			return
		}
		oldR := deploymentReplicas(existing)
		updated, err := s.config.Store.UpdateDeployment(&dep)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("Deployment", ns, updated.Name, deploymentPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.applyDeploymentUpdate(existing, updated, oldR)
		}
		s.regenerateIngressConfigs(ns)
		s.svcProxyChanged()
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		unlock := s.lockObject("Deployment", ns, name)
		defer unlock()
		dep, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || isDaemonSetDeployment(dep) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "deployment %q not found in namespace %q", name, ns)
			return
		}
		oldR := deploymentReplicas(dep)
		// JSON-merge (or RFC 6902 JSON Patch) the patch into the existing
		// deployment so annotations, template changes (e.g. kubectl rollout
		// restart), and replica changes all get persisted correctly.
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(dep)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
		if isJSONPatch(r) {
			// Terraform's provider sends container/spec changes this way
			// (see the Secret PATCH handler above for the same pattern).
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched appsv1.Deployment
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		defaultDeployment(&patched)
		s.warnNodeSelectorNotEnforced(w, &patched.Spec.Template.Spec)
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("deployment spec.template.spec", &patched.Spec.Template.Spec, true); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateDeploymentLabels(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("deployment spec.template", &patched.Spec.Template.Spec, patched.Spec.Template.Labels, patched.Spec.Template.Annotations, deploymentReplicas(&patched)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &patched.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.deploymentHostPortConflict(&patched); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Deployment", ns, patched.Name, &patched.Spec.Template.ObjectMeta, &patched.Spec.Template.Spec)
		setPodSecurityBlocked(&patched, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "deployments", ns, patched.Name, &patched.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		if dry {
			s.dryRunDeploymentUpdated(&patched, dep)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateDeployment(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("Deployment", ns, updated.Name, deploymentPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.applyDeploymentUpdate(dep, updated, oldR)
		}
		s.regenerateIngressConfigs(ns)
		s.svcProxyChanged()
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			deploymentNames := func() []string {
				var names []string
				for _, dep := range deploymentsWithoutDaemonSets(s.config.Store.Deployments(ns)) {
					names = append(names, dep.Name)
				}
				return names
			}
			if dry {
				s.respondDryRunDeleteCollection(w, len(deploymentNames()))
				return
			}
			s.deleteCollection(w, deploymentNames,
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Deployment", ns, n, s.deleteDeploymentByName)
				})
			return
		}
		existing, getErr := s.config.Store.GetDeployment(ns, name)
		if getErr != nil || isDaemonSetDeployment(existing) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "deployment %q not found in namespace %q", name, ns)
			return
		}
		if dry {
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Deployment", ns, name, s.deleteDeploymentByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeploymentScale(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, false)
		if !ok {
			return
		}
		defer release()
		unlock := s.lockObject("Deployment", ns, name)
		defer unlock()
	}
	dep, err := s.config.Store.GetDeployment(ns, name)
	if err != nil || isDaemonSetDeployment(dep) {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "deployment %q not found in namespace %q", name, ns)
		return
	}
	// Scaling changes only replicas, so it is not a host-access change even
	// when the pod template uses host access. RBAC still governs it.
	scaleResp := func(dep *appsv1.Deployment) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"apiVersion": "autoscaling/v1",
			"kind":       "Scale",
			"metadata":   map[string]interface{}{"name": dep.Name, "namespace": dep.Namespace},
			"spec":       map[string]interface{}{"replicas": deploymentReplicas(dep)},
			"status":     map[string]interface{}{"replicas": dep.Status.ReadyReplicas},
		})
	}
	switch r.Method {
	case http.MethodGet:
		scaleResp(dep)
	case http.MethodPatch, http.MethodPut:
		original := dep.DeepCopy()
		oldR := deploymentReplicas(dep)
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		var patch struct {
			Metadata metav1.ObjectMeta `json:"metadata"`
			Spec     struct {
				Replicas *int32 `json:"replicas"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(body, &patch); err == nil {
			if !s.objectIdentityMatchesURL(w, &patch.Metadata, ns, name) {
				return
			}
			if patch.Spec.Replicas != nil {
				dep.Spec.Replicas = patch.Spec.Replicas
			}
		}
		defaultDeployment(dep)
		if err := validateDeploymentScheduling(dep); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodAnnotations("deployment", &dep.Spec.Template.Spec, dep.Spec.Template.Labels, dep.Spec.Template.Annotations, deploymentReplicas(dep)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.deploymentHostPortConflict(dep); err != nil {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
			return
		}
		if dry {
			s.dryRunUpdated(dep, original)
			scaleResp(dep)
			return
		}
		updated, err := s.config.Store.UpdateDeployment(dep)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.scaleDeployment(updated, oldR, deploymentReplicas(updated))
		s.regenerateIngressConfigs(ns)
		s.svcProxyChanged()
		scaleResp(updated)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Cluster-scoped list (kubectl get -A) ---

func (s *Server) handleClusterList(w http.ResponseWriter, r *http.Request, resource string) {
	switch resource {
	case "pods":
		respondListMerged(w, r, s, func() []*corev1.Pod { return s.servedPods(s.config.Store.AllPods()) }, s.derivedPodsExtra(r.Context(), ""), podsToTable,
			func(items []corev1.Pod) *corev1.PodList {
				return &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: items}
			})
	case "services":
		respondList(w, r, s, s.config.Store.AllServices, svcsToTable,
			func(items []corev1.Service) *corev1.ServiceList {
				return &corev1.ServiceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceList"}, Items: items}
			})
	case "endpoints":
		s.handleEndpoints(w, r, "", "")
	case "persistentvolumeclaims":
		respondList(w, r, s, s.config.Store.AllPVCs, pvcsToTable,
			func(items []corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaimList {
				return &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}, Items: items}
			})
	case "configmaps":
		watch := r.URL.Query().Get("watch") == "true"
		rv := s.rootCAConfigMapVersion(watch)
		respondList(w, r, s, func() []*corev1.ConfigMap { return s.allConfigMapsWithRootCA(rv) }, configMapsToTable,
			func(items []corev1.ConfigMap) *corev1.ConfigMapList {
				return &corev1.ConfigMapList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"}, Items: items}
			})
	case "secrets":
		respondList(w, r, s, s.config.Store.AllSecrets, secretsToTable,
			func(items []corev1.Secret) *corev1.SecretList {
				return &corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}, Items: items}
			})
	case "serviceaccounts":
		respondList(w, r, s, s.config.Store.AllServiceAccounts, serviceAccountsToTable,
			func(items []corev1.ServiceAccount) *corev1.ServiceAccountList {
				return &corev1.ServiceAccountList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccountList"}, Items: items}
			})
	case "events":
		respondList(w, r, s, s.config.Store.AllEvents, eventsToTable,
			func(items []corev1.Event) *corev1.EventList {
				return &corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}, Items: items}
			})
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

// --- Namespaces ---

func (s *Server) handleNamespaceList(w http.ResponseWriter, r *http.Request) {
	respondList(w, r, s, s.config.Store.Namespaces, namespacesToTable,
		func(items []corev1.Namespace) *corev1.NamespaceList {
			return &corev1.NamespaceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NamespaceList"}, Items: items}
		})
}

func (s *Server) handleNamespaceGet(w http.ResponseWriter, r *http.Request, name string) {
	ns, err := s.config.Store.GetNamespace(name)
	if err != nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
		return
	}
	if isTableRequest(r) {
		encodeTable(w, namespacesToTable([]*corev1.Namespace{ns}, s.rv()))
		return
	}
	encode(w, ns, http.StatusOK)
}

// handleNamespacePatch merges a patch into an existing namespace. This is
// what the server-side apply wrapper re-dispatches to: namespaces are
// cluster-scoped, so an apply that finds the object must still be able to
// update its labels and annotations.
func (s *Server) handleNamespacePatch(w http.ResponseWriter, r *http.Request, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	unlock := s.lockObject("Namespace", "", name)
	defer unlock()
	ns, err := s.config.Store.GetNamespace(name)
	if err != nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
		return
	}
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	existing, _ := json.Marshal(ns)
	var base map[string]interface{}
	json.Unmarshal(existing, &base)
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
		applyPatchOverlay(r, base, overlay)
	}
	merged, _ := json.Marshal(base)
	var patched corev1.Namespace
	if !s.decodeChecked(w, r, merged, &patched) {
		return
	}
	if patched.Name != name || patched.Namespace != "" {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "namespace %q: name is immutable", name)
		return
	}
	if err := validateLabels("metadata.labels", patched.Labels); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return
	}
	if !s.validatePodSecurityLabels(w, "Namespace", patched.Name, patched.Labels) {
		return
	}
	if dry {
		s.dryRunUpdated(&patched, ns)
		encode(w, &patched, http.StatusOK)
		return
	}
	updated, err := s.config.Store.UpdateNamespace(&patched)
	if err != nil {
		s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	s.namespacePodSecurityChanged(w, ns, updated)
	encode(w, updated, http.StatusOK)
}

func (s *Server) handleNamespaceCreate(w http.ResponseWriter, r *http.Request) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	var ns corev1.Namespace
	if !s.decodeOrRespond(w, r, &ns) {
		return
	}
	ns.APIVersion = "v1"
	ns.Kind = "Namespace"
	if ns.Name == "" && ns.GenerateName != "" {
		ns.SetName(generateObjectName(ns.GenerateName))
	}
	if err := validateName("name", ns.Name); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return
	}
	if err := validateLabels("metadata.labels", ns.Labels); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return
	}
	if !s.validatePodSecurityLabels(w, "Namespace", ns.Name, ns.Labels) {
		return
	}
	unlock := s.lockObject("Namespace", "", ns.Name)
	defer unlock()
	if dry {
		if _, err := s.config.Store.GetNamespace(ns.Name); err == nil {
			s.respondStatus(w, http.StatusConflict, "AlreadyExists",
				"namespaces %q already exists", ns.Name)
			return
		}
		s.dryRunCreated(&ns)
		encode(w, &ns, http.StatusCreated)
		return
	}
	created, err := s.config.Store.CreateNamespace(&ns)
	if err != nil {
		s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
		return
	}
	s.generateNamespaceNetwork(created.Name)
	s.attachNamespaceNetwork(created.Name)
	s.namespacePodSecurityChanged(w, nil, created)
	encode(w, created, http.StatusCreated)
}

// cleanupNamespaceResources stops every workload and removes every file a
// namespace delete owns. The store delete follows after this cleanup, so a
// failed final write leaves the objects in the store without restoring
// anything that was stopped. It returns the pod specs of the stopped
// workloads, so the caller can stop volume units of claims that the namespace
// delete removes from the store; see stopOrphanedPVCVolumeUnits.
func (s *Server) cleanupNamespaceResources(ns string) []corev1.PodSpec {
	var specs []corev1.PodSpec
	// One label-filtered removal covers every debug container in the
	// namespace, including replicas that no longer have a stored pod.
	s.removeNamespaceEphemeralContainers(ns)
	for _, pod := range s.config.Store.Pods(ns) {
		specs = append(specs, pod.Spec)
		s.cancelImagePull(imagePullPodKey(pod.Namespace, pod.Name))
		s.stopPodUnit(pod)
		s.removePodSockets(ns, pod.Name)
		s.removePodQuadlet(pod)
	}
	for _, dep := range s.config.Store.Deployments(ns) {
		specs = append(specs, dep.Spec.Template.Spec)
		s.cancelImagePullsForDeployment(dep)
		s.stopDeploymentUnits(dep)
		s.removeDeploymentQuadlets(dep)
	}
	for _, job := range s.config.Store.Jobs(ns) {
		specs = append(specs, job.Spec.Template.Spec)
		s.cancelImagePull(imagePullJobKey(job.Namespace, job.Name))
		s.stopJobUnit(job)
		s.removeJobQuadlet(job)
	}
	for _, cj := range s.config.Store.CronJobs(ns) {
		specs = append(specs, cj.Spec.JobTemplate.Spec.Template.Spec)
		s.cancelImagePull(imagePullCronJobKey(cj.Namespace, cj.Name))
		s.removeCronJobQuadlets(cj)
	}
	for _, cm := range s.config.Store.ConfigMaps(ns) {
		s.removeConfigMapFiles(cm)
	}
	for _, sec := range s.config.Store.Secrets(ns) {
		s.removeSecretFiles(sec)
	}
	// PVCs: drop the .volume quadlet files. The podman volumes themselves
	// are deliberately kept: data is never deleted automatically. The
	// workload units above are already stopped, so this may stop the volume
	// units too; see removePVCVolumeAfterWorkloads.
	for _, pvc := range s.config.Store.PVCs(ns) {
		s.removePVCVolumeAfterWorkloads(pvc)
	}
	// Ingresses: drop the Traefik dynamic configs, or the hostnames keep
	// routing to backends in a namespace that no longer exists.
	for _, ing := range s.config.Store.Ingresses(ns) {
		s.removeTraefikConfig(ing.Namespace, ing.Name)
	}
	// Middlewares and TCP routes live in the same directory and would
	// otherwise keep Traefik config pointing at a deleted namespace.
	for _, mw := range s.config.Store.Middlewares(ns) {
		s.removeTraefikConfigFile(middlewareFilename(mw.Namespace, mw.Name))
		s.removeTraefikConfigFile(legacyMiddlewareFilename(mw.Namespace, mw.Name))
	}
	for _, opt := range s.config.Store.TLSOptions(ns) {
		s.removeTraefikConfigFile(tlsOptionFilename(opt.Namespace, opt.Name))
		s.removeTraefikConfigFile(legacyTLSOptionFilename(opt.Namespace, opt.Name))
	}
	for _, irt := range s.config.Store.IngressRouteTCPs(ns) {
		s.removeTraefikConfigFile(tcpFilename(irt.Namespace, irt.Name))
		s.removeTraefikConfigFile(legacyTCPFilename(irt.Namespace, irt.Name))
	}
	// Services: drop legacy per-port socket files (see
	// removeLegacyServiceSockets) along with them.
	for _, svc := range s.config.Store.Services(ns) {
		s.removeLegacyServiceSockets(svc)
	}
	// Secret-derived EnvironmentFiles live in {secretDir}/{ns}/_env/.
	// The per-secret loop above removed the per-secret dirs; removing the
	// namespace parent now also clears _env in one step.
	if secretDir := s.secretBaseDir(); secretDir != "" {
		if err := os.RemoveAll(filepath.Join(secretDir, ns)); err != nil {
			fmt.Printf("remove secret tree %s/%s: %v\n", secretDir, ns, err)
		}
	}
	// EmptyDir volumes carry the namespace in their name and have no other
	// owner left once the namespace is gone. PVC volumes are deliberately
	// kept: their data is never deleted automatically.
	s.removeNamespaceEmptyDirVolumes(ns)
	return specs
}

// removeLegacyServiceSockets deletes per-port .socket files that very old
// q8s versions wrote for Service ports. That feature never worked (the files
// landed in the quadlet dir, which systemd never loads; nothing bound the
// port) and has been removed — Service ports are a port map for DNS aliases
// and ingress backend resolution, not a host binding. This cleanup exists
// only so upgraded installs don't keep the dead files forever.
func (s *Server) removeLegacyServiceSockets(svc *corev1.Service) {
	if s.config.QuadletDir == "" {
		return
	}
	var paths []string
	for _, port := range svc.Spec.Ports {
		paths = append(paths, filepath.Join(s.config.QuadletDir, fmt.Sprintf("%s-%d.socket", svc.Name, port.Port)))
	}
	if len(paths) > 0 {
		s.reloadAfterRemove(paths...)
	}
}

// sweepOrphanedSockets deletes every *.socket file in the quadlet dir at
// startup. q8s no longer generates any .socket file (the legacy per-port
// Service socket mechanism never worked — see removeLegacyServiceSockets),
// and removeLegacyServiceSockets only fires reactively on a Service
// delete/update, so a stale socket from an older q8s version can otherwise
// sit in the quadlet dir indefinitely on an untouched Service — harmless
// (systemd never loads .socket files from the quadlet-only dir) but
// confusing to anyone debugging host-port reachability by hand. Returns
// true if it removed anything, so the caller can fold a daemon-reload into
// its existing one. See tic-845d.
func (s *Server) sweepOrphanedSockets() bool {
	if s.config.QuadletDir == "" {
		return false
	}
	matches, err := filepath.Glob(filepath.Join(s.config.QuadletDir, "*.socket"))
	if err != nil {
		fmt.Printf("sweep sockets: glob: %v\n", err)
		return false
	}
	removed := false
	for _, path := range matches {
		if err := os.Remove(path); err != nil {
			fmt.Printf("sweep sockets: remove %s: %v\n", path, err)
			continue
		}
		fmt.Printf("swept orphaned socket %s\n", filepath.Base(path))
		removed = true
	}
	return removed
}

func (s *Server) handleNamespaceDelete(w http.ResponseWriter, r *http.Request, name string) {
	// The Namespace lock is exclusive here and shared by every namespaced
	// write. Taking it before the existence check means a concurrent create
	// either finishes first (and its unit files are cleaned up below) or waits
	// and is then refused because the namespace is gone.
	unlock := s.lockObject("Namespace", "", name)
	defer unlock()
	if _, err := s.config.Store.GetNamespace(name); err != nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
		return
	}
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if dry {
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
		return
	}
	specs := s.cleanupNamespaceResources(name)
	if err := s.config.Store.DeleteNamespaceWithResources(name); err != nil {
		s.respondStoreError(w, deleteStoreError("namespace", name, err), http.StatusNotFound, "NotFound")
		return
	}
	s.leases.purgeNamespace(name)
	if s.config.CRStore != nil {
		if err := s.config.CRStore.DeleteNamespace(name); err != nil {
			s.respondCustomError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
	}
	// The namespace objects are out of the store now, so the claim-user check
	// sees no user left in it. A claim force-deleted while its pod still used
	// it kept its volume unit running; stop it now that the last user is gone.
	s.stopOrphanedPVCVolumeUnits(name, specs...)
	// Disconnect and re-render before the network unit disappears: podman
	// refuses to remove a network while containers are still joined to it.
	s.detachNamespaceNetwork(name)
	s.removeNamespaceNetwork(name)
	encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
}

// --- batch/v1 ---

func (s *Server) handleBatchNamespaced(w http.ResponseWriter, r *http.Request) {
	ns, resource, name, ok := parseBatchNamespaceResource(r.URL.Path)
	if !ok {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", "invalid batch namespace resource path")
		return
	}
	switch resource {
	case "jobs":
		s.handleJobs(w, r, ns, name)
	case "cronjobs":
		s.handleCronJobs(w, r, ns, name)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

func (s *Server) handleBatchClusterList(w http.ResponseWriter, r *http.Request, resource string) {
	switch resource {
	case "jobs":
		respondListMerged(w, r, s, func() []*batchv1.Job { return normalizeJobs(s.config.Store.AllJobs()) }, s.cronRunJobsExtra(r.Context(), ""), jobsToTable,
			func(items []batchv1.Job) *batchv1.JobList {
				return &batchv1.JobList{TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "JobList"}, Items: items}
			})
	case "cronjobs":
		s.respondListCronJobs(w, r, s.config.Store.AllCronJobs, cronJobsToTable,
			func(items []batchv1.CronJob) *batchv1.CronJobList {
				return &batchv1.CronJobList{TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJobList"}, Items: items}
			})
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

// --- Jobs ---

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if s.rejectCronRunJobWrite(w, r, ns, name) {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondListMerged(w, r, s, func() []*batchv1.Job { return normalizeJobs(s.config.Store.Jobs(ns)) }, s.cronRunJobsExtra(r.Context(), ns), jobsToTable,
				func(items []batchv1.Job) *batchv1.JobList {
					return &batchv1.JobList{TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "JobList"}, Items: items}
				})
		} else {
			job, err := s.getJob(r.Context(), ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, jobsToTable([]*batchv1.Job{job}, s.rv()))
				return
			}
			encode(w, job, http.StatusOK)
		}
	case http.MethodPost:
		var job batchv1.Job
		if !s.decodeOrRespond(w, r, &job) {
			return
		}
		job.APIVersion = "batch/v1"
		job.Kind = "Job"
		if !s.objectIdentityMatchesURL(w, &job, ns, "") {
			return
		}
		defaultJob(&job)
		if err := validateName("namespace", job.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", job.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateJobLabels(&job); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("job spec.template.spec", &job.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("job spec.template.spec", &job.Spec.Template.Spec, podSpecValidation{fieldPath: "spec.template.spec"}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &job.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("job spec.template", job.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Job", ns, job.Name, &job.Spec.Template.ObjectMeta, &job.Spec.Template.Spec)
		setPodSecurityBlocked(&job, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "jobs", ns, job.Name, &job.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		ensureJobPodIdentity(&job)
		// The pod address is server-owned: a client cannot pin one.
		delete(job.Annotations, quadlet.AnnotationPodIP)
		unlock := s.lockObject("Job", ns, job.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetJob(ns, job.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"job %q already exists in namespace %q", job.Name, ns)
				return
			}
			s.dryRunCreated(&job)
			encode(w, &job, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateJob(&job)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		stored, ipReady := s.ensureJobPodIP(created)
		if stored != nil {
			created = stored
		}
		if ipReady {
			if blocked {
				s.recordPodSecurityFailedCreate("Job", ns, created.Name, jobPodName(created.Name), created.UID, blockedMessage)
			} else {
				s.generateJobQuadlet(created)
			}
		}
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		// Full-resource replace (kubectl replace / client-go Update()).
		unlock := s.lockObject("Job", ns, name)
		defer unlock()
		var job batchv1.Job
		if !s.decodeOrRespond(w, r, &job) {
			return
		}
		job.APIVersion = "batch/v1"
		job.Kind = "Job"
		if !s.objectIdentityMatchesURL(w, &job, ns, name) {
			return
		}
		defaultJob(&job)
		if err := validateName("namespace", job.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", job.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateJobLabels(&job); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("job spec.template.spec", &job.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("job spec.template.spec", &job.Spec.Template.Spec, podSpecValidation{fieldPath: "spec.template.spec"}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &job.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("job spec.template", job.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Job", ns, job.Name, &job.Spec.Template.ObjectMeta, &job.Spec.Template.Spec)
		setPodSecurityBlocked(&job, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "jobs", ns, job.Name, &job.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		existing, err := s.config.Store.GetJob(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		// Compare the templates with the derived Pod identity applied to
		// both sides: a Job stored before this defaulting existed still
		// accepts a PUT that repeats its user template, and the template
		// labels added at create time cannot be removed by a PUT.
		ensureJobPodIdentity(&job)
		ensureJobPodIdentity(existing)
		defaultJob(existing)
		// A Job's pod template is immutable, as in Kubernetes. Only
		// metadata (labels, annotations) can change through a PUT.
		if !equality.Semantic.DeepEqual(job.Spec.Template, existing.Spec.Template) {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "job spec.template: field is immutable")
			return
		}
		if job.CreationTimestamp.IsZero() {
			job.CreationTimestamp = existing.CreationTimestamp
		}
		// Status and the fixed pod address are server-owned: a PUT on the main
		// resource cannot change either.
		job.Status = existing.Status
		preserveJobPodIPAnnotation(existing, &job)
		if dry {
			s.dryRunUpdated(&job, existing)
			encode(w, &job, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateJob(&job)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("Job", ns, updated.Name, jobPodName(updated.Name), updated.UID, blockedMessage)
		}
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		unlock := s.lockObject("Job", ns, name)
		defer unlock()
		job, err := s.config.Store.GetJob(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(job)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched batchv1.Job
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		defaultJob(&patched)
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateJobLabels(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("job spec.template.spec", &patched.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("job spec.template.spec", &patched.Spec.Template.Spec, podSpecValidation{fieldPath: "spec.template.spec"}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.template.spec", &patched.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("job spec.template", patched.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "Job", ns, patched.Name, &patched.Spec.Template.ObjectMeta, &patched.Spec.Template.Spec)
		setPodSecurityBlocked(&patched, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "jobs", ns, patched.Name, &patched.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		ensureJobPodIdentity(&patched)
		preserveJobPodIPAnnotation(job, &patched)
		if dry {
			s.dryRunUpdated(&patched, job)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateJob(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("Job", ns, updated.Name, jobPodName(updated.Name), updated.UID, blockedMessage)
		} else if s.config.QuadletDir != "" {
			if resolved, envFile, secretArgs, err := s.resolvedJobEnv(updated); err == nil {
				if files, err := quadlet.JobUnitsWithDevices(resolved.Name, resolved, s.config.ConfigDir, s.podPVCMap(resolved.Namespace, resolved.Spec.Template.Spec), envFile, s.config.Devices, s.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec.Template.Spec, secretArgs)); err == nil {
					s.deployJobFiles(updated, files, nil)
				}
			}
		}
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Jobs(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, j := range s.config.Store.Jobs(ns) {
						names = append(names, j.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Job", ns, n, s.deleteJobByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetJob(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Job", ns, name, s.deleteJobByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- CronJobs ---

func (s *Server) handleCronJobs(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		release, ok := s.beginNamespacedWrite(w, ns, r.Method == http.MethodPost)
		if !ok {
			return
		}
		defer release()
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			s.respondListCronJobs(w, r, func() []*batchv1.CronJob { return s.config.Store.CronJobs(ns) }, cronJobsToTable,
				func(items []batchv1.CronJob) *batchv1.CronJobList {
					return &batchv1.CronJobList{TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJobList"}, Items: items}
				})
		} else {
			cj, err := s.config.Store.GetCronJob(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.fillCronJobRunStatus(r.Context(), cj)
			if isTableRequest(r) {
				encodeTable(w, cronJobsToTable([]*batchv1.CronJob{cj}, s.rv()))
				return
			}
			encode(w, cj, http.StatusOK)
		}
	case http.MethodPost:
		var cj batchv1.CronJob
		if !s.decodeOrRespond(w, r, &cj) {
			return
		}
		cj.APIVersion = "batch/v1"
		cj.Kind = "CronJob"
		if !s.objectIdentityMatchesURL(w, &cj, ns, "") {
			return
		}
		defaultCronJob(&cj)
		if err := validateName("namespace", cj.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", cj.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobLabels(&cj); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("cronjob spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("cronjob spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, cronJobPodSpecValidation(&cj.Spec.JobTemplate.Spec.Template.Spec)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("cronjob spec.jobTemplate.spec.template", cj.Spec.JobTemplate.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobTimeZone(cj.Spec.TimeZone); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "CronJob", ns, cj.Name, &cj.Spec.JobTemplate.Spec.Template.ObjectMeta, &cj.Spec.JobTemplate.Spec.Template.Spec)
		setPodSecurityBlocked(&cj, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "cronjobs", ns, cj.Name, &cj.Spec.JobTemplate.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		unlock := s.lockObject("CronJob", ns, cj.Name)
		defer unlock()
		if dry {
			if _, err := s.config.Store.GetCronJob(ns, cj.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"cronjob %q already exists in namespace %q", cj.Name, ns)
				return
			}
			s.dryRunCreated(&cj)
			encode(w, &cj, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateCronJob(&cj)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("CronJob", ns, created.Name, jobPodName(created.Name), created.UID, blockedMessage)
		} else {
			s.generateCronJobQuadlets(created)
		}
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		// Full-resource replace (kubectl replace / client-go Update()).
		unlock := s.lockObject("CronJob", ns, name)
		defer unlock()
		var cj batchv1.CronJob
		if !s.decodeOrRespond(w, r, &cj) {
			return
		}
		cj.APIVersion = "batch/v1"
		cj.Kind = "CronJob"
		if !s.objectIdentityMatchesURL(w, &cj, ns, name) {
			return
		}
		defaultCronJob(&cj)
		if err := validateName("namespace", cj.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", cj.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobLabels(&cj); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("cronjob spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("cronjob spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, cronJobPodSpecValidation(&cj.Spec.JobTemplate.Spec.Template.Spec)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.jobTemplate.spec.template.spec", &cj.Spec.JobTemplate.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("cronjob spec.jobTemplate.spec.template", cj.Spec.JobTemplate.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobTimeZone(cj.Spec.TimeZone); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "CronJob", ns, cj.Name, &cj.Spec.JobTemplate.Spec.Template.ObjectMeta, &cj.Spec.JobTemplate.Spec.Template.Spec)
		setPodSecurityBlocked(&cj, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "cronjobs", ns, cj.Name, &cj.Spec.JobTemplate.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		existing, err := s.config.Store.GetCronJob(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if cj.CreationTimestamp.IsZero() {
			cj.CreationTimestamp = existing.CreationTimestamp
		}
		// Status is server-owned: a PUT on the main resource cannot change it.
		cj.Status = existing.Status
		if dry {
			s.dryRunUpdated(&cj, existing)
			encode(w, &cj, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateCronJob(&cj)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("CronJob", ns, updated.Name, jobPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.generateCronJobQuadlets(updated)
		}
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		unlock := s.lockObject("CronJob", ns, name)
		defer unlock()
		cj, err := s.config.Store.GetCronJob(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(cj)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched batchv1.CronJob
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		defaultCronJob(&patched)
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobLabels(&patched); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateSingleContainer("cronjob spec.jobTemplate.spec.template.spec", &patched.Spec.JobTemplate.Spec.Template.Spec, false); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validatePodSpecShape("cronjob spec.jobTemplate.spec.template.spec", &patched.Spec.JobTemplate.Spec.Template.Spec, cronJobPodSpecValidation(&patched.Spec.JobTemplate.Spec.Template.Spec)); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := s.validateCommandSecretRefs(ns, "spec.jobTemplate.spec.template.spec", &patched.Spec.JobTemplate.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateUserNSSizeAnnotation("cronjob spec.jobTemplate.spec.template", patched.Spec.JobTemplate.Spec.Template.Annotations); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		if err := validateCronJobTimeZone(patched.Spec.TimeZone); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}
		blocked, blockedMessage := s.workloadPodSecurity(w, r, "CronJob", ns, patched.Name, &patched.Spec.JobTemplate.Spec.Template.ObjectMeta, &patched.Spec.JobTemplate.Spec.Template.Spec)
		setPodSecurityBlocked(&patched, blockedMessage)
		if s.rejectServiceAccountEscalation(w, r, "cronjobs", ns, patched.Name, &patched.Spec.JobTemplate.Spec.Template.Spec, "run a workload as ServiceAccount") {
			return
		}
		if dry {
			s.dryRunUpdated(&patched, cj)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateCronJob(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("CronJob", ns, updated.Name, jobPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.generateCronJobQuadlets(updated)
		}
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.CronJobs(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, cj := range s.config.Store.CronJobs(ns) {
						names = append(names, cj.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "CronJob", ns, n, s.deleteCronJobByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetCronJob(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "CronJob", ns, name, s.deleteCronJobByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleNetworkingNamespaced(w http.ResponseWriter, r *http.Request) {
	ns, resource, name, ok := parseNetworkingNamespaceResource(r.URL.Path)
	if !ok {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", "invalid networking namespace resource path")
		return
	}
	switch resource {
	case "ingresses":
		s.handleIngresses(w, r, ns, name)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

func (s *Server) handleNetworkingClusterList(w http.ResponseWriter, r *http.Request, resource string) {
	switch resource {
	case "ingresses":
		respondList(w, r, s, s.config.Store.AllIngresses, ingressesToTable,
			func(items []networkingv1.Ingress) *networkingv1.IngressList {
				return &networkingv1.IngressList{TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "IngressList"}, Items: items}
			})
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}

// --- Ingresses ---

func (s *Server) handleIngresses(w http.ResponseWriter, r *http.Request, ns, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			respondList(w, r, s, func() []*networkingv1.Ingress { return s.config.Store.Ingresses(ns) }, ingressesToTable,
				func(items []networkingv1.Ingress) *networkingv1.IngressList {
					return &networkingv1.IngressList{TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "IngressList"}, Items: items}
				})
		} else {
			ing, err := s.config.Store.GetIngress(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			if isTableRequest(r) {
				encodeTable(w, ingressesToTable([]*networkingv1.Ingress{ing}, s.rv()))
				return
			}
			encode(w, ing, http.StatusOK)
		}
	case http.MethodPost:
		var ing networkingv1.Ingress
		if !s.decodeOrRespond(w, r, &ing) {
			return
		}
		ing.APIVersion = "networking.k8s.io/v1"
		ing.Kind = "Ingress"
		if !s.objectIdentityMatchesURL(w, &ing, ns, "") {
			return
		}
		if err := validateName("namespace", ing.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", ing.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateIngress(&ing); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		addIngressTLSWarning(w, &ing)
		if dry {
			if _, err := s.config.Store.GetIngress(ns, ing.Name); err == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"ingress %q already exists in namespace %q", ing.Name, ns)
				return
			}
			s.dryRunCreated(&ing)
			encode(w, &ing, http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateIngress(&ing)
		if err != nil {
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		s.generateTraefikConfig(created)
		encode(w, created, http.StatusCreated)
	case http.MethodPut:
		var ing networkingv1.Ingress
		if !s.decodeOrRespond(w, r, &ing) {
			return
		}
		ing.APIVersion = "networking.k8s.io/v1"
		ing.Kind = "Ingress"
		if !s.objectIdentityMatchesURL(w, &ing, ns, name) {
			return
		}
		if err := validateName("namespace", ing.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", ing.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateIngress(&ing); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		addIngressTLSWarning(w, &ing)
		if dry {
			existing, err := s.config.Store.GetIngress(ns, name)
			if err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			s.dryRunUpdated(&ing, existing)
			encode(w, &ing, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateIngress(&ing)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		s.generateTraefikConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodPatch:
		ing, err := s.config.Store.GetIngress(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		existing, _ := json.Marshal(ing)
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patched networkingv1.Ingress
		if !s.decodeChecked(w, r, merged, &patched) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patched, ns, name) {
			return
		}
		if err := validateName("namespace", patched.Namespace); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateName("name", patched.Name); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		if err := validateIngress(&patched); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
			return
		}
		addIngressTLSWarning(w, &patched)
		if dry {
			s.dryRunUpdated(&patched, ing)
			encode(w, &patched, http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateIngress(&patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		s.generateTraefikConfig(updated)
		encode(w, updated, http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			if dry {
				s.respondDryRunDeleteCollection(w, len(s.config.Store.Ingresses(ns)))
				return
			}
			s.deleteCollection(w,
				func() []string {
					var names []string
					for _, ing := range s.config.Store.Ingresses(ns) {
						names = append(names, ing.Name)
					}
					return names
				},
				func(n string) error {
					return s.deleteKindWithPropagation(policy, "Ingress", ns, n, s.deleteIngressByName)
				})
			return
		}
		if dry {
			if _, err := s.config.Store.GetIngress(ns, name); err != nil {
				s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
				return
			}
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		if err := s.deleteKindWithPropagation(policy, "Ingress", ns, name, s.deleteIngressByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Traefik dynamic config ---

// traefikRouterOptions holds the router settings an Ingress requests through
// Traefik's own annotations. Values are parsed defensively: anything that
// fails the validation the API applies is dropped, so an Ingress stored by an
// older q8s (or edited directly in the store) cannot inject config here.
type traefikRouterOptions struct {
	entryPoints  []string
	middlewares  []string
	tls          bool
	certResolver string
	tlsOptions   string
	priority     int
	hasPriority  bool
}

func parseTraefikRouterOptions(annotations map[string]string) traefikRouterOptions {
	var opts traefikRouterOptions
	for _, ep := range splitAnnotationList(annotations[annRouterEntryPoints]) {
		if validateTraefikName(annRouterEntryPoints, ep) == nil {
			opts.entryPoints = append(opts.entryPoints, ep)
		}
	}
	for _, mw := range splitAnnotationList(annotations[annRouterMiddlewares]) {
		if validateTraefikMiddlewareRef(annRouterMiddlewares, mw) == nil {
			opts.middlewares = append(opts.middlewares, middlewareReferenceForFileProvider(mw))
		}
	}
	if v, ok := annotations[annRouterTLS]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			opts.tls = b
		}
	}
	if v, ok := annotations[annRouterTLSCertResolver]; ok && validateTraefikName(annRouterTLSCertResolver, v) == nil {
		opts.certResolver = v
	}
	if v, ok := annotations[annRouterTLSOptions]; ok && validateTraefikTLSOptionRef(annRouterTLSOptions, v) == nil {
		opts.tlsOptions = middlewareReferenceForFileProvider(v)
	}
	if v, ok := annotations[annRouterPriority]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			opts.priority = n
			opts.hasPriority = true
		}
	}
	return opts
}

// middlewareReferenceForFileProvider rewrites a Traefik Kubernetes-provider
// middleware reference to the file provider q8s actually serves Middlewares
// through. <ns>-<name>@kubernetescrd becomes <ns>-<name>@file; references
// without a provider or with any other provider are passed through unchanged.
func middlewareReferenceForFileProvider(ref string) string {
	const suffix = "@kubernetescrd"
	if strings.HasSuffix(ref, suffix) {
		return strings.TrimSuffix(ref, suffix) + "@file"
	}
	return ref
}

// serviceServersScheme returns the scheme Service backends are dialed with.
// Values that fail the validation the API applies are ignored defensively, so
// a Service stored by an older q8s or edited directly in the store cannot
// inject config here. The default is http.
func serviceServersScheme(annotations map[string]string) string {
	if v, ok := annotations[annServiceServersScheme]; ok && validateServiceServersScheme(v) == nil {
		return v
	}
	return "http"
}

// serviceServersTransport returns the serversTransport reference the backend
// Service asks for, or "" when it has none or the stored value is invalid.
// q8s never generates the transport itself; it only references one that the
// admin defined in Traefik's dynamic configuration.
func serviceServersTransport(annotations map[string]string) string {
	v := annotations[annServiceServersTransport]
	if validateTraefikTransportRef(annServiceServersTransport, v) != nil {
		return ""
	}
	return v
}

// servicePassHostHeader returns the passHostHeader value the backend Service
// asks for and whether the annotation is set. An invalid value found in the
// store is ignored, so it can never reach the generated YAML. The second
// result is false when the annotation is absent, and then the generated file
// is unchanged from before the field was supported.
func servicePassHostHeader(annotations map[string]string) (value, ok bool) {
	v, exists := annotations[annServicePassHostHeader]
	if !exists || validateServicePassHostHeader(v) != nil {
		return false, false
	}
	return v == "true", true
}

// yamlFlowList renders items as a quoted YAML flow sequence, the same quoting
// the url lines use, so no item can break out of its scalar.
func yamlFlowList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = fmt.Sprintf("%q", item)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// writeRouterLines appends the annotation-derived router fields (everything
// except tls, which depends on spec.tls as well).
func (o traefikRouterOptions) writeRouterLines(b *strings.Builder) {
	if len(o.entryPoints) > 0 {
		b.WriteString(fmt.Sprintf("      entryPoints: %s\n", yamlFlowList(o.entryPoints)))
	}
	if len(o.middlewares) > 0 {
		b.WriteString(fmt.Sprintf("      middlewares: %s\n", yamlFlowList(o.middlewares)))
	}
	if o.hasPriority {
		b.WriteString(fmt.Sprintf("      priority: %d\n", o.priority))
	}
}

// generateTraefikConfig writes a Traefik dynamic config file for an Ingress.
// The file is placed in TraefikDir and picked up by Traefik's file provider.
func (s *Server) generateTraefikConfig(ing *networkingv1.Ingress) {
	if s.config.TraefikDir == "" {
		return
	}

	routerOpts := parseTraefikRouterOptions(ing.Annotations)
	if routerOpts.certResolver == "" && len(ing.Spec.TLS) > 0 {
		if _, issuer := certManagerIssuer(ing.Annotations); validateTraefikName(annRouterTLSCertResolver, issuer) == nil {
			routerOpts.certResolver = issuer
		}
	}

	var routers, services strings.Builder
	idx := 0
	// keyed by service:portName so one render logs a broken ExternalName
	// backend once, not once per path.
	skippedExternalName := map[string]bool{}

	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			// A path may have no Service backend (resource backends, or an
			// intentionally empty path entry). There is nothing to route to,
			// and dereferencing Backend.Service unconditionally panics —
			// after the object was already stored, leaving the client with
			// a dropped connection and a half-created Ingress.
			if path.Backend.Service == nil {
				continue
			}
			svcName := path.Backend.Service.Name
			svcPort := int32(80)
			if path.Backend.Service.Port.Number != 0 {
				svcPort = path.Backend.Service.Port.Number
			}
			portName := path.Backend.Service.Port.Name

			// Resolve backend addresses via the Service's selector — the
			// same Endpoints model real k8s uses: every pod the selector
			// matches contributes one server, each with its own port. An
			// ExternalName Service resolves to its external name instead.
			servers := s.ingressBackendServers(ing.Namespace, svcName, svcPort, portName)
			if len(servers) == 0 {
				if s.externalNameService(ing.Namespace, svcName) {
					// An ExternalName Service is never dialed through
					// Traefik's own loopback. A port name that does not
					// resolve to one of the Service's ports leaves the path
					// without a backend, so skip it and say so once.
					key := svcName + ":" + portName
					if !skippedExternalName[key] {
						fmt.Printf("traefik config: %s/%s: ExternalName Service %q has no resolvable backend port, skipping path\n", ing.Namespace, ing.Name, svcName)
						skippedExternalName[key] = true
					}
					continue
				}
				// No Service (or none with reachable pods): fall back to the
				// ingress-declared port on localhost, preserving the
				// pre-selector behavior.
				servers = []string{fmt.Sprintf("http://localhost:%d", svcPort)}
			}
			routerName := names.Host(names.KindIngressRoute, ing.Namespace, ing.Name, strconv.Itoa(idx))
			idx++

			// Build router rule
			var ruleParts []string
			if rule.Host != "" {
				ruleParts = append(ruleParts, fmt.Sprintf("Host(`%s`)", rule.Host))
			}
			if pathRule := ingressPathRule(path); pathRule != "" {
				ruleParts = append(ruleParts, pathRule)
			}
			routerRule := "PathPrefix(`/`)"
			if len(ruleParts) > 0 {
				routerRule = strings.Join(ruleParts, " && ")
			}

			routers.WriteString(fmt.Sprintf("    %s:\n", routerName))
			routers.WriteString(fmt.Sprintf("      rule: \"%s\"\n", routerRule))
			routers.WriteString(fmt.Sprintf("      service: %s\n", routerName))
			routerOpts.writeRouterLines(&routers)
			// A router-level tls block replaces the entrypoint's http.tls
			// defaults, so "tls: {}" drops a configured certResolver. That
			// is why the annotation's certResolver and TLS options are
			// repeated per router instead of relying on the entrypoint.
			switch {
			case routerOpts.certResolver != "" || routerOpts.tlsOptions != "":
				routers.WriteString("      tls:\n")
				if routerOpts.certResolver != "" {
					routers.WriteString(fmt.Sprintf("        certResolver: %q\n", routerOpts.certResolver))
				}
				if routerOpts.tlsOptions != "" {
					routers.WriteString(fmt.Sprintf("        options: %q\n", routerOpts.tlsOptions))
				}
			case len(ing.Spec.TLS) > 0 || routerOpts.tls:
				routers.WriteString("      tls: {}\n")
			}

			services.WriteString(fmt.Sprintf("    %s:\n", routerName))
			services.WriteString("      loadBalancer:\n")
			services.WriteString("        servers:\n")
			for _, url := range servers {
				services.WriteString(fmt.Sprintf("          - url: %q\n", url))
			}
			backendAnnotations := s.backendServiceAnnotations(ing.Namespace, svcName)
			if transport := serviceServersTransport(backendAnnotations); transport != "" {
				services.WriteString(fmt.Sprintf("        serversTransport: %q\n", transport))
			}
			if passHostHeader, ok := servicePassHostHeader(backendAnnotations); ok {
				services.WriteString(fmt.Sprintf("        passHostHeader: %t\n", passHostHeader))
			}
		}
	}

	content := fmt.Sprintf("http:\n  routers:\n%s  services:\n%s", routers.String(), services.String())

	filename := names.Host(names.KindIngressFile, ing.Namespace, ing.Name)
	path := filepath.Join(s.config.TraefikDir, filename)
	if err := os.MkdirAll(s.config.TraefikDir, 0755); err != nil {
		fmt.Printf("traefik config: mkdir %s: %v\n", s.config.TraefikDir, err)
		return
	}
	// Unchanged content is not rewritten: Traefik's file watcher reloads on
	// every write, and startup regenerates every Ingress. The legacy file is
	// still removed, because an upgrade leaves one behind even when the new
	// render already matches.
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		s.removeTraefikConfigFile(names.LegacyHost(names.KindIngressFile, ing.Namespace, ing.Name))
		return
	}
	// Write-then-rename so Traefik never reads a half-written file.
	if err := fsutil.WriteFileAtomic(path, []byte(content), 0644); err != nil {
		fmt.Printf("traefik config: write %s: %v\n", path, err)
		return
	}
	s.removeTraefikConfigFile(names.LegacyHost(names.KindIngressFile, ing.Namespace, ing.Name))
	fmt.Printf("traefik config: wrote %s\n", filename)
}

// RegenerateIngressConfigs rewrites the Traefik files of one namespace (only
// files whose content changed are written). The sync loop calls it when the
// set of pods that can serve a namespace's Services changes.
func (s *Server) RegenerateIngressConfigs(ns string) {
	s.regenerateIngressConfigs(ns)
}

// ReconcileIngressConfigs regenerates the Traefik file of every Ingress at
// startup, so files rendered by an older q8s pick up the current backend
// rules. It used to run at the end of ReconcileQuadlets, which skips its tail
// when there is no systemd manager or daemon-reload fails; Traefik files do
// not depend on systemd.
func (s *Server) ReconcileIngressConfigs() {
	if s.config.TraefikDir == "" {
		return
	}
	for _, ns := range s.config.Store.Namespaces() {
		s.regenerateIngressConfigs(ns.Name)
	}
}

// removeTraefikConfig removes the Traefik dynamic config file for an Ingress,
// in both the new and the legacy name. Delete has to clear both until no old
// names remain on the host.
func (s *Server) removeTraefikConfig(ns, name string) {
	s.removeTraefikConfigFile(names.Host(names.KindIngressFile, ns, name))
	s.removeTraefikConfigFile(names.LegacyHost(names.KindIngressFile, ns, name))
}

// --- Startup reconciliation ---

// RestoreEnvFiles re-renders the per-pod Secret-derived EnvironmentFiles
// ({secretDir}/{ns}/_env/*.env) for every stored workload. These live under
// the tmpfs RuntimeDirectory (/run/q8s) and are wiped on every host reboot or
// q8s-api restart, but the quadlet .container units persist on disk and their
// ExecStart references `--env-file .../_env/<pod>.env`. Without this, podman
// fails every restart with exit 125 (env-file missing) and systemd's
// StartLimitBurst eventually gives up — every pod using envFrom/valueFrom on a
// Secret CrashLoopBackOffs after a routine restart. ReconcileQuadlets only
// regenerates *missing* .container files, so on a plain restart (files still
// present) it never re-runs the env render; this closes that gap by rendering
// the env-files unconditionally. Called on startup BEFORE sd_notify(READY), so
// a pod unit ordered After=q8s-api.service finds its env-file already present.
// Errors are logged, not fatal — one unresolvable workload must not block the
// rest. See tic-1507.
func (s *Server) RestoreEnvFiles() {
	if s.secretBaseDir() == "" {
		return
	}
	for _, dep := range s.config.Store.AllDeployments() {
		if podSecurityBlockedMessage(dep) != "" {
			// Held back by Pod Security at write time. Startup reconcile must
			// not re-evaluate pod security, so it leaves the object alone.
			continue
		}
		for i := int32(0); i < deploymentReplicas(dep); i++ {
			pod := s.materializeDeploymentInstance(dep, i)
			if _, _, _, err := s.resolveEnvFrom(pod); err != nil {
				fmt.Printf("restore env-file %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
			}
		}
	}
	for _, pod := range s.config.Store.Pods("") {
		// Deployment-owned pods are rendered via their Deployment above;
		// skip them here (ownership is by OwnerReference, set in
		// materializeDeploymentInstance).
		if isDeploymentOwned(pod) {
			continue
		}
		if _, _, _, err := s.resolveEnvFrom(pod); err != nil {
			fmt.Printf("restore env-file %s/%s: %v\n", pod.Namespace, pod.Name, err)
		}
	}
	for _, job := range s.config.Store.AllJobs() {
		if _, _, _, err := s.resolvedJobEnv(job); err != nil {
			fmt.Printf("restore env-file %s/%s: %v\n", job.Namespace, quadlet.JobEnvBaseName(job.Name), err)
		}
	}
	for _, cj := range s.config.Store.AllCronJobs() {
		if _, _, _, err := s.resolvedCronJobEnv(cj); err != nil {
			fmt.Printf("restore env-file %s/%s: %v\n", cj.Namespace, quadlet.CronJobEnvBaseName(cj.Name), err)
		}
	}
}

// ReconcileQuadlets regenerates missing quadlet/timer files for resources in the store.
// Called on startup so containers come back after an uninstall+reinstall.
func (s *Server) ReconcileQuadlets() {
	quadletDir := s.config.QuadletDir
	if quadletDir == "" {
		return
	}

	needReload := false
	var startUnits []string
	var cronJobsToEnsure []*batchv1.CronJob
	var socketUnitsToStart []string

	// Sweep stale legacy *.socket files left by old q8s versions before
	// regenerating anything; fold the removal into the reload below.
	if s.sweepOrphanedSockets() {
		needReload = true
	}

	missing := func(path string) bool { _, err := os.Stat(path); return err != nil }

	write := func(dir, filename string, content []byte, unitName string, allowNetworkOnly bool) (changed, metadataOnly bool) {
		existing, readErr := os.ReadFile(filepath.Join(dir, filename))
		networkOnly := false
		if readErr == nil && allowNetworkOnly && strings.HasSuffix(filename, ".container") {
			networkOnly = quadlet.NetworkLinesOnly(existing, content)
			if !networkOnly {
				networkOnly = quadlet.NetworkLinesAndStopTimeoutOnly(existing, content) && !stopTimeoutValueChanged(existing, content)
			}
		}
		changedFiles, metadataFiles, _, err := writeQuadletFilesTrackedSplit(dir, map[string][]byte{filename: content})
		if err != nil {
			fmt.Printf("reconcile: write %s: %v\n", filename, err)
			return false, false
		}
		if !changedFiles[filename] {
			return false, false
		}
		fmt.Printf("reconcile: regenerated %s\n", filename)
		needReload = true
		if unitName != "" {
			startUnits = append(startUnits, unitName)
		}
		return true, metadataFiles[filename] || networkOnly
	}

	// Existing pod units are re-rendered too, not only missing ones: a q8s
	// upgrade can change how a unit is rendered (v0.6.1 changed probes), and
	// the files are the source a host recovers from. A pod whose unit
	// actually changed is restarted below if it is running, so the upgrade
	// reaches it; a stopped or finished one only gets the new file. A unit
	// whose only change is a user Label=/Annotation= line is the exception:
	// its file is rewritten but the running container keeps the labels it
	// started with, as it would in Kubernetes (see quadlet.UserMetadataOnly).
	var restartIfActive []string
	// startIfUnknown pairs the unit whose load state tells whether systemd
	// ever generated a service from the pod's files (the -pod.service of a
	// pod-shaped workload, else its one service) with the units to start.
	type unknownCheck struct {
		probe string
		units []string
	}
	var startIfUnknown []unknownCheck
	writePod := func(ns, name string, files map[string][]byte, spec *corev1.PodSpec, wasMissing bool, attachAll bool) {
		changed := false
		restart := false
		for filename, content := range files {
			unit := ""
			if wasMissing && strings.HasSuffix(filename, ".container") {
				unit = strings.TrimSuffix(filename, ".container") + ".service"
			}
			fileChanged, metadataOnly := write(quadletDir, filename, content, unit, attachAll)
			if !fileChanged {
				continue
			}
			changed = true
			if !metadataOnly {
				restart = true
			}
		}
		if s.removeStaleOwnedUnits(quadletDir, ns, name, filenameSet(files)) {
			needReload = true
			changed = true
			restart = true
		}
		if changed && !wasMissing && restart {
			units := podUnitNames(ns, name, spec)
			restartIfActive = append(restartIfActive, units...)
			probe := names.Host(names.KindPodService, ns, name)
			if quadlet.IsPodShape(spec) {
				probe = names.Host(names.KindPodUnit, ns, name)
			}
			startIfUnknown = append(startIfUnknown, unknownCheck{probe: probe, units: units})
		}
	}

	// DaemonSet replica counts are recomputed before any Deployment is
	// reconciled, so a node label changed while q8s was down is honoured on
	// the same startup that brings the units back.
	s.syncDaemonSetReplicas()
	for _, dep := range s.config.Store.AllDeployments() {
		if podSecurityBlockedMessage(dep) != "" {
			// Held back by Pod Security at write time. Startup reconcile must
			// not re-evaluate pod security, so it leaves the object alone.
			continue
		}
		for i := int32(0); i < deploymentReplicas(dep); i++ {
			instanceName := quadlet.DeploymentInstanceName(dep.Name, i)
			f := filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, dep.Namespace, instanceName, ""))
			if quadlet.IsPodShape(&dep.Spec.Template.Spec) {
				f = filepath.Join(quadletDir, names.Host(names.KindPodFile, dep.Namespace, instanceName))
			}
			pod := s.materializeDeploymentInstance(dep, i)
			// Heal instances stored by an older q8s with a stale spec
			// (tic-d0fc) before anything below reads the store. The
			// returned pod carries the fixed address assigned now, so the
			// rendered Network= line is stable from the first start.
			stored, ipReady := s.syncInstancePod(pod)
			if !ipReady {
				// No free address on the namespace network: keep the
				// instance Pending and render nothing until one is free.
				continue
			}
			if stored != nil {
				pod = stored
			}
			// Only hold an instance that has no unit yet: a claim deleted
			// under a running pod must not turn it Pending on restart.
			if claim, message, missingClaim := s.firstMissingClaim(dep.Namespace, dep.Spec.Template.Spec); missingClaim && missing(f) {
				s.markPodWaitingForClaim(dep.Namespace, instanceName, claim, message)
				continue
			}
			if reason, message, missingConfig := s.firstMissingConfigRef(dep.Namespace, &dep.Spec.Template.Spec); missingConfig && missing(f) {
				s.markPodWaitingForConfigRef(dep.Namespace, instanceName, reason, message)
				continue
			}
			if device, insufficient := s.firstInsufficientDevice(&dep.Spec.Template.Spec, dep.Namespace, instanceName); insufficient && missing(f) {
				s.markPodWaitingForDevice(dep.Namespace, instanceName, device)
				continue
			}
			if s.firstHostPortConflict(&dep.Spec.Template.Spec, dep.Namespace, instanceName) && missing(f) {
				s.markPodWaitingForHostPort(dep.Namespace, instanceName)
				continue
			}
			socketUnits, socketChanged := s.reconcilePodSockets(pod, instanceName)
			socketUnitsToStart = append(socketUnitsToStart, socketUnits...)
			if socketChanged {
				needReload = true
			}
			wasMissing := missing(f)
			resolved, envFile, secretArgs, err := s.resolveEnvFrom(pod)
			if err != nil {
				fmt.Printf("reconcile deployment %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
				continue
			}
			resolved = s.instanceRenderPod(resolved, i)
			files, err := podQuadletFiles(instanceName, resolved, s.config.ConfigDir, s.matchingServiceAliases(dep.Namespace, resolved.Labels), s.podPVCMap(dep.Namespace, dep.Spec.Template.Spec), envFile, s.networkAttachments(resolved), s.config.Devices, s.workloadMountWithSecretArgs(dep.Namespace, &resolved.Spec, secretArgs))
			if err != nil {
				fmt.Printf("reconcile deployment %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
				continue
			}
			// An image that is not there yet is pulled first, as on a write:
			// a q8s restart during a pull must not fall back to the pull
			// inside the unit and its start timeout. Nothing is written until
			// the pull is done; the deploy then runs again from the store.
			pullTarget := s.podImagePullTarget(dep.Namespace, instanceName)
			if !s.gateImagePull(pullTarget.key, pullTarget, containerImageRefsForDeploy(files, quadletDir, !wasMissing), func() {
				s.reinvokeDeploymentInstance(dep.Namespace, dep.Name, dep.UID, i, instanceName, pullTarget.uid, !wasMissing)
			}) {
				continue
			}
			writePod(dep.Namespace, instanceName, files, &resolved.Spec, wasMissing, attachAllNetworks(pod))
			s.clearPodWaitingForClaim(dep.Namespace, instanceName)
			s.clearPodWaitingForConfigRef(dep.Namespace, instanceName)
			s.clearPodWaitingForDevice(dep.Namespace, instanceName)
			s.clearPodWaitingForHostPort(dep.Namespace, instanceName)
		}
	}

	for _, pod := range s.config.Store.AllPods() {
		// Deployment instances were handled by their Deployment above, so
		// reconciling them again here would only duplicate socket work.
		if !isDeploymentOwned(pod) {
			socketUnits, socketChanged := s.reconcilePodSockets(pod, pod.Name)
			socketUnitsToStart = append(socketUnitsToStart, socketUnits...)
			if socketChanged {
				needReload = true
			}
		}
		f := filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, pod.Namespace, pod.Name, ""))
		if quadlet.IsPodShape(&pod.Spec) {
			f = filepath.Join(quadletDir, names.Host(names.KindPodFile, pod.Namespace, pod.Name))
		}
		// Deployment instances were rendered by their Deployment above.
		if isDeploymentOwned(pod) {
			continue
		}
		// A stored bare pod without an address (created by an older q8s, or
		// while the namespace subnet was full) gets one now. No free address
		// keeps it Pending and renders no unit.
		if storedPod, ipReady := s.ensurePodIP(pod.Namespace, pod.Name); !ipReady {
			continue
		} else if storedPod != nil {
			pod = storedPod
		}
		if claim, message, missingClaim := s.firstMissingClaim(pod.Namespace, pod.Spec); missingClaim && missing(f) {
			s.markPodWaitingForClaim(pod.Namespace, pod.Name, claim, message)
			continue
		}
		if reason, message, missingConfig := s.firstMissingConfigRef(pod.Namespace, &pod.Spec); missingConfig && missing(f) {
			s.markPodWaitingForConfigRef(pod.Namespace, pod.Name, reason, message)
			continue
		}
		if device, insufficient := s.firstInsufficientDeviceForPod(pod); insufficient && missing(f) {
			s.markPodWaitingForDevice(pod.Namespace, pod.Name, device)
			continue
		}
		if s.firstHostPortConflict(&pod.Spec, pod.Namespace, pod.Name) && missing(f) {
			s.markPodWaitingForHostPort(pod.Namespace, pod.Name)
			continue
		}
		// A bare pod that already ran to completion (restartPolicy Never or
		// OnFailure) gets its file back but is not started again: a missing
		// file (a wiped quadlet dir, or the names migration) must not rerun it.
		finished := pod.Spec.RestartPolicy != "" && pod.Spec.RestartPolicy != corev1.RestartPolicyAlways &&
			(pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed)
		wasMissing := missing(f) && !finished
		resolved, envFile, secretArgs, err := s.resolveEnvFrom(pod)
		if err != nil {
			fmt.Printf("reconcile pod %s/%s: %v\n", pod.Namespace, pod.Name, err)
			continue
		}
		files, err := podQuadletFiles(pod.Name, resolved, s.config.ConfigDir, s.matchingServiceAliases(pod.Namespace, resolved.Labels), s.podPVCMap(pod.Namespace, pod.Spec), envFile, s.networkAttachments(resolved), s.config.Devices, s.workloadMountWithSecretArgs(pod.Namespace, &resolved.Spec, secretArgs))
		if err != nil {
			fmt.Printf("reconcile pod %s/%s: %v\n", pod.Namespace, pod.Name, err)
			continue
		}
		// A pod whose units were never written (a q8s restart during its
		// pull) pulls first, as on create.
		if wasMissing {
			pullTarget := s.podImagePullTarget(pod.Namespace, pod.Name)
			if !s.gateImagePull(pullTarget.key, pullTarget, containerImageRefsForDeploy(files, quadletDir, false), func() {
				s.reinvokePodDeploy(pod.Namespace, pod.Name, pullTarget.uid, false)
			}) {
				continue
			}
		}
		writePod(pod.Namespace, pod.Name, files, &resolved.Spec, wasMissing, attachAllNetworks(pod))
		s.clearPodWaitingForClaim(pod.Namespace, pod.Name)
		s.clearPodWaitingForConfigRef(pod.Namespace, pod.Name)
		s.clearPodWaitingForDevice(pod.Namespace, pod.Name)
		s.clearPodWaitingForHostPort(pod.Namespace, pod.Name)
	}

	for _, pvc := range s.config.Store.AllPVCs() {
		// PVCs bind immediately at creation; this heals claims created
		// before that existed (empty status) and refreshes claims whose
		// volume name predates namespace scoping.
		dirty := false
		if pvc.Status.Phase != corev1.ClaimBound {
			pvc.Status.Phase = corev1.ClaimBound
			dirty = true
		}
		if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
			class := quadlet.StorageClassStandard
			pvc.Spec.StorageClassName = &class
			dirty = true
		}
		if *pvc.Spec.StorageClassName != quadlet.StorageClassHostPath && pvc.Spec.VolumeName == "" {
			// A claim created before the new naming keeps the volume name in
			// its spec forever. Only an unbound claim chooses a name here,
			// and it adopts an existing legacy .volume file so an upgrade
			// never points an old claim at a new, empty volume.
			legacyFile := filepath.Join(quadletDir, quadlet.LegacyPVCFileBase(pvc.Namespace, pvc.Name))
			_, legacyErr := os.Stat(legacyFile)
			if pvc.UID == "" {
				pvc.UID = uuid.NewUUID()
				dirty = true
			}
			pvc.Spec.VolumeName = names.EffectivePVCVolumeNameWithUID(pvc.Namespace, pvc.Name, string(pvc.UID), "", legacyErr == nil)
			dirty = true
		}
		if dirty {
			if _, err := s.config.Store.UpdatePVC(pvc); err != nil {
				fmt.Printf("reconcile pvc %s/%s: bind: %v\n", pvc.Namespace, pvc.Name, err)
			}
		}
		content, err := quadlet.Volume(pvc)
		if err != nil {
			fmt.Printf("reconcile pvc %s/%s: %v\n", pvc.Namespace, pvc.Name, err)
			continue
		}
		if content == nil {
			// hostpath PVCs don't need a .volume file.
			continue
		}
		// Use the claim's effective file base: a legacy claim keeps its old
		// <ns>-<claim>.volume file, a new claim uses <ns>_<claim>.volume.
		base := quadlet.PVCVolumeFileBase(pvc)
		f := filepath.Join(quadletDir, base+".volume")
		if existing, _ := os.ReadFile(f); string(existing) == string(content) {
			continue
		}
		write(quadletDir, base+".volume", content, base+"-volume.service", false)
	}

	for _, job := range s.config.Store.AllJobs() {
		if podSecurityBlockedMessage(job) != "" {
			continue
		}
		// Existing Job units are re-rendered too, so an upgrade that changes
		// rendering (e.g. the UserNS size) reaches them; only a missing unit
		// is started. A Job that still has no fixed address (an upgrade from
		// an older store, or a full namespace subnet) gets it here.
		if storedJob, ipReady := s.ensureJobPodIP(job); !ipReady {
			continue
		} else if storedJob != nil {
			job = storedJob
		}
		f := filepath.Join(quadletDir, names.Host(names.KindJobFile, job.Namespace, job.Name))
		if claim, message, missingClaim := s.firstMissingClaim(job.Namespace, job.Spec.Template.Spec); missingClaim && missing(f) {
			s.markJobWaitingForClaim(job.Namespace, job.Name, claim, message)
			continue
		}
		if device, insufficient := s.firstInsufficientDevice(&job.Spec.Template.Spec, job.Namespace, ""); insufficient && missing(f) {
			s.markJobWaitingForDevice(job.Namespace, job.Name, device)
			continue
		}
		jobUnit := ""
		// A completed Job gets the regenerated file for the record, but must
		// never run a second time. jobFinished covers both the counts the
		// sync loop stores and the Complete/Failed conditions CronJob runs
		// carry.
		if missing(f) && !jobFinished(job) {
			jobUnit = names.Host(names.KindJobService, job.Namespace, job.Name)
		}
		resolved, envFile, secretArgs, err := s.resolvedJobEnv(job)
		if err != nil {
			fmt.Printf("reconcile job %s/%s: %v\n", job.Namespace, job.Name, err)
			continue
		}
		files, err := quadlet.JobUnitsWithDevices(resolved.Name, resolved, s.config.ConfigDir, s.podPVCMap(resolved.Namespace, resolved.Spec.Template.Spec), envFile, s.config.Devices, s.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec.Template.Spec, secretArgs))
		if err != nil {
			fmt.Printf("reconcile job %s/%s: %v\n", job.Namespace, job.Name, err)
			continue
		}
		for filename, content := range files {
			unit := ""
			if jobUnit != "" && filename == names.Host(names.KindJobFile, job.Namespace, job.Name) {
				unit = jobUnit
			}
			write(quadletDir, filename, content, unit, false)
		}
		if s.removeStaleJobUnits(quadletDir, job.Namespace, job.Name, filenameSet(files)) {
			needReload = true
		}
		s.clearJobWaitingForClaim(job.Namespace, job.Name)
		s.clearJobWaitingForDevice(job.Namespace, job.Name)
	}

	timerDir := s.config.SystemdDir
	if timerDir == "" {
		timerDir = quadletDir
	}
	for _, cj := range s.config.Store.AllCronJobs() {
		if podSecurityBlockedMessage(cj) != "" {
			continue
		}
		cf := filepath.Join(quadletDir, names.Host(names.KindCronJobFile, cj.Namespace, cj.Name))
		tf := filepath.Join(timerDir, names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name))
		if claim, _, missingClaim := s.firstMissingClaim(cj.Namespace, cj.Spec.JobTemplate.Spec.Template.Spec); missingClaim && missing(cf) {
			s.markCronJobWaitingForClaim(cj.Namespace, cj.Name, claim)
			continue
		}
		if device, insufficient := s.firstInsufficientDevice(&cj.Spec.JobTemplate.Spec.Template.Spec, cj.Namespace, ""); insufficient && missing(cf) {
			s.markCronJobWaitingForDevice(cj.Namespace, cj.Name, device)
			continue
		}
		// Like pods, existing CronJob units are re-rendered so a q8s upgrade
		// reaches them; the next run uses the new unit, nothing is restarted.
		// The timer is started only when one of its files was missing.
		regen := missing(cf) || missing(tf)
		{
			resolved, envFile, secretArgs, err := s.resolvedCronJobEnv(cj)
			if err != nil {
				fmt.Printf("reconcile cronjob %s/%s container: %v\n", cj.Namespace, cj.Name, err)
				continue
			}
			files, err := quadlet.CronJobUnitsWithDevices(resolved.Name, resolved, s.config.ConfigDir, s.podPVCMap(resolved.Namespace, resolved.Spec.JobTemplate.Spec.Template.Spec), envFile, s.config.Devices, s.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec.JobTemplate.Spec.Template.Spec, secretArgs))
			if err != nil {
				fmt.Printf("reconcile cronjob %s/%s container: %v\n", cj.Namespace, cj.Name, err)
				continue
			}
			for filename, content := range files {
				write(quadletDir, filename, content, "", false)
			}
			if s.removeStaleCronJobUnits(quadletDir, cj.Namespace, cj.Name, filenameSet(files)) {
				needReload = true
			}
		}
		{
			content, err := quadlet.CronTimer(cj.Name, cj)
			if err != nil {
				fmt.Printf("reconcile cronjob %s/%s timer: %v\n", cj.Namespace, cj.Name, err)
				continue
			}
			write(timerDir, names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name), content, "", false)
		}
		if regen && !cronJobSuspended(cj) {
			startUnits = append(startUnits, names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name))
		}
		cronJobsToEnsure = append(cronJobsToEnsure, cj)
		s.clearCronJobWaitingForClaim(cj.Namespace, cj.Name)
		s.clearCronJobWaitingForDevice(cj.Namespace, cj.Name)
	}

	if !s.hasSystemd() {
		return
	}
	// A re-rendered unit that systemd does not know is started after the
	// reload, not left alone like a stopped one: its file existed but no
	// service was ever generated from it (a quadlet generator that refused
	// the old render, for example), so the pod never ran. Asked before the
	// reload, because afterwards the unit is loaded and looks merely stopped.
	if mgr := s.config.Manager; mgr != nil && needReload {
		for _, check := range startIfUnknown {
			if state, err := mgr.UnitState(check.probe); err == nil && (state == nil || state.Load == "not-found") {
				fmt.Printf("reconcile: starting %s (no service was generated from its old files)\n", strings.Join(check.units, " "))
				startUnits = append(startUnits, check.units...)
			}
		}
	}
	if needReload {
		if err := s.daemonReload(); err != nil {
			fmt.Printf("reconcile: daemon-reload failed: %v\n", err)
			return
		}
	}
	// Sockets first: a socket-activated service only receives LISTEN_FDS
	// when the .socket unit is already active at start time.
	s.startSocketUnits(socketUnitsToStart)
	for _, unit := range startUnits {
		s.startUnit(unit)
	}
	// Timers written by older q8s versions were started but never enabled,
	// so they did not come back after a reboot. Enable every non-suspended
	// CronJob's timer and start it (a no-op when already active; Persistent=
	// catches up a run missed while it was down); stop and disable suspended
	// ones.
	for _, cj := range cronJobsToEnsure {
		s.setCronTimerEnabled(cj)
		if cronJobSuspended(cj) {
			continue
		}
		s.startUnit(names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name))
	}
	// A unit whose file changed non-metadata is restarted when it is active,
	// so a q8s upgrade reaches the running container. The state comes from the
	// same injected/Manager lookup the rest of the server uses, so a test can
	// fake an active unit without a D-Bus connection.
	for _, unit := range restartIfActive {
		state, err := s.unitState(unit)
		if err != nil || state == nil || state.Active != "active" {
			continue
		}
		fmt.Printf("reconcile: restarting %s (unit re-rendered)\n", unit)
		s.restartReconciledUnit(unit)
	}

}

// --- Quadlet integration ---

// workloadMount returns the ServiceAccount workload mount settings for a pod
// spec. An empty Config.WorkloadDir or a pod that did not opt in disables it.
func (s *Server) workloadMount(ns string, spec *corev1.PodSpec) quadlet.WorkloadMount {
	w := quadlet.WorkloadMountFor(spec, s.config.WorkloadDir, s.config.WorkloadBinDir)
	w.Namespace = ns
	w.HostAliases = s.hostAliasesFor(ns, spec)
	if w.Enabled && w.Dir != "" {
		s.ensureWorkloadKubeconfig(ns)
	}
	return w
}

// workloadMountWithSecretArgs adds the command/args render metadata produced
// by env resolution to the workload mount passed to the quadlet generator.
func (s *Server) workloadMountWithSecretArgs(ns string, spec *corev1.PodSpec, secretArgs *quadlet.SecretArgsRender) quadlet.WorkloadMount {
	w := s.workloadMount(ns, spec)
	w.SecretArgs = secretArgs
	return w
}

// ensureWorkloadKubeconfig writes <WorkloadDir>/ns/<ns>/kubeconfig, the
// kubeconfig the pods of one namespace use. It differs from the host-wide one
// only by the context namespace, which is what lets `kubectl get pods` in a
// pod default to the pod's own namespace (in Kubernetes the namespace comes
// from the service account mount). Written only when the content changes.
func (s *Server) ensureWorkloadKubeconfig(ns string) {
	if s.config.WorkloadKubeconfig == nil || ns == "" {
		return
	}
	data, err := s.config.WorkloadKubeconfig(ns)
	if err != nil {
		fmt.Printf("workload kubeconfig for %s: %v\n", ns, err)
		return
	}
	dir := filepath.Join(s.config.WorkloadDir, "ns", ns)
	path := filepath.Join(dir, "kubeconfig")
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		fmt.Printf("workload kubeconfig for %s: %v\n", ns, err)
		return
	}
	if err := fsutil.WriteFileAtomic(path, data, 0644); err != nil {
		fmt.Printf("workload kubeconfig for %s: %v\n", ns, err)
	}
}

// podPVCMap builds a map from PVC claim name to PVC object for all PVC
// volumes referenced in the given pod spec. This lets the quadlet generator
// inspect storageClassName and annotations when emitting volume directives.
func (s *Server) podPVCMap(ns string, spec corev1.PodSpec) map[string]*corev1.PersistentVolumeClaim {
	var m map[string]*corev1.PersistentVolumeClaim
	for _, vol := range spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}
		pvc, err := s.config.Store.GetPVC(ns, vol.PersistentVolumeClaim.ClaimName)
		if err != nil {
			continue
		}
		if m == nil {
			m = make(map[string]*corev1.PersistentVolumeClaim)
		}
		m[pvc.Name] = pvc
	}
	return m
}

// podMaterializeFailed records a Warning event on a pod whose quadlet could
// not be generated/written/deployed, so `kubectl describe pod` shows why the
// running container doesn't match the stored spec — instead of the failure
// living only in the server log.
func (s *Server) podMaterializeFailed(pod *corev1.Pod, stage string, err error) {
	fmt.Printf("pod quadlet %s/%s: %s: %v\n", pod.Namespace, pod.Name, stage, err)
	s.config.Store.RecordEvent("Pod", pod.Namespace, pod.Name, pod.UID,
		corev1.EventTypeWarning, "MaterializationFailed", stage+": "+err.Error())
}

func (s *Server) generatePodQuadlet(pod *corev1.Pod) bool {
	return s.deployPodQuadlet(pod, false)
}

// applyNodePorts returns a copy of pod with any NodePort-Service-driven host
// ports bound on 0.0.0.0 (empty HostIP). If no NodePort targets this pod the
// original is returned unchanged. Done at generation time (not stored on the
// pod) so the binding always reflects current Services and never fights the
// hostPort conflict checks on the stored spec.
func (s *Server) applyNodePorts(pod *corev1.Pod) *corev1.Pod {
	bindings := s.nodePortHostPorts(pod)
	if len(bindings) == 0 || len(pod.Spec.Containers) == 0 {
		return pod
	}
	cp := pod.DeepCopy()
	for ci := range cp.Spec.Containers {
		for i := range cp.Spec.Containers[ci].Ports {
			p := &cp.Spec.Containers[ci].Ports[i]
			if np, ok := bindings[p.ContainerPort]; ok {
				p.HostPort = np
				p.HostIP = "" // all interfaces - real LAN listener
			}
		}
	}
	return cp
}

func (s *Server) redeployPodQuadlet(pod *corev1.Pod) bool {
	return s.deployPodQuadlet(pod, true)
}

// deployPodQuadlet is the single render path for a standalone Pod. A pod whose
// claim is not in the store is recorded as waiting and nothing is written:
// rendering it would emit a Volume= line naming a .volume unit that does not
// exist, and systemd would then refuse the service. The first missing claim
// also becomes the PodScheduled=False marker the sync loop retries.
func (s *Server) deployPodQuadlet(pod *corev1.Pod, restart bool) bool {
	if s.config.QuadletDir == "" {
		return false
	}
	if current, ready := s.ensurePodIP(pod.Namespace, pod.Name); !ready {
		return false
	} else if current != nil {
		pod = current
	}
	if claim, message, missing := s.firstMissingClaim(pod.Namespace, pod.Spec); missing {
		s.markPodWaitingForClaim(pod.Namespace, pod.Name, claim, message)
		return false
	}
	if reason, message, missing := s.firstMissingConfigRef(pod.Namespace, &pod.Spec); missing {
		s.markPodWaitingForConfigRef(pod.Namespace, pod.Name, reason, message)
		return false
	}
	if device, insufficient := s.firstInsufficientDeviceForPod(pod); insufficient {
		s.markPodWaitingForDevice(pod.Namespace, pod.Name, device)
		return false
	}
	if s.firstHostPortConflict(&pod.Spec, pod.Namespace, pod.Name) {
		s.markPodWaitingForHostPort(pod.Namespace, pod.Name)
		return false
	}
	pod = s.applyNodePorts(pod)
	resolved, envFile, secretArgs, err := s.resolveEnvFrom(pod)
	if err != nil {
		s.podMaterializeFailed(pod, "resolving env references", err)
		return false
	}
	files, err := podQuadletFiles(pod.Name, resolved, s.config.ConfigDir, s.matchingServiceAliases(pod.Namespace, resolved.Labels), s.podPVCMap(pod.Namespace, pod.Spec), envFile, s.networkAttachments(resolved), s.config.Devices, s.workloadMountWithSecretArgs(pod.Namespace, &resolved.Spec, secretArgs))
	if err != nil {
		s.podMaterializeFailed(pod, "generating quadlet", err)
		return false
	}
	target := s.podImagePullTarget(pod.Namespace, pod.Name)
	refs := containerImageRefsForDeploy(files, s.config.QuadletDir, restart)
	if !s.gateImagePull(target.key, target, refs, func() {
		s.reinvokePodDeploy(pod.Namespace, pod.Name, target.uid, restart)
	}) {
		return true
	}
	socketChanged := s.deployPodSockets(resolved, pod.Name)
	s.deployPodFiles(s.config.QuadletDir, pod.Namespace, pod.Name, files, podUnitNames(pod.Namespace, pod.Name, &pod.Spec), restart, restart && socketChanged)
	s.clearPodWaitingForClaim(pod.Namespace, pod.Name)
	s.clearPodWaitingForConfigRef(pod.Namespace, pod.Name)
	s.clearPodWaitingForDevice(pod.Namespace, pod.Name)
	s.clearPodWaitingForHostPort(pod.Namespace, pod.Name)
	return true
}

// reinvokePodDeploy runs the Pod deploy again from the stored object after a
// pre-pull finishes. It takes the same locks as the Pod write handlers, and
// does nothing if the pod was deleted or replaced in the meantime.
func (s *Server) reinvokePodDeploy(ns, name string, uid types.UID, restart bool) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlock := s.lockObject("Pod", ns, name)
	defer unlock()
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return
	}
	if uid != "" && pod.UID != uid {
		return
	}
	if restart {
		s.redeployPodQuadlet(pod)
		return
	}
	s.generatePodQuadlet(pod)
}

func (s *Server) stopPodUnit(pod *corev1.Pod) {
	s.stopPodByName(pod.Namespace, pod.Name, &pod.Spec)
}

// stopPodByName stops a pod object's systemd units and force-removes its
// containers. A Podman pod is torn down as a unit (podman pod rm -f), while
// a single-container pod keeps the historical rm of its one container.
func (s *Server) stopPodByName(ns, name string, spec *corev1.PodSpec) {
	// Debug containers are not part of any systemd unit or quadlet file, so
	// stopping the pod has to remove them explicitly. The stored instance pod
	// is checked because a Deployment template spec never carries them.
	hasEphemeral := spec != nil && len(spec.EphemeralContainers) > 0
	if pod, err := s.config.Store.GetPod(ns, name); err == nil {
		hasEphemeral = len(pod.Spec.EphemeralContainers) > 0
	}
	if hasEphemeral {
		s.removeEphemeralContainers(ns, name)
	}
	if !quadlet.IsPodShape(spec) {
		s.stopAndRemoveUnit(names.Host(names.KindPodService, ns, name), names.Host(names.KindPod, ns, name))
		return
	}
	for _, c := range quadlet.AllContainers(spec) {
		s.stopUnit(names.Host(names.KindPodContainerService, ns, name, c.Name))
	}
	for _, c := range quadlet.AllContainers(spec) {
		s.waitForPreStopUnit(names.Host(names.KindPodContainerService, ns, name, c.Name))
	}
	s.stopAndRemovePod(ns, name)
}

// stopAndRemoveUnit stops a unit and force-removes its container.
// StopUnit only queues an async job — it returns long before a container
// that ignores SIGTERM actually dies. Without a synchronous, guaranteed
// removal here, the container stays visible in `podman ps -a` (with its
// q8s labels intact) after the store entry is deleted, and the next
// reconcilePodmanPods tick re-imports it. For a standalone pod that means a
// zombie pod that never gets pruned; for a deployment instance it is worse:
// reconcile resurrects the deleted Deployment from a stub spec, and scaled-
// down instances linger as stopped containers forever.
func (s *Server) stopAndRemoveUnit(unit, containerName string) {
	s.stopUnit(unit)
	s.waitForPreStopUnit(unit)
	// Bounded: this runs inside HTTP DELETE handlers, and podman rm -f on a
	// wedged container must not hold the request (and the goroutine) forever.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	podmanCommand(ctx, "rm", "-f", containerName)
}

// stopAndRemovePod stops the .pod service and force-removes the Podman pod.
// Quadlet's ExecStopPost `podman pod rm` only runs while the unit is still
// loaded; the delete paths remove the .pod file and reload the daemon right
// afterwards, so the pod has to be removed synchronously here. --ignore keeps
// the call idempotent for paths that stop the same pod twice.
func (s *Server) stopAndRemovePod(ns, name string) {
	s.stopAndRemoveNamedPod(names.Host(names.KindPodUnit, ns, name), names.Host(names.KindPod, ns, name))
}

// stopAndRemoveNamedPod stops one pod service and force-removes its Podman
// pod. The name pair is passed separately because a Job or CronJob pod uses
// its own generated kinds, not the Pod kinds.
func (s *Server) stopAndRemoveNamedPod(unit, podName string) {
	s.stopUnit(unit)
	// Same bounded context as stopAndRemoveUnit: this runs in delete and
	// scale-down handlers and must not hang on a wedged pod.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	podmanCommand(ctx, "pod", "rm", "-f", "--ignore", podName)
}

// removeEmptyDirVolumes removes the Podman volumes backing a workload's
// emptyDir data. Every name must come from quadlet.EmptyDirVolumeName (or
// the equivalent set helper), so this can never touch a PVC volume or a
// volume q8s did not create. Callers run it only after the units are stopped
// and the containers removed: an in-use volume cannot be removed. A failure
// is logged and otherwise ignored, because the object is already gone and
// `q8s doctor` reports the leftover.
func (s *Server) removeEmptyDirVolumes(names []string) {
	for _, name := range names {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := podmanCommand(ctx, "volume", "rm", "--force", name)
		cancel()
		if err != nil {
			fmt.Printf("remove emptyDir volume %s: %v\n", name, err)
		}
	}
}

// removeNamespaceEmptyDirVolumes removes every Podman volume whose name
// starts with q8s_<ns>_. That is the namespace's emptyDir name space (PVC
// volumes use <ns>_<claim> or a legacy <ns>-<claim> and keep their data).
// The listing is filtered in
// Go rather than with a podman filter so the exact prefix is checked here.
func (s *Server) removeNamespaceEmptyDirVolumes(ns string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	out, err := podmanCommand(ctx, "volume", "ls", "--format", "{{.Name}}")
	cancel()
	if err != nil {
		fmt.Printf("list volumes for namespace %s: %v\n", ns, err)
		return
	}
	prefix := fmt.Sprintf("q8s_%s_", ns)
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || !strings.HasPrefix(name, prefix) {
			continue
		}
		names = append(names, name)
	}
	s.removeEmptyDirVolumes(names)
}

// podSharesWorkloadEmptyDir reports whether a pod is a Job or CronJob run
// whose emptyDir volumes are shared with the other runs of that workload, so
// deleting one run must keep them. A Deployment replica has its own volume
// (see EmptyDirVolumeNamesForDeploymentReplica), so its delete removes it.
func podSharesWorkloadEmptyDir(pod *corev1.Pod) bool {
	for _, or := range pod.OwnerReferences {
		switch or.Kind {
		case "Job", "CronJob":
			return true
		}
	}
	return false
}

// stopUnit stops one systemd unit through the test hook or config.Manager.
func (s *Server) stopUnit(name string) {
	if s.stopUnitHook != nil {
		s.stopUnitHook(name)
		return
	}
	if mgr := s.config.Manager; mgr != nil {
		mgr.StopUnit(name)
	}
}

// startUnit starts one systemd unit through config.Manager. startUnitHook,
// when set, only observes the start; it never replaces the systemd call, so a
// test cannot change which call production makes.
func (s *Server) startUnit(name string) {
	if s.startUnitHook != nil {
		s.startUnitHook(name)
	}
	mgr := s.config.Manager
	if mgr == nil {
		return
	}
	if err := mgr.StartUnit(name); err != nil {
		fmt.Printf("start %s: %v\n", name, err)
	}
}

// hasSystemd reports whether any systemd side effect is available. Tests
// replace the manager with hooks, so a nil Manager alone does not mean the
// reconcile pass has nothing to do.
func (s *Server) hasSystemd() bool {
	return s.config.Manager != nil || s.startUnitHook != nil || s.stopUnitHook != nil ||
		s.daemonReloadHook != nil || s.enableUnitHook != nil || s.disableUnitHook != nil
}

func (s *Server) daemonReload() error {
	if s.daemonReloadHook != nil {
		return s.daemonReloadHook()
	}
	if mgr := s.config.Manager; mgr != nil {
		return mgr.DaemonReload()
	}
	return nil
}

// restartReconciledUnit restarts one unit that startup reconciliation found
// active after re-rendering its file. restartUnitHook only observes; a server
// without a Manager (tests, or no systemd) has nothing else to call.
func (s *Server) restartReconciledUnit(unit string) {
	if s.restartUnitHook != nil {
		s.restartUnitHook(unit)
	}
	if mgr := s.config.Manager; mgr != nil {
		if err := mgr.RestartUnit(unit); err != nil {
			fmt.Printf("reconcile: restart %s: %v\n", unit, err)
		}
	}
}

func (s *Server) enableUnit(name string) error {
	if s.enableUnitHook != nil {
		if err := s.enableUnitHook(name); err != nil {
			return err
		}
	}
	if mgr := s.config.Manager; mgr != nil {
		return mgr.EnableUnit(name)
	}
	return nil
}

func (s *Server) disableUnit(name string) error {
	if s.disableUnitHook != nil {
		if err := s.disableUnitHook(name); err != nil {
			return err
		}
	}
	if mgr := s.config.Manager; mgr != nil {
		return mgr.DisableUnit(name)
	}
	return nil
}

func (s *Server) removePodQuadlet(pod *corev1.Pod) {
	s.removeEnvFile(pod.Namespace, pod.Name)
	s.removeProjectedVolumes(pod.Namespace, pod.Name)
	if s.config.QuadletDir == "" {
		return
	}
	s.reloadAfterRemove(podQuadletPaths(s.config.QuadletDir, pod.Namespace, pod.Name, &pod.Spec)...)
}

func (s *Server) generatePVCVolume(pvc *corev1.PersistentVolumeClaim) {
	if s.config.QuadletDir == "" {
		return
	}
	content, err := quadlet.Volume(pvc)
	if err != nil {
		fmt.Printf("pvc volume %s: %v\n", pvc.Name, err)
		s.recordPVCEvent(pvc, corev1.EventTypeWarning, "ProvisioningFailed", "generating quadlet volume: "+err.Error())
		return
	}
	if content == nil {
		// hostpath PVCs don't need a .volume file.
		return
	}
	filename := quadlet.PVCVolumeFileBase(pvc) + ".volume"
	unitName := pvcVolumeUnitName(pvc)
	if err := writeQuadletFile(s.config.QuadletDir, filename, content); err != nil {
		fmt.Printf("write pvc volume: %v\n", err)
		s.recordPVCEvent(pvc, corev1.EventTypeWarning, "ProvisioningFailed", "writing quadlet volume: "+err.Error())
		return
	}
	// Immediate provisioning: start the quadlet volume unit so the named
	// podman volume exists right away, not only once a pod happens to mount
	// it. Pods starting later just re-run the idempotent volume create.
	mgr := s.config.Manager
	if mgr == nil {
		return
	}
	if err := mgr.DaemonReload(); err != nil {
		fmt.Printf("daemon-reload: %v\n", err)
		s.recordPVCEvent(pvc, corev1.EventTypeWarning, "ProvisioningFailed", "daemon-reload: "+err.Error())
		return
	}
	// Restart, not start: if the claim name was used before and its volume
	// was removed out-of-band (a Retain-policy volume deleted by hand), the
	// unit may still sit in active/exited state and a plain start would
	// no-op, leaving no volume. The unit is oneshot + idempotent, so
	// re-running it is always safe.
	if err := mgr.RestartUnit(unitName); err != nil {
		fmt.Printf("restart %s: %v\n", unitName, err)
		s.recordPVCEvent(pvc, corev1.EventTypeWarning, "ProvisioningFailed", "starting volume unit: "+err.Error())
	}
}

// recordPVCEvent records a lifecycle event for a PVC.
func (s *Server) recordPVCEvent(pvc *corev1.PersistentVolumeClaim, eventType, reason, message string) {
	s.config.Store.RecordEvent("PersistentVolumeClaim", pvc.Namespace, pvc.Name, pvc.UID, eventType, reason, message)
}

// removePVCVolume removes the .volume quadlet of a deleted PVC and stops its
// generated oneshot unit first, the same way removeNamespaceNetwork does, so
// systemd does not keep the unit loaded as "not-found active exited".
//
// The named podman volume is deliberately kept: quadlet.Volume renders a bare
// [Volume] section with no ExecStop, so stopping the unit never removes the
// volume or its data. `q8s doctor` reports a leftover volume as "data of
// deleted PVC" with the command to remove it.
//
// A container unit using Volume=<ns>_<pvc>.volume (or the legacy
// <ns>-<pvc>.volume) gets Requires= and After= on
// this volume unit (generated by quadlet), so stopping it would stop every
// running container that uses the claim. removePVCVolume is the real delete
// path: the claim is unused, the finish pass found no user, or an update
// removed the protection finalizer. The claim-user check keeps the unit
// running in that last case; the file removal and daemon-reload still happen,
// so a later restart fails visibly instead of silently mounting a claim that
// is gone.
func (s *Server) removePVCVolume(pvc *corev1.PersistentVolumeClaim) {
	if s.config.QuadletDir == "" {
		return
	}
	// hostpath claims have no .volume file and no volume unit, so there is
	// no unit to stop and no user check to make. Removing the path is
	// harmless and clears a stale file if the claim changed storage class.
	if pvcStorageClass(pvc) == quadlet.StorageClassHostPath {
		s.removePVCVolumeFile(pvc)
		return
	}
	if kind, name, used := s.pvcClaimUser(pvc.Namespace, pvc.Name); used {
		fmt.Printf("leave %s running: %s/%s uses claim %s\n",
			pvcVolumeUnitName(pvc), kind, name, pvc.Name)
		s.rememberOrphanedPVCUnit(pvc.Namespace, pvc.Name, pvcVolumeUnitName(pvc))
	} else {
		s.stopPVCVolumeUnit(pvc)
	}
	s.removePVCVolumeFile(pvc)
}

// removePVCVolumeAfterWorkloads is removePVCVolume for namespace delete. Every
// workload of the namespace has already been stopped by
// cleanupNamespaceResources, so the volume unit can be stopped without the
// claim-user check: no container of this namespace is left to take down.
func (s *Server) removePVCVolumeAfterWorkloads(pvc *corev1.PersistentVolumeClaim) {
	if s.config.QuadletDir == "" {
		return
	}
	s.stopPVCVolumeUnit(pvc)
	s.removePVCVolumeFile(pvc)
}

// stopOrphanedPVCVolumeUnits stops the volume unit of every claim one of the
// stopped workloads mounts that is no longer in the store and has no user
// left. When an update removes the protection finalizer from a Terminating
// claim that a pod still uses, removePVCVolume keeps the volume unit running
// because the pod's container unit Requires= it. Deleting that pod leaves the
// claim gone from the store, so neither FinishTerminatingPVCs nor namespace
// cleanup can find it again, and the unit would stay loaded as "not-found
// active exited". Call this after the workload's units are stopped and its
// store object is gone, so pvcClaimUser sees only the remaining users.
// A claim deleted from the store no longer carries its storage class, so a
// hostpath claim is indistinguishable here: stopping a unit that was never
// generated is harmless.
func (s *Server) stopOrphanedPVCVolumeUnits(ns string, specs ...corev1.PodSpec) {
	seen := make(map[string]bool)
	for _, spec := range specs {
		for _, vol := range spec.Volumes {
			if vol.PersistentVolumeClaim == nil {
				continue
			}
			claim := vol.PersistentVolumeClaim.ClaimName
			if claim == "" || seen[claim] {
				continue
			}
			seen[claim] = true
			if _, err := s.config.Store.GetPVC(ns, claim); err == nil {
				continue
			}
			if _, _, used := s.pvcClaimUser(ns, claim); used {
				continue
			}
			// The claim is gone, so its effective name is unknown. A unit
			// this process left running on a force delete is recorded; for a
			// claim deleted before a restart, fall back to the legacy and
			// plain new-format unit names. A missing unit is harmless.
			units := s.takeOrphanedPVCUnits(ns, claim)
			if len(units) == 0 {
				units = []string{
					names.LegacyHost(names.KindPVCVolume, ns, claim) + "-volume.service",
					names.Host(names.KindPVCVolume, ns, claim) + "-volume.service",
				}
			}
			for _, unit := range units {
				s.stopUnit(unit)
			}
		}
	}
}

// pvcVolumeUnitName is the systemd unit quadlet generates from a claim's
// .volume file. The file base is the claim's effective name, so a legacy
// claim stops its old <ns>-<claim>-volume.service.
func pvcVolumeUnitName(pvc *corev1.PersistentVolumeClaim) string {
	return quadlet.PVCVolumeFileBase(pvc) + "-volume.service"
}

func (s *Server) stopPVCVolumeUnit(pvc *corev1.PersistentVolumeClaim) {
	// hostpath claims have no .volume file and no volume unit; there is
	// nothing to stop.
	if pvcStorageClass(pvc) == quadlet.StorageClassHostPath {
		return
	}
	s.stopUnit(pvcVolumeUnitName(pvc))
}

func (s *Server) removePVCVolumeFile(pvc *corev1.PersistentVolumeClaim) {
	s.reloadAfterRemove(filepath.Join(s.config.QuadletDir, quadlet.PVCVolumeFileBase(pvc)+".volume"))
}

// pvcClaimUser returns the first stored workload in ns that keeps a claim in
// use. Users are computed from the in-memory store on every call, never
// stored: a Deployment or CronJob template is not a user, only the Pods it
// creates are, matching Kubernetes where only pods block PVC deletion. A Pod
// that is finished or is itself waiting for this claim does not block, and a
// Job blocks only until it has completed or failed.
func (s *Server) pvcClaimUser(ns, claim string) (kind, name string, ok bool) {
	for _, pod := range s.config.Store.Pods(ns) {
		if !podSpecUsesClaim(pod.Spec, claim) {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if waiting, ok := pvcWaitClaimFromPod(pod); ok && waiting == claim {
			continue
		}
		return "Pod", pod.Name, true
	}
	for _, job := range s.config.Store.Jobs(ns) {
		if !podSpecUsesClaim(job.Spec.Template.Spec, claim) {
			continue
		}
		if jobFinished(job) {
			continue
		}
		if waiting, ok := pvcWaitClaimFromJob(job); ok && waiting == claim {
			continue
		}
		return "Job", job.Name, true
	}
	return "", "", false
}

// jobFinished reports whether job reached a terminal state. q8s has no Job
// controller: the sync loop stores the unit result as Succeeded/Failed counts,
// while CronJob run objects also carry the usual Complete/Failed condition.
// Both forms must count, or a finished job would keep a claim forever.
func jobFinished(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed {
			return true
		}
	}
	return job.Status.Succeeded > 0 || job.Status.Failed > 0
}

func podSpecUsesClaim(spec corev1.PodSpec, claim string) bool {
	for _, vol := range spec.Volumes {
		if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName == claim {
			return true
		}
	}
	return false
}

func (s *Server) generateJobQuadlet(job *batchv1.Job) bool {
	if s.config.QuadletDir == "" {
		return false
	}
	if podSecurityBlockedMessage(job) != "" {
		return false
	}
	if current, ipReady := s.ensureJobPodIP(job); !ipReady {
		return false
	} else if current != nil {
		job = current
	}
	if claim, message, missing := s.firstMissingClaim(job.Namespace, job.Spec.Template.Spec); missing {
		s.markJobWaitingForClaim(job.Namespace, job.Name, claim, message)
		return false
	}
	if reason, message, missing := s.firstMissingConfigRef(job.Namespace, &job.Spec.Template.Spec); missing {
		s.markJobWaitingForConfigRef(job.Namespace, job.Name, reason, message)
		return false
	}
	if device, insufficient := s.firstInsufficientDevice(&job.Spec.Template.Spec, job.Namespace, ""); insufficient {
		s.markJobWaitingForDevice(job.Namespace, job.Name, device)
		return false
	}
	resolved, envFile, secretArgs, err := s.resolvedJobEnv(job)
	if err != nil {
		fmt.Printf("job quadlet %s: %v\n", job.Name, err)
		return false
	}
	files, err := quadlet.JobUnitsWithDevices(resolved.Name, resolved, s.config.ConfigDir, s.podPVCMap(resolved.Namespace, resolved.Spec.Template.Spec), envFile, s.config.Devices, s.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec.Template.Spec, secretArgs))
	if err != nil {
		fmt.Printf("job quadlet %s: %v\n", job.Name, err)
		return false
	}
	target := s.jobImagePullTarget(job)
	if !s.gateImagePull(target.key, target, parseContainerImages(files), func() {
		s.reinvokeJobDeploy(job.Namespace, job.Name, target.uid)
	}) {
		return true
	}
	s.deployJobFiles(job, files, []string{names.Host(names.KindJobService, job.Namespace, job.Name)})
	s.clearJobWaitingForClaim(job.Namespace, job.Name)
	s.clearJobWaitingForConfigRef(job.Namespace, job.Name)
	s.clearJobWaitingForDevice(job.Namespace, job.Name)
	return true
}

// reinvokeJobDeploy runs the Job deploy again from the stored object after a
// pre-pull finishes.
func (s *Server) reinvokeJobDeploy(ns, name string, uid types.UID) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlock := s.lockObject("Job", ns, name)
	defer unlock()
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil {
		return
	}
	if uid != "" && job.UID != uid {
		return
	}
	s.generateJobQuadlet(job)
}

// deployJobFiles writes every file of a Job and removes stale Job pod units.
// Only the app service is started: quadlet's Pod= dependency brings up the pod
// and its members, and the run history and timer know only that one unit.
func (s *Server) deployJobFiles(job *batchv1.Job, files map[string][]byte, units []string) {
	changed, err := writeQuadletFilesTracked(s.config.QuadletDir, files)
	if err != nil {
		fmt.Printf("%v\n", err)
		return
	}
	removed := s.removeStaleJobUnits(s.config.QuadletDir, job.Namespace, job.Name, filenameSet(files))
	s.reloadAndRun(units, false, removed, false, changed)
}

func (s *Server) stopJobUnit(job *batchv1.Job) {
	spec := &job.Spec.Template.Spec
	if !quadlet.IsPodShape(spec) {
		if mgr := s.config.Manager; mgr != nil {
			mgr.StopUnit(names.Host(names.KindJobService, job.Namespace, job.Name))
		}
		return
	}
	// Stop the app unit first: its ExecStopPost stops the pod, which is the
	// only way to end a native sidecar. Then stop every init unit and remove
	// the pod explicitly, because the quadlet files are about to disappear.
	s.stopUnit(names.Host(names.KindJobService, job.Namespace, job.Name))
	for _, c := range spec.InitContainers {
		s.stopUnit(names.Host(names.KindJobPodContainerService, job.Namespace, job.Name, c.Name))
	}
	s.stopAndRemoveNamedPod(names.Host(names.KindJobPodUnit, job.Namespace, job.Name), names.Host(names.KindJobPod, job.Namespace, job.Name))
}

// stopCronJobUnit is stopJobUnit for a CronJob's pod template.
func (s *Server) stopCronJobUnit(cj *batchv1.CronJob) {
	spec := &cj.Spec.JobTemplate.Spec.Template.Spec
	if !quadlet.IsPodShape(spec) {
		return
	}
	s.stopUnit(names.Host(names.KindCronJobService, cj.Namespace, cj.Name))
	for _, c := range spec.InitContainers {
		s.stopUnit(names.Host(names.KindCronJobPodContainerService, cj.Namespace, cj.Name, c.Name))
	}
	s.stopAndRemoveNamedPod(names.Host(names.KindCronJobPodUnit, cj.Namespace, cj.Name), names.Host(names.KindCronJobPod, cj.Namespace, cj.Name))
}

func (s *Server) removeJobQuadlet(job *batchv1.Job) {
	s.removeEnvFile(job.Namespace, quadlet.JobEnvBaseName(job.Name))
	s.removeProjectedVolumes(job.Namespace, quadlet.JobEnvBaseName(job.Name))
	if s.config.QuadletDir == "" {
		return
	}
	paths := []string{filepath.Join(s.config.QuadletDir, names.Host(names.KindJobFile, job.Namespace, job.Name))}
	if quadlet.IsPodShape(&job.Spec.Template.Spec) {
		paths = append(paths, filepath.Join(s.config.QuadletDir, names.Host(names.KindJobPodFile, job.Namespace, job.Name)))
		for _, c := range job.Spec.Template.Spec.InitContainers {
			paths = append(paths, filepath.Join(s.config.QuadletDir, names.Host(names.KindJobPodContainerFile, job.Namespace, job.Name, c.Name)))
		}
	}
	s.reloadAfterRemove(paths...)
}

func (s *Server) generateCronJobQuadlets(cj *batchv1.CronJob) {
	s.deployCronJobQuadlets(cj, true)
}

// renderCronJobQuadlets writes a CronJob's container and timer without
// starting the timer. The wait path uses it so a CronJob that was held back by
// a missing claim is ready for its schedule, never fired immediately.
func (s *Server) renderCronJobQuadlets(cj *batchv1.CronJob) bool {
	return s.deployCronJobQuadlets(cj, false)
}

func (s *Server) deployCronJobQuadlets(cj *batchv1.CronJob, start bool) bool {
	quadletDir := s.config.QuadletDir
	if quadletDir == "" {
		return false
	}
	if podSecurityBlockedMessage(cj) != "" {
		return false
	}
	if claim, _, missing := s.firstMissingClaim(cj.Namespace, cj.Spec.JobTemplate.Spec.Template.Spec); missing {
		s.markCronJobWaitingForClaim(cj.Namespace, cj.Name, claim)
		return false
	}
	if device, insufficient := s.firstInsufficientDevice(&cj.Spec.JobTemplate.Spec.Template.Spec, cj.Namespace, ""); insufficient {
		s.markCronJobWaitingForDevice(cj.Namespace, cj.Name, device)
		return false
	}
	timerDir := s.config.SystemdDir
	if timerDir == "" {
		timerDir = quadletDir
	}
	resolved, envFile, secretArgs, err := s.resolvedCronJobEnv(cj)
	if err != nil {
		fmt.Printf("cronjob container %s: %v\n", cj.Name, err)
		return false
	}
	containerFiles, err := quadlet.CronJobUnitsWithDevices(resolved.Name, resolved, s.config.ConfigDir, s.podPVCMap(resolved.Namespace, resolved.Spec.JobTemplate.Spec.Template.Spec), envFile, s.config.Devices, s.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec.JobTemplate.Spec.Template.Spec, secretArgs))
	if err != nil {
		fmt.Printf("cronjob container %s: %v\n", cj.Name, err)
		return false
	}
	timerContent, err := quadlet.CronTimer(cj.Name, cj)
	if err != nil {
		fmt.Printf("cronjob timer %s: %v\n", cj.Name, err)
		return false
	}
	target := s.cronJobImagePullTarget(cj)
	if !s.gateImagePull(target.key, target, parseContainerImages(containerFiles), func() {
		s.reinvokeCronJobDeploy(cj.Namespace, cj.Name, target.uid, start)
	}) {
		return true
	}
	containerChanged, err := writeQuadletFilesTracked(quadletDir, containerFiles)
	if err != nil {
		fmt.Printf("write cronjob %s/%s: %v\n", cj.Namespace, cj.Name, err)
		return false
	}
	removed := s.removeStaleCronJobUnits(quadletDir, cj.Namespace, cj.Name, filenameSet(containerFiles))
	timerFile := names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name)
	if !start {
		// The render-only path (a claim that appeared, or a Secret or
		// ConfigMap refresh) must not start or enable the timer and must
		// not reload systemd when only the env file changed.
		timerChanged, err := writeQuadletFileIfChanged(timerDir, timerFile, timerContent)
		if err != nil {
			fmt.Printf("write %s: %v\n", timerFile, err)
			return false
		}
		if len(containerChanged) > 0 || removed || timerChanged {
			if mgr := s.config.Manager; mgr != nil {
				if err := mgr.DaemonReload(); err != nil {
					fmt.Printf("daemon-reload: %v\n", err)
					return false
				}
			}
		}
		s.clearCronJobWaitingForClaim(cj.Namespace, cj.Name)
		s.clearCronJobWaitingForDevice(cj.Namespace, cj.Name)
		return true
	}
	timerChanged, err := writeQuadletFilesTracked(timerDir, map[string][]byte{timerFile: timerContent})
	if err != nil {
		fmt.Printf("%v\n", err)
		s.setCronTimerEnabled(cj)
		s.clearCronJobWaitingForClaim(cj.Namespace, cj.Name)
		s.clearCronJobWaitingForDevice(cj.Namespace, cj.Name)
		return true
	}
	timerUnits := []string(nil)
	if !cronJobSuspended(cj) {
		timerUnits = []string{timerFile}
	}
	s.reloadAndRun(timerUnits, false, false, false, timerChanged)
	s.setCronTimerEnabled(cj)
	s.clearCronJobWaitingForClaim(cj.Namespace, cj.Name)
	s.clearCronJobWaitingForDevice(cj.Namespace, cj.Name)
	return true
}

// reinvokeCronJobDeploy runs the CronJob deploy again from the stored object
// after a pre-pull finishes, preserving whether the timer may be started.
func (s *Server) reinvokeCronJobDeploy(ns, name string, uid types.UID, start bool) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlock := s.lockObject("CronJob", ns, name)
	defer unlock()
	cj, err := s.config.Store.GetCronJob(ns, name)
	if err != nil {
		return
	}
	if uid != "" && cj.UID != uid {
		return
	}
	s.deployCronJobQuadlets(cj, start)
}

// cronJobSuspended reports spec.suspend.
func cronJobSuspended(cj *batchv1.CronJob) bool {
	return cj.Spec.Suspend != nil && *cj.Spec.Suspend
}

// setCronTimerEnabled makes the CronJob's timer survive a reboot, or not:
// a started timer only lasts for the current boot, so a non-suspended
// CronJob's timer is enabled (timers.target wants it), and a suspended one
// is stopped and disabled. Both calls are idempotent.
func (s *Server) setCronTimerEnabled(cj *batchv1.CronJob) {
	if !s.hasSystemd() {
		return
	}
	timer := names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name)
	if cronJobSuspended(cj) {
		s.stopUnit(timer)
		if err := s.disableUnit(timer); err != nil {
			fmt.Printf("cronjob %s/%s: disable %s: %v\n", cj.Namespace, cj.Name, timer, err)
		}
		return
	}
	if err := s.enableUnit(timer); err != nil {
		fmt.Printf("cronjob %s/%s: enable %s: %v\n", cj.Namespace, cj.Name, timer, err)
	}
}

func (s *Server) removeCronJobQuadlets(cj *batchv1.CronJob) {
	s.removeEnvFile(cj.Namespace, quadlet.CronJobEnvBaseName(cj.Name))
	s.removeProjectedVolumes(cj.Namespace, quadlet.CronJobEnvBaseName(cj.Name))
	quadletDir := s.config.QuadletDir
	if quadletDir == "" {
		return
	}
	timerDir := s.config.SystemdDir
	if timerDir == "" {
		timerDir = quadletDir
	}
	s.stopCronJobUnit(cj)
	if mgr := s.config.Manager; mgr != nil {
		timer := names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name)
		mgr.StopUnit(timer)
		// Remove the timers.target.wants link before the file goes away.
		mgr.DisableUnit(timer)
	}
	paths := []string{
		filepath.Join(quadletDir, names.Host(names.KindCronJobFile, cj.Namespace, cj.Name)),
		filepath.Join(timerDir, names.Host(names.KindCronJobTimer, cj.Namespace, cj.Name)),
	}
	if quadlet.IsPodShape(&cj.Spec.JobTemplate.Spec.Template.Spec) {
		paths = append(paths, filepath.Join(quadletDir, names.Host(names.KindCronJobPodFile, cj.Namespace, cj.Name)))
		for _, c := range cj.Spec.JobTemplate.Spec.Template.Spec.InitContainers {
			paths = append(paths, filepath.Join(quadletDir, names.Host(names.KindCronJobPodContainerFile, cj.Namespace, cj.Name, c.Name)))
		}
	}
	s.reloadAfterRemove(paths...)
}

// jsonMerge applies a strategic merge patch onto base in-place. Arrays whose
// elements are objects with a "name" field are merged by name rather than
// replaced, matching strategic-merge-patch semantics for containers/env/volumes.
// It reports whether a "$patch": "delete" directive asks the caller to remove
// the parent key holding this map.
func jsonMerge(base, overlay map[string]interface{}) bool {
	// Directives that apply to this map as a whole.
	replacing := false
	var retain []interface{}
	elementOrder := make(map[string][]interface{})
	primitiveDeletes := make(map[string][]interface{})
	for k, v := range overlay {
		switch {
		case k == "$patch":
			switch v {
			case "delete":
				return true
			case "replace":
				replacing = true
			}
		case k == "$retainKeys":
			retain, _ = v.([]interface{})
		case strings.HasPrefix(k, "$setElementOrder/"):
			if list, ok := v.([]interface{}); ok {
				elementOrder[strings.TrimPrefix(k, "$setElementOrder/")] = list
			}
		case strings.HasPrefix(k, "$deleteFromPrimitiveList/"):
			if list, ok := v.([]interface{}); ok {
				primitiveDeletes[strings.TrimPrefix(k, "$deleteFromPrimitiveList/")] = list
			}
		}
	}
	if replacing {
		for k := range base {
			delete(base, k)
		}
	}

	for k, v := range overlay {
		if strings.HasPrefix(k, "$") {
			// Directives are handled above and never stored. Dropping every
			// other "$" key keeps unknown directives out of stored objects.
			continue
		}
		if v == nil {
			delete(base, k)
			continue
		}
		if om, ok := v.(map[string]interface{}); ok {
			bm, ok := base[k].(map[string]interface{})
			if !ok {
				bm = make(map[string]interface{})
			}
			if jsonMerge(bm, om) {
				delete(base, k)
				continue
			}
			base[k] = bm
			continue
		}
		if oa, ok := v.([]interface{}); ok {
			if ba, ok := base[k].([]interface{}); ok {
				if merged := mergeNamedArray(ba, oa); merged != nil {
					base[k] = merged
					continue
				}
			}
			// Merge keys other than "name" (ports are keyed by containerPort,
			// volumeMounts by mountPath, ...) are not modelled: replace the
			// list, but never store "$patch" marker elements.
			base[k] = listWithoutPatchMarkers(oa)
			continue
		}
		base[k] = v
	}

	for field, values := range primitiveDeletes {
		if list, ok := base[field].([]interface{}); ok {
			base[field] = deletePrimitiveValues(list, values)
		}
	}
	for field, order := range elementOrder {
		if list, ok := base[field].([]interface{}); ok {
			base[field] = orderElements(list, order)
		}
	}
	if retain != nil {
		keep := make(map[string]bool, len(retain))
		for _, v := range retain {
			if s, ok := v.(string); ok {
				keep[s] = true
			}
		}
		for k := range base {
			if !keep[k] {
				delete(base, k)
			}
		}
	}
	return false
}

// listWithoutPatchMarkers returns list with "$patch" directive elements removed.
func listWithoutPatchMarkers(list []interface{}) []interface{} {
	result := make([]interface{}, 0, len(list))
	for _, el := range list {
		if m, ok := el.(map[string]interface{}); ok {
			if _, hasPatch := m["$patch"]; hasPatch {
				continue
			}
		}
		result = append(result, el)
	}
	return result
}

// elementKey identifies an element for $setElementOrder: named objects by
// name, everything else by its JSON value.
func elementKey(el interface{}) string {
	if m, ok := el.(map[string]interface{}); ok {
		if name, ok := m["name"].(string); ok {
			return "name:" + name
		}
	}
	b, _ := json.Marshal(el)
	return "value:" + string(b)
}

// orderElements reorders list according to a $setElementOrder directive.
// Elements the directive does not mention keep their relative order after the
// listed ones.
func orderElements(list, order []interface{}) []interface{} {
	rank := make(map[string]int, len(order))
	for i, el := range order {
		rank[elementKey(el)] = i
	}
	result := make([]interface{}, len(list))
	copy(result, list)
	sort.SliceStable(result, func(i, j int) bool {
		ri, iOK := rank[elementKey(result[i])]
		rj, jOK := rank[elementKey(result[j])]
		if !iOK {
			ri = len(order)
		}
		if !jOK {
			rj = len(order)
		}
		return ri < rj
	})
	return result
}

// deletePrimitiveValues removes the given primitive values from list.
func deletePrimitiveValues(list, remove []interface{}) []interface{} {
	result := make([]interface{}, 0, len(list))
	for _, el := range list {
		drop := false
		for _, r := range remove {
			if reflect.DeepEqual(el, r) {
				drop = true
				break
			}
		}
		if !drop {
			result = append(result, el)
		}
	}
	return result
}

// mergeNamedArray merges two JSON arrays by the "name" key (strategic merge patch semantics).
// Returns nil when elements are not named objects, signalling the caller to use replace semantics.
func mergeNamedArray(base, overlay []interface{}) []interface{} {
	// A "$patch": "replace" marker replaces the whole list.
	for _, el := range overlay {
		if m, ok := el.(map[string]interface{}); ok {
			if p, _ := m["$patch"].(string); p == "replace" {
				return listWithoutPatchMarkers(overlay)
			}
		}
	}

	// Collect deletions and the elements to merge. "$patch": "delete"
	// markers remove the named element and are never stored.
	deleted := make(map[string]bool)
	var elements []map[string]interface{}
	for _, el := range overlay {
		m, ok := el.(map[string]interface{})
		if !ok {
			return nil
		}
		if p, _ := m["$patch"].(string); p == "delete" {
			if name, ok := m["name"].(string); ok {
				deleted[name] = true
			}
			continue
		}
		elements = append(elements, m)
	}

	// Require all remaining overlay elements to be objects with a "name" field.
	for _, m := range elements {
		if _, hasName := m["name"]; !hasName {
			return nil
		}
	}

	// Index base elements by name, preserving order.
	byName := make(map[string]map[string]interface{})
	var order []string
	for _, el := range base {
		m, ok := el.(map[string]interface{})
		if !ok {
			return nil
		}
		name, ok := m["name"].(string)
		if !ok {
			return nil
		}
		if deleted[name] {
			continue
		}
		byName[name] = m
		order = append(order, name)
	}

	// Merge or append overlay elements.
	removed := make(map[string]bool)
	for _, m := range elements {
		name := m["name"].(string)
		if deleted[name] {
			continue
		}
		if existing, ok := byName[name]; ok {
			if jsonMerge(existing, m) {
				removed[name] = true
			}
		} else {
			clean := make(map[string]interface{})
			jsonMerge(clean, m)
			byName[name] = clean
			order = append(order, name)
		}
	}

	result := make([]interface{}, 0, len(order))
	seen := make(map[string]bool)
	for _, name := range order {
		if seen[name] || removed[name] {
			continue
		}
		if m, ok := byName[name]; ok {
			result = append(result, m)
			seen[name] = true
		}
	}
	return result
}

func deploymentReplicas(dep *appsv1.Deployment) int32 {
	// nil (field omitted) defaults to 1, matching real Kubernetes semantics —
	// but an explicit 0 is a legitimate, meaningful desired state (scaled
	// down) and must NOT be floored to 1, or oldR/newR diffing in
	// scaleDeployment/handleDeploymentScale can never detect a scale-to-zero
	// or a subsequent scale-up from zero (confirmed live 2026-08-29: PATCH
	// {"spec":{"replicas":0}} came back reporting spec.replicas=1).
	//
	// The rule lives in quadlet next to the generated instance names, so the
	// naming guard and the deployer cannot disagree about which indexes exist.
	return quadlet.DeploymentReplicaCount(dep)
}

func (s *Server) generateDeploymentQuadlets(dep *appsv1.Deployment) {
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		s.generateDeploymentInstanceQuadlet(dep, i)
	}
}

func (s *Server) generateDeploymentInstanceQuadlet(dep *appsv1.Deployment, i int32) {
	s.deployDeploymentInstance(dep, i, false)
}

func (s *Server) redeployDeploymentInstanceQuadlet(dep *appsv1.Deployment, i int32) {
	s.deployDeploymentInstance(dep, i, true)
}

// isDeploymentOwned reports whether a stored Pod is a Deployment instance
// (owned via an OwnerReference set by materializeDeploymentInstance), so
// callers can avoid double-processing it when they already walk Deployments.
func isDeploymentOwned(pod *corev1.Pod) bool {
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" {
			return true
		}
	}
	return false
}

// podOwnedByDeployment reports whether pod is an instance of the named
// Deployment. Unlike quadlet.DeploymentReplica it does not require the pod
// name to carry a replica index, so delete can also clean up an instance
// stored in an older or unexpected shape.
func podOwnedByDeployment(pod *corev1.Pod, deployment string) bool {
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" && or.Name == deployment {
			return true
		}
	}
	return false
}

// materializeDeploymentInstance builds the Pod object for deployment
// instance i from the template. Template container ports are copied as
// declared: an explicit hostPort/hostIP is kept, but nothing is invented.
// Ingress backends address replicas by their cluster DNS name instead, so
// replicas no longer need distinct host publishes.
func (s *Server) materializeDeploymentInstance(dep *appsv1.Deployment, i int32) *corev1.Pod {
	instanceName := quadlet.DeploymentInstanceName(dep.Name, i)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instanceName,
			Namespace: dep.Namespace,
			Labels:    dep.Spec.Template.Labels,
			// Pod-template annotations such as q8s.io/ulimits are pod-level
			// in Kubernetes, so the instance has to carry them for the
			// quadlet generator to translate them.
			Annotations: dep.Spec.Template.Annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       dep.Name,
				UID:        dep.UID,
				Controller: boolPtr(true),
			}},
		},
		// DeepCopy keeps per-instance port additions (the NodePort publish
		// below) from mutating the shared deployment template.
		Spec: *dep.Spec.Template.Spec.DeepCopy(),
	}
	pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	return pod
}

// instanceRenderPod is the instance pod as its units are rendered. A NodePort
// Service targeting the pod publishes its port on 0.0.0.0; a host port can
// only be bound by one process, so only instance 0 carries the nodePort
// publish, and higher replicas stay reachable as Ingress backends by DNS.
// As in Kubernetes, where kube-proxy implements nodePorts, the publish is
// never part of the stored pod spec: it exists only in the rendered unit.
func (s *Server) instanceRenderPod(pod *corev1.Pod, i int32) *corev1.Pod {
	if i != 0 {
		return pod
	}
	return s.withNodePortPublish(pod.DeepCopy())
}

// withNodePortPublish appends, for each NodePort Service targeting pod, an
// extra container port entry that publishes containerPort on 0.0.0.0:nodePort
// (empty HostIP = all interfaces). The template's own port entries are left
// intact, so a pod can be both a DNS-addressed Ingress backend and a NodePort
// listener (LAN) at once. Returns pod unchanged when no NodePort targets it.
func (s *Server) withNodePortPublish(pod *corev1.Pod) *corev1.Pod {
	bindings := s.nodePortHostPorts(pod)
	if len(bindings) == 0 || len(pod.Spec.Containers) == 0 {
		return pod
	}
	targets := make([]int32, 0, len(bindings))
	for target := range bindings {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i] < targets[j] })
	for _, target := range targets {
		pod.Spec.Containers[0].Ports = append(pod.Spec.Containers[0].Ports, corev1.ContainerPort{
			ContainerPort: target,
			HostPort:      bindings[target],
			HostIP:        "", // all interfaces
			Protocol:      corev1.ProtocolTCP,
		})
	}
	return pod
}

func (s *Server) deployDeploymentInstance(dep *appsv1.Deployment, i int32, restart bool) bool {
	if s.config.QuadletDir == "" {
		return false
	}
	if podSecurityBlockedMessage(dep) != "" {
		// Held back by Pod Security at write time. No render path, including
		// the wait helpers, may start it; only a later write or a namespace
		// relabel clears the marker.
		return false
	}
	instanceName := quadlet.DeploymentInstanceName(dep.Name, i)
	pod := s.materializeDeploymentInstance(dep, i)
	if claim, message, missing := s.firstMissingClaim(dep.Namespace, dep.Spec.Template.Spec); missing {
		// Keep the instance visible to kubectl and carry the same
		// PodScheduled=False marker a bare Pod uses.
		s.syncInstancePod(pod)
		s.markPodWaitingForClaim(dep.Namespace, instanceName, claim, message)
		return false
	}
	if reason, message, missing := s.firstMissingConfigRef(dep.Namespace, &dep.Spec.Template.Spec); missing {
		// The replica Pod exists, but no unit is written until every
		// referenced Secret and ConfigMap is present.
		s.syncInstancePod(pod)
		s.markPodWaitingForConfigRef(dep.Namespace, instanceName, reason, message)
		return false
	}
	if device, insufficient := s.firstInsufficientDevice(&dep.Spec.Template.Spec, dep.Namespace, instanceName); insufficient {
		// The replica is visible to kubectl while it waits for the device.
		s.syncInstancePod(pod)
		s.markPodWaitingForDevice(dep.Namespace, instanceName, device)
		return false
	}
	if s.firstHostPortConflict(&dep.Spec.Template.Spec, dep.Namespace, instanceName) {
		// The replica is visible to kubectl while it waits for the host port.
		s.syncInstancePod(pod)
		s.markPodWaitingForHostPort(dep.Namespace, instanceName)
		return false
	}
	// Store the instance and give it its fixed address before rendering: the
	// Network= line must carry the address the container will be started
	// with, not one podman picks after the unit is written.
	stored, ipReady := s.syncInstancePod(pod)
	if !ipReady {
		return false
	}
	if stored != nil {
		pod = stored
	}
	resolved, envFile, secretArgs, err := s.resolveEnvFrom(pod)
	if err != nil {
		fmt.Printf("deployment instance quadlet %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
		return false
	}
	resolved = s.instanceRenderPod(resolved, i)
	files, err := podQuadletFiles(instanceName, resolved, s.config.ConfigDir, s.matchingServiceAliases(dep.Namespace, resolved.Labels), s.podPVCMap(dep.Namespace, dep.Spec.Template.Spec), envFile, s.networkAttachments(resolved), s.config.Devices, s.workloadMountWithSecretArgs(dep.Namespace, &resolved.Spec, secretArgs))
	if err != nil {
		fmt.Printf("deployment instance quadlet %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
		return false
	}
	units := podInstanceUnits(dep.Namespace, instanceName, &pod.Spec)
	target := s.podImagePullTarget(dep.Namespace, instanceName)
	refs := containerImageRefsForDeploy(files, s.config.QuadletDir, restart)
	if !s.gateImagePull(target.key, target, refs, func() {
		s.reinvokeDeploymentInstance(dep.Namespace, dep.Name, dep.UID, i, instanceName, target.uid, restart)
	}) {
		return true
	}
	socketChanged := s.deployPodSockets(pod, instanceName)
	oldFiles := readExistingQuadletFiles(s.config.QuadletDir, files)
	changed, _, hostsOnly, err := writeQuadletFilesTrackedSplit(s.config.QuadletDir, files)
	if err != nil {
		fmt.Printf("write deployment %s/%s-%d: %v\n", dep.Namespace, dep.Name, i, err)
		return false
	}
	removed := s.removeStaleOwnedUnits(s.config.QuadletDir, dep.Namespace, instanceName, filenameSet(files))
	if len(changed) > 0 {
		fmt.Printf("deployment: wrote %s/%s-%d quadlet files\n", dep.Namespace, dep.Name, i)
	}
	// Ensure the pod exists in the store immediately so it shows up in
	// `kubectl get pods` even before the container starts (or if it fails),
	// and that an existing one carries the current template (tic-d0fc).
	// It was stored before rendering so its fixed address could be used.
	if !restart {
		s.reloadAndRun(units, false, removed, false, changed)
		s.clearPodWaitingForClaim(dep.Namespace, instanceName)
		s.clearPodWaitingForConfigRef(dep.Namespace, instanceName)
		s.clearPodWaitingForDevice(dep.Namespace, instanceName)
		s.clearPodWaitingForHostPort(dep.Namespace, instanceName)
		return true
	}
	if len(changed) == 0 && !removed && !socketChanged {
		// An unchanged re-apply restarts nothing.
		s.clearPodWaitingForClaim(dep.Namespace, instanceName)
		s.clearPodWaitingForDevice(dep.Namespace, instanceName)
		s.clearPodWaitingForHostPort(dep.Namespace, instanceName)
		return true
	}
	if len(changed) > 0 && !removed && !socketChanged {
		noRestart := true
		for name := range changed {
			if hostsOnly[name] {
				continue
			}
			if old, ok := oldFiles[name]; !ok || !quadlet.StopTimeoutOnly(old, files[name]) || stopTimeoutValueChanged(old, files[name]) {
				noRestart = false
				break
			}
		}
		if noRestart {
			// Only AddHost= lines or stop timeout lines changed: keep the
			// instance running, reload its units and update its live hosts
			// file in place when needed.
			if err := s.daemonReload(); err != nil {
				fmt.Printf("daemon-reload: %v\n", err)
			} else if len(hostsOnly) > 0 {
				s.updateHostsFiles(dep.Namespace, instanceName, hostsOnly, oldFiles, files)
			}
			s.clearPodWaitingForClaim(dep.Namespace, instanceName)
			s.clearPodWaitingForConfigRef(dep.Namespace, instanceName)
			s.clearPodWaitingForDevice(dep.Namespace, instanceName)
			s.clearPodWaitingForHostPort(dep.Namespace, instanceName)
			return true
		}
	}
	// Every restart here comes from a pod template change (or from a socket
	// unit the service has to pick up fds from), and a template change
	// replaces the pod as a whole, as a rollout does in Kubernetes: stop
	// every unit of the instance, the .pod service and the init containers
	// included, wait until they are inactive, then start them again from the
	// new files. Restarting only the members whose unit content changed (the
	// old behaviour) left every other container of the previous pod running,
	// so a changed sidecar restarted while the app kept its old template and
	// the init containers never ran again.
	//
	// The stored pod is reset now, so rollout status waits for the new
	// container; the sync ignores a container that started before the reset
	// (previousContainer), so the old one still stopping never counts for the
	// new pod. Stopping can take the container's stop timeout, so the
	// stop/wait/start runs in the background, like a rollout in Kubernetes:
	// the write that changed the template answers at once.
	ns, depName, spec := dep.Namespace, dep.Name, pod.Spec.DeepCopy()
	depUID, podUID := dep.UID, pod.UID
	reloadAndStop := func() bool {
		// Reload before the stop, not after it: between the stop and a later
		// reload systemd still holds the old unit definition, and anything
		// that starts the service in that window (a connection on a
		// socket-activated port, a dependency) would recreate the container
		// from the old ExecStart; the start below is then a no-op.
		// removeStaleOwnedUnits has already reloaded when it removed files.
		if !removed {
			if err := s.daemonReload(); err != nil {
				fmt.Printf("daemon-reload: %v\n", err)
				return false
			}
		}
		s.stopInstanceUnits(ns, instanceName, spec)
		return true
	}
	startUnits := func() {
		s.reloadAndRun(units, false, true, false, changed)
	}
	s.config.Store.ResetPodForRestart(dep.Namespace, instanceName)
	s.clearPodWaitingForClaim(dep.Namespace, instanceName)
	s.clearPodWaitingForConfigRef(dep.Namespace, instanceName)
	s.clearPodWaitingForDevice(dep.Namespace, instanceName)
	s.clearPodWaitingForHostPort(dep.Namespace, instanceName)
	if !replaceInstanceAsync {
		if reloadAndStop() {
			startUnits()
		}
		return true
	}
	go func() {
		// Phase 1 runs under the Pod lock only, so a concurrent Deployment or
		// namespace delete is not blocked while the units stop. The lock is
		// released before phase 2 takes the namespace locks in lock order.
		phaseOne := func() bool {
			unlock := s.lockObject("Pod", ns, instanceName)
			defer unlock()
			return reloadAndStop()
		}
		if !phaseOne() {
			return
		}
		unlockNS := s.lockObjectShared("Namespace", "", ns)
		defer unlockNS()
		unlockDep := s.lockObject("Deployment", ns, depName)
		defer unlockDep()
		unlockPod := s.lockObject("Pod", ns, instanceName)
		defer unlockPod()
		currentDep, err := s.config.Store.GetDeployment(ns, depName)
		if err != nil || currentDep.UID != depUID || i < 0 || i >= deploymentReplicas(currentDep) {
			fmt.Printf("replace: %s/%s: replica no longer wanted, not starting\n", ns, instanceName)
			return
		}
		currentPod, err := s.config.Store.GetPod(ns, instanceName)
		if err != nil || currentPod.UID != podUID {
			fmt.Printf("replace: %s/%s: replica no longer wanted, not starting\n", ns, instanceName)
			return
		}
		startUnits()
	}()
	return true
}

// reinvokeDeploymentInstance runs a Deployment instance deploy again from the
// stored Deployment after a pre-pull finishes. It does nothing if the
// Deployment, replica index or instance Pod changed during the pull.
func (s *Server) reinvokeDeploymentInstance(ns, depName string, depUID types.UID, index int32, podName string, podUID types.UID, restart bool) {
	unlockNS := s.lockObjectShared("Namespace", "", ns)
	defer unlockNS()
	unlockDep := s.lockObject("Deployment", ns, depName)
	defer unlockDep()
	unlockPod := s.lockObject("Pod", ns, podName)
	defer unlockPod()
	dep, err := s.config.Store.GetDeployment(ns, depName)
	if err != nil {
		return
	}
	if depUID != "" && dep.UID != depUID {
		return
	}
	if index < 0 || index >= deploymentReplicas(dep) {
		return
	}
	pod, err := s.config.Store.GetPod(ns, podName)
	if err != nil {
		return
	}
	if podUID != "" && pod.UID != podUID {
		return
	}
	s.deployDeploymentInstance(dep, index, restart)
}

// replaceInstanceAsync runs a Deployment instance replacement in the
// background. Tests that assert the unit calls set it to false.
var replaceInstanceAsync = true

// podInstanceUnits lists every systemd unit that makes one pod instance run:
// the .pod service of a Podman pod first, then one service per init and app
// container. quadlet's Pod= pulls the .pod service in as a dependency, but
// naming it explicitly lets a replacement stop and start the pod itself.
func podInstanceUnits(ns, name string, spec *corev1.PodSpec) []string {
	units := podUnitNames(ns, name, spec)
	if !quadlet.IsPodShape(spec) {
		return units
	}
	return append([]string{names.Host(names.KindPodUnit, ns, name)}, units...)
}

// stopInstanceUnits stops every unit of one pod instance and waits until they
// are inactive, so a replacement starts from a clean slate: no member keeps
// the container of the previous template and every init container runs again.
// Members stop before the .pod service, so the Podman pod is not torn down
// underneath a member that is still running.
func (s *Server) stopInstanceUnits(ns, name string, spec *corev1.PodSpec) {
	units := podInstanceUnits(ns, name, spec)
	for _, u := range units {
		s.stopUnit(u)
	}
	s.waitUnitsStopped(units, replaceStopWait)
}

// syncInstancePod stores a freshly materialized Deployment instance: created
// if missing, otherwise its spec and metadata replaced (status kept). It then
// gives the stored pod its fixed address and returns the stored pod with that
// address, plus whether an address is available (a full namespace subnet keeps
// the instance Pending and returns false).
func (s *Server) syncInstancePod(pod *corev1.Pod) (*corev1.Pod, bool) {
	if !s.config.Store.SyncPodTemplate(pod) {
		// A new pod is Pending until its containers run, as a bare Pod is
		// on create; with no phase the sync loop could not tell a unit that
		// has not been written yet from one that ran and exited 0.
		if pod.Status.Phase == "" {
			pod.Status.Phase = corev1.PodPending
		}
		s.config.Store.CreatePod(pod)
	}
	return s.ensurePodIP(pod.Namespace, pod.Name)
}

func (s *Server) stopDeploymentUnits(dep *appsv1.Deployment) {
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		s.stopPodByName(dep.Namespace, quadlet.DeploymentInstanceName(dep.Name, i), &dep.Spec.Template.Spec)
	}
}

func (s *Server) deleteDeploymentPods(dep *appsv1.Deployment) []string {
	podNames := make([]string, 0, deploymentReplicas(dep))
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		podNames = append(podNames, quadlet.DeploymentInstanceName(dep.Name, i))
	}
	return podNames
}

// deploymentEmptyDirVolumes returns every emptyDir volume name the
// Deployment's replicas can own: the names for indexes 0..spec.replicas-1
// plus the names of every stored replica pod, so an instance left at an index
// outside that range (a partially applied scale-down, for example) is not
// missed. Names are sorted and unique.
func (s *Server) deploymentEmptyDirVolumes(dep *appsv1.Deployment) []string {
	seen := make(map[string]bool)
	var names []string
	add := func(candidates []string) {
		for _, name := range candidates {
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		add(quadlet.EmptyDirVolumeNamesForDeploymentReplica(dep.Namespace, dep.Name, i, &dep.Spec.Template.Spec))
	}
	for _, pod := range s.config.Store.Pods(dep.Namespace) {
		if !podOwnedByDeployment(pod, dep.Name) {
			continue
		}
		add(quadlet.EmptyDirVolumeNames(pod))
	}
	sort.Strings(names)
	return names
}

// replicaEmptyDirVolumes returns the emptyDir volume names of one replica
// incarnation. It combines the current template with the stored instance
// pod's own spec: if the template changed in the same write that scaled the
// Deployment down, the stored pod may still own the previous template's
// volume names. Names are sorted and unique.
func (s *Server) replicaEmptyDirVolumes(dep *appsv1.Deployment, index int32) []string {
	seen := make(map[string]bool)
	var names []string
	add := func(candidates []string) {
		for _, name := range candidates {
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	add(quadlet.EmptyDirVolumeNamesForDeploymentReplica(dep.Namespace, dep.Name, index, &dep.Spec.Template.Spec))
	if pod, err := s.config.Store.GetPod(dep.Namespace, quadlet.DeploymentInstanceName(dep.Name, index)); err == nil {
		add(quadlet.EmptyDirVolumeNames(pod))
	}
	sort.Strings(names)
	return names
}

func (s *Server) removeDeploymentQuadlets(dep *appsv1.Deployment) {
	var paths []string
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		instanceName := quadlet.DeploymentInstanceName(dep.Name, i)
		s.removePodSockets(dep.Namespace, instanceName)
		s.removeEnvFile(dep.Namespace, instanceName)
		s.removeProjectedVolumes(dep.Namespace, instanceName)
		if s.config.QuadletDir == "" {
			continue
		}
		paths = append(paths, podQuadletPaths(s.config.QuadletDir, dep.Namespace, instanceName, &dep.Spec.Template.Spec)...)
	}
	if s.config.QuadletDir == "" {
		return
	}
	s.reloadAfterRemove(paths...)
}

// applyDeploymentUpdate runs the quadlet side effects of a Deployment PUT or
// PATCH: a replica count change creates or removes instances, and a pod
// template change replaces each instance that stays. The two can happen in one
// write, so they are derived from the same before/after pair instead of being
// treated as alternatives; a pure replica change still leaves the existing
// instances alone, and a redeploy whose template did not change restarts
// nothing.
func (s *Server) applyDeploymentUpdate(before, after *appsv1.Deployment, oldR int32) {
	newR := deploymentReplicas(after)
	if newR == oldR {
		for i := int32(0); i < newR; i++ {
			s.redeployDeploymentInstanceQuadlet(after, i)
		}
		return
	}
	s.scaleDeployment(after, oldR, newR)
	if reflect.DeepEqual(before.Spec.Template, after.Spec.Template) {
		return
	}
	kept := oldR
	if newR < kept {
		kept = newR
	}
	for i := int32(0); i < kept; i++ {
		s.redeployDeploymentInstanceQuadlet(after, i)
	}
}

func (s *Server) scaleDeployment(dep *appsv1.Deployment, oldR, newR int32) {
	if s.config.QuadletDir == "" {
		return
	}
	for i := oldR; i < newR; i++ {
		s.generateDeploymentInstanceQuadlet(dep, i)
	}
	for i := newR; i < oldR; i++ {
		instanceName := quadlet.DeploymentInstanceName(dep.Name, i)
		volumes := s.replicaEmptyDirVolumes(dep, i)
		s.cancelImagePull(imagePullPodKey(dep.Namespace, instanceName))
		s.stopPodByName(dep.Namespace, instanceName, &dep.Spec.Template.Spec)
		s.removePodSockets(dep.Namespace, instanceName)
		s.removeEnvFile(dep.Namespace, instanceName)
		s.removeProjectedVolumes(dep.Namespace, instanceName)
		s.reloadAfterRemove(podQuadletPaths(s.config.QuadletDir, dep.Namespace, instanceName, &dep.Spec.Template.Spec)...)
		// Remove the store pod immediately too. The reconcile loop would
		// eventually prune it once the container disappears, but until then
		// ingress backends (selector-driven) would keep routing to a
		// scaled-down replica that no longer exists.
		s.config.Store.DeletePod(dep.Namespace, instanceName)
		s.stopOrphanedPVCVolumeUnits(dep.Namespace, dep.Spec.Template.Spec)
		// The volume belongs to that replica's incarnation. The container is
		// stopped and removed above, so Podman can remove it now.
		s.removeEmptyDirVolumes(volumes)
	}
}

func (s *Server) generateNamespaceNetwork(ns string) {
	s.forgetPendingNetworkRemoval(fmt.Sprintf("q8s-%s", ns))
	if s.config.QuadletDir == "" {
		return
	}
	var dns []string
	if s.config.Mode == systemd.ModeRootless {
		dns = []string{quadlet.RootlessDNSForward}
	}
	content, err := quadlet.NetworkWithDNS(ns, dns)
	if err != nil {
		fmt.Printf("network quadlet %s: %v\n", ns, err)
		return
	}
	s.deployUnit(s.config.QuadletDir, fmt.Sprintf("q8s-%s.network", ns), content, "")
}

func (s *Server) removeNamespaceNetwork(ns string) {
	if s.config.QuadletDir == "" {
		return
	}
	// Stop the generated unit before its file disappears. Quadlet's oneshot
	// service keeps the podman network alive through RemainAfterExit, and a
	// failed unit would otherwise stay loaded as "not-found active exited".
	s.stopUnit(fmt.Sprintf("q8s-%s-network.service", ns))
	s.reloadAfterRemove(fmt.Sprintf("%s/q8s-%s.network", s.config.QuadletDir, ns))
	// Podman refuses to remove a network that still has containers joined.
	// The attach-all pods were disconnected before this call; a container
	// that is still attached makes the rm fail, which is logged and left for
	// `q8s doctor` to report. --force would kill those containers instead.
	name := fmt.Sprintf("q8s-%s", ns)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err := podmanCommand(ctx, "network", "rm", name)
	cancel()
	if err != nil && !podmanNetworkNotFound(err) {
		fmt.Printf("remove network %s: %v\n", name, err)
		s.rememberPendingNetworkRemoval(name, ns)
	}
}

// podmanNetworkNotFound reports whether podman's error says the network is
// already gone. Removing an absent network is the desired end state.
func podmanNetworkNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "network not found") || strings.Contains(msg, "no such network")
}

// serviceNodePortConflict checks whether one of a NodePort Service's
// nodePorts equals a hostPort published by any pod on the host. A nodePort
// binds 0.0.0.0, so namespace and selector do not limit the collision.
// Non-NodePort Services bind no host port and never conflict.
func (s *Server) serviceNodePortConflict(svc *corev1.Service) (int32, string, bool) {
	if svc.Spec.Type != corev1.ServiceTypeNodePort {
		return 0, "", false
	}
	for _, pod := range s.config.Store.AllPods() {
		if pod.Spec.HostNetwork {
			// A hostNetwork pod's ports count when it starts, not here.
			continue
		}
		for _, c := range pod.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.HostPort == 0 {
					continue
				}
				for _, sp := range svc.Spec.Ports {
					if sp.NodePort != 0 && sp.NodePort == cp.HostPort {
						return cp.HostPort, fmt.Sprintf("%s/%s", pod.Namespace, pod.Name), true
					}
				}
			}
		}
	}
	return 0, "", false
}

// podNodePortConflict checks whether a hostPort the pod wants is already the
// nodePort of any NodePort Service. The nodePort binds 0.0.0.0 on the host,
// so any pod on the host conflicts, regardless of namespace or selector.
func (s *Server) podNodePortConflict(pod *corev1.Pod) (int32, string, bool) {
	if pod.Spec.HostNetwork {
		// A hostNetwork pod's ports count when it starts, not here.
		return 0, "", false
	}
	for _, svc := range s.config.Store.AllServices() {
		if svc.Spec.Type != corev1.ServiceTypeNodePort {
			continue
		}
		for _, c := range pod.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.HostPort == 0 {
					continue
				}
				for _, sp := range svc.Spec.Ports {
					if sp.NodePort != 0 && sp.NodePort == cp.HostPort {
						return cp.HostPort, fmt.Sprintf("%s/%s", svc.Namespace, svc.Name), true
					}
				}
			}
		}
	}
	return 0, "", false
}

// assignNodePorts fills in and validates spec.ports[].nodePort for a
// type: NodePort Service. Each port with nodePort==0 gets one allocated from
// the NodePort range; an explicit nodePort must be in range and free. It
// mutates svc in place and returns an error describing the first problem.
//
// A NodePort in q8s is a direct 0.0.0.0 publish on the single backing pod
// (PublishPort=nodePort:targetPort) — dumb L4, protocol-blind, the same
// mechanism as a pod hostPort. Multi-replica load balancing is intentionally
// NOT provided here; use an Ingress (Traefik) for that.
func (s *Server) assignNodePorts(svc *corev1.Service) error {
	if svc.Spec.Type != corev1.ServiceTypeNodePort {
		return nil
	}
	key := types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
	for i := range svc.Spec.Ports {
		p := &svc.Spec.Ports[i]
		if p.NodePort != 0 {
			if !s.config.Store.NodePortAvailable(p.NodePort, key) {
				return fmt.Errorf("nodePort %d is out of range (%d-%d) or already allocated",
					p.NodePort, store.NodePortMin, store.NodePortMax)
			}
			continue
		}
		alloc := s.config.Store.AllocateNodePort(key)
		if alloc == 0 {
			return fmt.Errorf("no free nodePort in range %d-%d", store.NodePortMin, store.NodePortMax)
		}
		p.NodePort = alloc
	}
	return nil
}

// nodePortBackingPods returns the pods a NodePort Service selects. A NodePort
// publishes a single host port on 0.0.0.0, which only one process can bind —
// so the Service must resolve to exactly one backing pod. More than one is
// rejected (use an Ingress for multi-replica exposure).
func (s *Server) nodePortBackingPods(svc *corev1.Service) []*corev1.Pod {
	var pods []*corev1.Pod
	for _, pod := range s.config.Store.Pods(svc.Namespace) {
		if matchesEqualitySelector(pod.Labels, svc.Spec.Selector) {
			pods = append(pods, pod)
		}
	}
	return pods
}

// reconcileNodePort assigns node ports to a type: NodePort Service and
// republishes its single backing pod with those ports bound on 0.0.0.0.
// It is a no-op for non-NodePort Services. Returns an error (surfaced as a
// 409) if node ports can't be assigned or the selector matches more than one
// pod — a single host port can only be bound by one process on one node.
func (s *Server) reconcileNodePort(svc *corev1.Service) error {
	if svc.Spec.Type != corev1.ServiceTypeNodePort {
		return nil
	}
	if err := s.assignNodePorts(svc); err != nil {
		return err
	}
	if err := s.nodePortBackingConflict(svc); err != nil {
		return err
	}
	// No backing pod yet is fine — the port is reserved on the Service and
	// applied when a matching pod appears (see nodePortHostPorts, consulted
	// during pod quadlet generation).
	for _, pod := range s.nodePortBackingPods(svc) {
		s.redeployPodQuadlet(pod)
	}
	return nil
}

// nodePortBackingConflict rejects a NodePort Service whose selector matches
// more than one pod: a single host port can only be bound once.
func (s *Server) nodePortBackingConflict(svc *corev1.Service) error {
	if svc.Spec.Type != corev1.ServiceTypeNodePort {
		return nil
	}
	if pods := s.nodePortBackingPods(svc); len(pods) > 1 {
		return fmt.Errorf("NodePort service selector matches %d pods; only one backing pod is supported (use an Ingress for multi-replica exposure)", len(pods))
	}
	return nil
}

// nodePortHostPorts returns, for a pod, the set of {containerPort -> nodePort}
// bindings any NodePort Service in the namespace targets at it. The pod's
// quadlet generation publishes these on 0.0.0.0, giving the Service a real
// LAN listener without a proxy.
func (s *Server) nodePortHostPorts(pod *corev1.Pod) map[int32]int32 {
	out := map[int32]int32{}
	for _, svc := range s.config.Store.Services(pod.Namespace) {
		if svc.Spec.Type != corev1.ServiceTypeNodePort {
			continue
		}
		if !matchesEqualitySelector(pod.Labels, svc.Spec.Selector) {
			continue
		}
		for _, sp := range svc.Spec.Ports {
			if sp.NodePort == 0 {
				continue
			}
			if sp.NodePort < store.NodePortMin || sp.NodePort > store.NodePortMax {
				fmt.Printf("service %s/%s: skip nodePort %d for pod %s/%s: out of range %d-%d\n",
					svc.Namespace, svc.Name, sp.NodePort, pod.Namespace, pod.Name, store.NodePortMin, store.NodePortMax)
				continue
			}
			if other, allocated := s.nodePortAllocatedToOther(svc, sp.NodePort); allocated {
				fmt.Printf("service %s/%s: skip nodePort %d for pod %s/%s: already allocated to Service %s/%s\n",
					svc.Namespace, svc.Name, sp.NodePort, pod.Namespace, pod.Name, other.Namespace, other.Name)
				continue
			}
			target := sp.TargetPort.IntVal
			if target == 0 {
				target = sp.Port
			}
			out[target] = sp.NodePort
		}
	}
	return out
}

// nodePortAllocatedToOther reports whether another Service already claims
// port. The store allocation check is the source of truth; this guards the
// render path when an invalid update or a restored store left two claims.
func (s *Server) nodePortAllocatedToOther(svc *corev1.Service, port int32) (*corev1.Service, bool) {
	for _, other := range s.config.Store.AllServices() {
		if other.Namespace == svc.Namespace && other.Name == svc.Name {
			continue
		}
		for _, sp := range other.Spec.Ports {
			if sp.NodePort == port {
				return other, true
			}
		}
	}
	return nil, false
}

func (s *Server) writeConfigMapFiles(cm *corev1.ConfigMap) {
	if s.config.ConfigDir == "" {
		return
	}
	dir := filepath.Join(s.config.ConfigDir, cm.Namespace, cm.Name)
	if err := ensureDir(dir, 0755); err != nil {
		fmt.Printf("configmap dir %s: %v\n", dir, err)
		return
	}
	// ConfigMap directories are bind-mounted into containers as directories.
	// The atomic write renames a file inside this directory and never replaces
	// the directory itself, so the inode the container holds stays valid and
	// the container sees the new file content.
	for k, v := range cm.Data {
		if err := fsutil.WriteFileAtomic(filepath.Join(dir, k), []byte(v), 0644); err != nil {
			fmt.Printf("write configmap %s/%s/%s: %v\n", cm.Namespace, cm.Name, k, err)
		}
	}
	for k, v := range cm.BinaryData {
		if err := fsutil.WriteFileAtomic(filepath.Join(dir, k), v, 0644); err != nil {
			fmt.Printf("write configmap %s/%s/%s: %v\n", cm.Namespace, cm.Name, k, err)
		}
	}
}

func (s *Server) removeConfigMapFiles(cm *corev1.ConfigMap) {
	if s.config.ConfigDir == "" {
		return
	}
	dir := filepath.Join(s.config.ConfigDir, cm.Namespace, cm.Name)
	if err := os.RemoveAll(dir); err != nil {
		fmt.Printf("remove configmap dir %s: %v\n", dir, err)
	}
}

func (s *Server) secretBaseDir() string {
	if s.config.ConfigDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.config.ConfigDir), "secrets")
}

// normalizeSecret folds StringData into Data the way the Kubernetes API
// server does: each StringData entry is base64-less raw text that becomes a
// Data ([]byte) entry, StringData wins on key conflicts, and StringData is
// then cleared so Data is the single source of truth. Without this, a Secret
// created with only stringData (e.g. Terraform's tls_self_signed_cert PEMs)
// keeps its real content solely in StringData — which the store persists but
// restoreSecretFiles (Data-only) can't rewrite after a restart, silently
// emptying the on-disk files. See tic-b31a.
func normalizeSecret(sec *corev1.Secret) {
	// Kubernetes defaults an omitted type to Opaque.
	if sec.Type == "" {
		sec.Type = corev1.SecretTypeOpaque
	}
	if len(sec.StringData) == 0 {
		return
	}
	if sec.Data == nil {
		sec.Data = make(map[string][]byte, len(sec.StringData))
	}
	for k, v := range sec.StringData {
		sec.Data[k] = []byte(v)
	}
	sec.StringData = nil
}

func (s *Server) writeSecretFiles(sec *corev1.Secret) {
	secretDir := s.secretBaseDir()
	if secretDir == "" {
		return
	}
	dir := filepath.Join(secretDir, sec.Namespace, sec.Name)
	if err := ensureSecretParents(secretDir, sec.Namespace); err != nil {
		fmt.Printf("secret dir %s/%s: %v\n", sec.Namespace, sec.Name, err)
		return
	}
	if err := ensureDir(dir, 0755); err != nil {
		fmt.Printf("secret dir %s: %v\n", dir, err)
		return
	}
	// Data is the single source of truth — StringData is folded into it by
	// normalizeSecret before the object is ever stored.
	for k, v := range sec.Data {
		if err := fsutil.WriteFileAtomic(filepath.Join(dir, k), v, 0644); err != nil {
			fmt.Printf("write secret %s/%s/%s: %v\n", sec.Namespace, sec.Name, k, err)
		}
	}
}

// removeStaleSecretFiles deletes files in the secret's directory for keys
// that no longer exist in the secret. Called after updates (e.g. a JSON
// Patch removing a data key) so pods mounting the directory stop seeing the
// removed key.
func (s *Server) removeStaleSecretFiles(sec *corev1.Secret) {
	secretDir := s.secretBaseDir()
	if secretDir == "" {
		return
	}
	dir := filepath.Join(secretDir, sec.Namespace, sec.Name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	live := make(map[string]bool, len(sec.Data)+len(sec.StringData))
	for k := range sec.Data {
		live[k] = true
	}
	for k := range sec.StringData {
		live[k] = true
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || live[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			fmt.Printf("remove secret file %s/%s: %v\n", dir, e.Name(), err)
		}
	}
}

func (s *Server) removeSecretFiles(sec *corev1.Secret) {
	secretDir := s.secretBaseDir()
	if secretDir == "" {
		return
	}
	dir := filepath.Join(secretDir, sec.Namespace, sec.Name)
	if err := os.RemoveAll(dir); err != nil {
		fmt.Printf("remove secret dir %s: %v\n", dir, err)
	}
}

// resolveEnvFrom resolves a Pod's env references and returns a deep copy plus
// the path to a 0600 EnvironmentFile holding any Secret-derived values (empty
// string if none), and the command/args render metadata for Secret-derived
// variable references. Fails if a non-optional ConfigMap/Secret/key ref can't
// be resolved -- matching real Kubernetes, which refuses to start such a pod
// (CreateContainerConfigError) rather than silently running it with a blank
// value.
func (s *Server) resolveEnvFrom(pod *corev1.Pod) (*corev1.Pod, string, *quadlet.SecretArgsRender, error) {
	copied := pod.DeepCopy()
	facts := s.downwardEnvFactsForPod(copied)
	envFile, secretArgs, err := s.resolveWorkloadEnv(pod.Namespace, pod.Name, "spec", &copied.Spec, facts)
	if err != nil {
		return nil, "", nil, err
	}
	s.writeWorkloadProjectedVolumes(pod.Namespace, pod.Name, &copied.Spec, facts)
	return copied, envFile, secretArgs, nil
}

// resolvedJobEnv is resolveEnvFrom for a Job's pod template.
func (s *Server) resolvedJobEnv(job *batchv1.Job) (*batchv1.Job, string, *quadlet.SecretArgsRender, error) {
	resolved := job.DeepCopy()
	facts := downwardEnvFactsForJob(job)
	spec := &resolved.Spec.Template.Spec
	envFile, secretArgs, err := s.resolveWorkloadEnv(resolved.Namespace, quadlet.JobEnvBaseName(resolved.Name), "spec.template.spec", spec, facts)
	if err != nil {
		return nil, "", nil, err
	}
	s.writeWorkloadProjectedVolumes(resolved.Namespace, quadlet.JobEnvBaseName(resolved.Name), spec, facts)
	return resolved, envFile, secretArgs, nil
}

// resolvedCronJobEnv is resolveEnvFrom for a CronJob's pod template.
func (s *Server) resolvedCronJobEnv(cj *batchv1.CronJob) (*batchv1.CronJob, string, *quadlet.SecretArgsRender, error) {
	resolved := cj.DeepCopy()
	facts := downwardEnvFactsForCronJob(cj)
	spec := &resolved.Spec.JobTemplate.Spec.Template.Spec
	envFile, secretArgs, err := s.resolveWorkloadEnv(resolved.Namespace, quadlet.CronJobEnvBaseName(resolved.Name), "spec.jobTemplate.spec.template.spec", spec, facts)
	if err != nil {
		return nil, "", nil, err
	}
	s.writeWorkloadProjectedVolumes(resolved.Namespace, quadlet.CronJobEnvBaseName(resolved.Name), spec, facts)
	return resolved, envFile, secretArgs, nil
}

// podSpecUsesEnvSource reports whether a pod template reads a Secret or
// ConfigMap through env[].valueFrom or envFrom[]. Every container is checked
// because resolveWorkloadEnv resolves init containers as well as app
// containers into the rendered quadlet and EnvironmentFile.
func podSpecUsesEnvSource(spec *corev1.PodSpec, secretName, configMapName string) bool {
	for _, c := range quadlet.AllContainers(spec) {
		for _, env := range c.Env {
			if env.ValueFrom == nil {
				continue
			}
			if ref := env.ValueFrom.SecretKeyRef; ref != nil && secretName != "" && ref.Name == secretName {
				return true
			}
			if ref := env.ValueFrom.ConfigMapKeyRef; ref != nil && configMapName != "" && ref.Name == configMapName {
				return true
			}
		}
		for _, envFrom := range c.EnvFrom {
			if ref := envFrom.SecretRef; ref != nil && secretName != "" && ref.Name == secretName {
				return true
			}
			if ref := envFrom.ConfigMapRef; ref != nil && configMapName != "" && ref.Name == configMapName {
				return true
			}
		}
	}
	return false
}

// unlockAndRefreshCronJobs releases a Secret or ConfigMap lock and only then
// re-renders the CronJobs that read it and retries the Pods waiting for it.
// The object lock must be gone first because objlock.go orders CronJob before
// Secret and ConfigMap; the caller still holds the shared Namespace lock.
// unlock is idempotent, so the handler's deferred unlock remains a harmless
// second call on an error path.
func (s *Server) unlockAndRefreshCronJobs(unlock func(), ns, secretName, configMapName string) {
	unlock()
	s.refreshCronJobsUsingEnvSource(ns, secretName, configMapName)
	// A Pod whose non-optional env or volume reference was missing is stored
	// with a marker and no unit. Retry every waiting Pod in this namespace;
	// the pass re-reads each marker under its object lock, so a concurrent
	// sync-loop retry can never render the same Pod twice.
	s.retryPodsWaitingForConfigRefs(ns)
}

// refreshCronJobsUsingEnvSource re-renders every CronJob in ns whose pod
// template reads the named Secret or ConfigMap. Kubernetes resolves a Job
// pod's env when the pod is created, so the next timer run must see the new
// data; the CronJob's existing EnvironmentFile and .container quadlet are
// therefore rewritten through renderCronJobQuadlets, which never starts a run
// and leaves the timer state alone.
//
// The Secret and ConfigMap handlers call this only after releasing their own
// object lock. objlock.go orders Namespace -> Deployment -> Pod -> CronJob ->
// Job -> Service/PVC/ConfigMap/Secret; taking a CronJob lock while still
// holding a Secret or ConfigMap lock would invert that order. The callers keep
// the shared Namespace lock, and the CronJob is read again under its own lock
// because another request may have changed it in the meantime.
func (s *Server) refreshCronJobsUsingEnvSource(ns, secretName, configMapName string) {
	if s.config.QuadletDir == "" {
		return
	}
	var names []string
	for _, cj := range s.config.Store.CronJobs(ns) {
		if podSpecUsesEnvSource(&cj.Spec.JobTemplate.Spec.Template.Spec, secretName, configMapName) {
			names = append(names, cj.Name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		unlock := s.lockObject("CronJob", ns, name)
		cj, err := s.config.Store.GetCronJob(ns, name)
		if err == nil && podSpecUsesEnvSource(&cj.Spec.JobTemplate.Spec.Template.Spec, secretName, configMapName) {
			s.renderCronJobQuadlets(cj)
		}
		unlock()
	}
}

// resolvedEnvEntry is one final environment entry of a container after
// envFrom and valueFrom resolution and $(NAME) expansion.
type resolvedEnvEntry struct {
	name   string
	value  string
	secret bool
}

// resolveWorkloadEnv resolves every container's environment, expands env
// values in order, splits Secret-derived values out of the rendered container
// env into the 0600 env file, and builds the command/args render plan, writing
// the .args.env file when command or args reference a Secret-derived variable.
func (s *Server) resolveWorkloadEnv(ns, base, fieldPath string, spec *corev1.PodSpec, facts downwardEnvFacts) (string, *quadlet.SecretArgsRender, error) {
	builder := quadlet.NewArgPlanBuilder()
	var secretLines []resolvedEnvEntry
	groups := []struct {
		containers []corev1.Container
		init       bool
		field      string
	}{
		{spec.InitContainers, true, fieldPath + ".initContainers"},
		{spec.Containers, false, fieldPath + ".containers"},
	}
	for _, group := range groups {
		for ci := range group.containers {
			c := &group.containers[ci]
			entries, values, secret, err := s.resolveContainerEntries(ns, c, spec, facts)
			if err != nil {
				return "", nil, err
			}
			key := quadlet.ArgContainerKey(group.init, c.Name)
			if err := builder.PlanContainer(key, *c, values, secret, fmt.Sprintf("%s[%d]", group.field, ci)); err != nil {
				return "", nil, err
			}
			kept := make([]corev1.EnvVar, 0, len(entries))
			for _, entry := range entries {
				if entry.secret {
					secretLines = append(secretLines, entry)
					continue
				}
				kept = append(kept, corev1.EnvVar{Name: entry.name, Value: entry.value})
			}
			c.Env = kept
			c.EnvFrom = nil
		}
	}
	return s.writeEnvFile(ns, base, secretLines, builder)
}

// resolveContainerEntries resolves one container's envFrom and valueFrom
// references and expands literal env values in order. envFrom values come
// first, then each env entry; a value only sees envFrom variables and earlier
// env entries. valueFrom data is not expanded.
func (s *Server) resolveContainerEntries(ns string, c *corev1.Container, spec *corev1.PodSpec, facts downwardEnvFacts) ([]resolvedEnvEntry, map[string]string, map[string]bool, error) {
	var fromEntries []resolvedEnvEntry
	for _, ef := range c.EnvFrom {
		prefix := ef.Prefix
		if ef.ConfigMapRef != nil {
			cm, err := s.getConfigMap(ns, ef.ConfigMapRef.Name)
			if err != nil {
				if ef.ConfigMapRef.Optional != nil && *ef.ConfigMapRef.Optional {
					continue
				}
				return nil, nil, nil, fmt.Errorf("envFrom: configMapRef %s/%s not found", ns, ef.ConfigMapRef.Name)
			}
			keys := make([]string, 0, len(cm.Data))
			for k := range cm.Data {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fromEntries = append(fromEntries, resolvedEnvEntry{name: prefix + k, value: cm.Data[k]})
			}
		}
		if ef.SecretRef != nil {
			sec, err := s.config.Store.GetSecret(ns, ef.SecretRef.Name)
			if err != nil {
				if ef.SecretRef.Optional != nil && *ef.SecretRef.Optional {
					continue
				}
				return nil, nil, nil, fmt.Errorf("envFrom: secretRef %s/%s not found", ns, ef.SecretRef.Name)
			}
			dataKeys := make([]string, 0, len(sec.Data))
			for k := range sec.Data {
				dataKeys = append(dataKeys, k)
			}
			sort.Strings(dataKeys)
			for _, k := range dataKeys {
				fromEntries = append(fromEntries, resolvedEnvEntry{name: prefix + k, value: string(sec.Data[k]), secret: true})
			}
			stringKeys := make([]string, 0, len(sec.StringData))
			for k := range sec.StringData {
				stringKeys = append(stringKeys, k)
			}
			sort.Strings(stringKeys)
			for _, k := range stringKeys {
				fromEntries = append(fromEntries, resolvedEnvEntry{name: prefix + k, value: sec.StringData[k], secret: true})
			}
		}
	}

	values := make(map[string]string, len(fromEntries)+len(c.Env))
	secret := make(map[string]bool, len(fromEntries)+len(c.Env))
	for _, entry := range fromEntries {
		values[entry.name] = entry.value
		secret[entry.name] = entry.secret
	}

	var explicit []resolvedEnvEntry
	for ei := range c.Env {
		ev := &c.Env[ei]
		if ev.ValueFrom == nil {
			value, used := quadlet.ExpandTracked(ev.Value, func(name string) (string, bool) {
				v, ok := values[name]
				return v, ok
			})
			isSecret := false
			for _, name := range used {
				if secret[name] {
					isSecret = true
					break
				}
			}
			values[ev.Name] = value
			secret[ev.Name] = isSecret
			explicit = append(explicit, resolvedEnvEntry{name: ev.Name, value: value, secret: isSecret})
			continue
		}

		value := ""
		isSecret := false
		resolved := false
		optionalMissing := false
		if ref := ev.ValueFrom.ConfigMapKeyRef; ref != nil {
			cm, err := s.getConfigMap(ns, ref.Name)
			v, ok := "", false
			if err == nil {
				v, ok = cm.Data[ref.Key]
			}
			if !ok {
				if ref.Optional != nil && *ref.Optional {
					optionalMissing = true
				} else {
					return nil, nil, nil, fmt.Errorf("env %s: configMapKeyRef %s/%s key %q not found", ev.Name, ns, ref.Name, ref.Key)
				}
			} else {
				value = v
				resolved = true
			}
		}
		if ref := ev.ValueFrom.SecretKeyRef; ref != nil && !optionalMissing {
			sec, err := s.config.Store.GetSecret(ns, ref.Name)
			v, ok := "", false
			if err == nil {
				if bv, bok := sec.Data[ref.Key]; bok {
					v, ok = string(bv), true
				} else if sv, sok := sec.StringData[ref.Key]; sok {
					v, ok = sv, true
				}
			}
			if !ok {
				if ref.Optional != nil && *ref.Optional {
					optionalMissing = true
				} else {
					return nil, nil, nil, fmt.Errorf("env %s: secretKeyRef %s/%s key %q not found", ev.Name, ns, ref.Name, ref.Key)
				}
			} else {
				value = v
				isSecret = true
				resolved = true
			}
		}
		if ref := ev.ValueFrom.FieldRef; ref != nil && !optionalMissing {
			v, err := downwardFieldRefValue(facts, ref)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("env %s: %w", ev.Name, err)
			}
			value = v
			resolved = true
		}
		if ref := ev.ValueFrom.ResourceFieldRef; ref != nil && !optionalMissing {
			v, err := downwardResourceFieldRefValue(spec, c.Name, ref)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("env %s: %w", ev.Name, err)
			}
			value = v
			resolved = true
		}
		if optionalMissing && !resolved {
			explicit = append(explicit, resolvedEnvEntry{name: ev.Name, value: ev.Value})
			continue
		}
		values[ev.Name] = value
		secret[ev.Name] = isSecret
		explicit = append(explicit, resolvedEnvEntry{name: ev.Name, value: value, secret: isSecret})
	}

	explicitNames := make(map[string]bool, len(explicit))
	for _, entry := range explicit {
		explicitNames[entry.name] = true
	}
	entries := append([]resolvedEnvEntry(nil), explicit...)
	for _, entry := range fromEntries {
		if explicitNames[entry.name] {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, values, secret, nil
}

func quoteArgsEnvValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

// writeEnvFile splits any Secret-derived Env entries out of every container's
// Env, writes them as a 0600 systemd EnvironmentFile, and writes the 0600
// .args.env file when command or args reference a Secret-derived variable.
// Both files live in {secretDir}/{ns}/_env next to the per-secret files
// writeSecretFiles already writes at the same permissions -- unlike those,
// they don't otherwise land on disk anywhere, so without this they'd only
// ever have been emitted as Environment= lines in the quadlet .container file,
// which writeQuadletFile writes 0644. A single-container pod keeps exactly the
// old single-container behaviour; all members of a pod share the one file.
// Returns "" if there was nothing to split.
func (s *Server) writeEnvFile(ns, base string, secretLines []resolvedEnvEntry, builder *quadlet.ArgPlanBuilder) (string, *quadlet.SecretArgsRender, error) {
	argsEntries := builder.Entries()
	for _, line := range secretLines {
		if strings.ContainsAny(line.value, "\n\r\x00") {
			return "", nil, fmt.Errorf("env %s: secret value must not contain control characters", line.name)
		}
	}
	for _, entry := range argsEntries {
		if strings.ContainsAny(entry.Value, "\n\r\x00") {
			return "", nil, fmt.Errorf("env %s: secret value must not contain control characters", entry.Source)
		}
	}

	secretDir := s.secretBaseDir()
	if secretDir == "" {
		if len(secretLines) > 0 {
			return "", nil, fmt.Errorf("no secret directory configured, cannot write env file for %s/%s", ns, base)
		}
		if len(argsEntries) > 0 {
			return "", nil, fmt.Errorf("no secret directory configured, cannot write args env file for %s/%s", ns, base)
		}
		return "", nil, nil
	}

	dir := filepath.Join(secretDir, ns, "_env")
	argsPath := filepath.Join(dir, quadlet.ArgsEnvFileName(base))
	render := builder.Render()
	if len(secretLines) > 0 || len(argsEntries) > 0 {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", nil, fmt.Errorf("env dir %s: %w", dir, err)
		}
	}

	envFile := ""
	if len(secretLines) > 0 {
		var lines strings.Builder
		for _, line := range secretLines {
			lines.WriteString(line.name)
			lines.WriteByte('=')
			lines.WriteString(line.value)
			lines.WriteByte('\n')
		}
		path := filepath.Join(dir, quadlet.EnvFileName(base))
		if err := fsutil.WriteFileAtomic(path, []byte(lines.String()), 0600); err != nil {
			return "", nil, fmt.Errorf("write env file %s: %w", path, err)
		}
		envFile = path
	}

	if len(argsEntries) > 0 {
		var lines strings.Builder
		for _, entry := range argsEntries {
			lines.WriteString(entry.Name)
			lines.WriteString(`="`)
			lines.WriteString(quoteArgsEnvValue(entry.Value))
			lines.WriteString("\"\n")
		}
		if err := fsutil.WriteFileAtomic(argsPath, []byte(lines.String()), 0600); err != nil {
			return "", nil, fmt.Errorf("write args env file %s: %w", argsPath, err)
		}
		if render != nil {
			render.File = argsPath
		}
	} else {
		if err := os.Remove(argsPath); err != nil && !os.IsNotExist(err) {
			fmt.Printf("remove args env file %s: %v\n", argsPath, err)
		}
	}
	return envFile, render, nil
}

// envFilePath returns the Secret-derived EnvironmentFile of the workload whose
// generated pod-name base is base, or "" when no secrets directory is
// configured. The caller builds base with quadlet.EnvFileName's callers:
// pod.Name for a pod, quadlet.JobEnvBaseName and quadlet.CronJobEnvBaseName
// for those workloads.
func (s *Server) envFilePath(ns, base string) string {
	secretDir := s.secretBaseDir()
	if secretDir == "" {
		return ""
	}
	return filepath.Join(secretDir, ns, "_env", quadlet.EnvFileName(base))
}

// argsEnvFilePath returns the Secret-derived command/args EnvironmentFile of
// the workload whose generated pod-name base is base, or "" when no secrets
// directory is configured.
func (s *Server) argsEnvFilePath(ns, base string) string {
	secretDir := s.secretBaseDir()
	if secretDir == "" {
		return ""
	}
	return filepath.Join(secretDir, ns, "_env", quadlet.ArgsEnvFileName(base))
}

// removeEnvFile deletes a deleted workload's Secret-derived EnvironmentFile.
// It is best effort, like the quadlet removal around it: the object is already
// gone from the store, so a leftover file is only disk clutter, and the doctor
// env-file check reports one that remains. Never removes a running workload's
// file: every caller runs on a delete or scale-down path.
func (s *Server) removeEnvFile(ns, base string) {
	for _, path := range []string{s.envFilePath(ns, base), s.argsEnvFilePath(ns, base)} {
		if path == "" {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Printf("remove env file %s: %v\n", path, err)
		}
	}
}

// backendTarget is one pod/container port a Service selector resolves to.
// Both the Ingress URL renderer and the IngressRouteTCP address renderer use
// it so the two resolve Service ports, targetPorts and pods identically.
type backendTarget struct {
	podName       string
	hostNetwork   bool
	containerPort int32
	hostIP        string
	hostPort      int32
}

// serviceBackendTargets resolves one Service port (number or name) to its
// targetPort and the selected pods' container ports, in the spirit of k8s
// Endpoints. Terminal pods are skipped. hostNetwork pods carry their hostPort
// (0 when nothing is published); every other pod carries the container port.
func (s *Server) serviceBackendTargets(ns, svcName string, svcPort int32, portName string) []backendTarget {
	svc, err := s.config.Store.GetService(ns, svcName)
	if err != nil {
		return nil
	}
	// An ExternalName Service has no endpoints in this cluster; its
	// external name is resolved by the Traefik renderer instead. Ignore a
	// selector left on the object rather than selecting pods through it.
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return nil
	}

	// Which ServicePort (and thus targetPort) the ingress refers to.
	// targetPort may be numeric or a container-port name; resolve both.
	targetNum := svcPort
	targetName := ""
	for _, p := range svc.Spec.Ports {
		if (svcPort != 0 && p.Port == svcPort) || (portName != "" && p.Name == portName) {
			if p.TargetPort.Type == intstr.String {
				targetName = p.TargetPort.StrVal
			} else if v := p.TargetPort.IntValue(); v != 0 {
				targetNum = int32(v)
			}
			break
		}
	}

	var targets []backendTarget
	for _, pod := range s.config.Store.Pods(ns) {
		if !matchesEqualitySelector(pod.Labels, svc.Spec.Selector) {
			continue
		}
		// As Kubernetes Endpoints: only a Running pod with Ready=True is a
		// backend. A terminal pod, a pod whose container exited and is
		// waiting to restart (CrashLoopBackOff) and a pod not yet ready
		// leave the rotation, the same rule the Service DNAT uses.
		if !svcnet.PodReady(pod) {
			continue
		}
		for _, c := range pod.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.ContainerPort != targetNum && cp.Name != targetName {
					continue
				}
				targets = append(targets, backendTarget{
					podName:       pod.Name,
					hostNetwork:   pod.Spec.HostNetwork,
					containerPort: cp.ContainerPort,
					hostIP:        cp.HostIP,
					hostPort:      cp.HostPort,
				})
				// A pod lists each container port once; stop at the first
				// matching entry for this container.
				break
			}
		}
	}
	return targets
}

// ingressBackendServers resolves the backend URLs for one ingress path: the
// Service's selector -> matching pods -> one URL per pod, in the spirit of
// k8s Endpoints. A pod with an explicit hostPort is dialed on the host (that
// is an intentional publish); all other non-hostNetwork pods are dialed by
// their cluster DNS name, <pod>.<ns>:<containerPort>, which resolves on every
// namespace network Traefik is attached to (no host publish involved).
//
// A Service of type ExternalName has no pods to resolve: it yields exactly
// one URL, <scheme>://<externalName>:<port>, and Traefik performs the DNS
// lookup itself. The serversscheme annotation selects http, https or h2c for
// both kinds of backend.
//
// hostNetwork without a hostPort is dialed like its k8s endpoint (node
// address : containerPort) at hostNetworkBackendAddress, the address the
// Service network uses for hostNetwork backends.
//
// Returns nil when there is no such Service, when no pod yields an address,
// or when an ExternalName Service has no resolvable port; callers fall back
// to the ingress-declared port only for selector-based Services.
func (s *Server) ingressBackendServers(ns, svcName string, svcPort int32, portName string) []string {
	scheme := "http"
	if svc, err := s.config.Store.GetService(ns, svcName); err == nil {
		scheme = serviceServersScheme(svc.Annotations)
		if svc.Spec.Type == corev1.ServiceTypeExternalName {
			url, ok := externalNameBackendURL(svc, scheme, svcPort, portName)
			if !ok {
				return nil
			}
			return []string{url}
		}
	}

	var servers []string
	for _, target := range s.serviceBackendTargets(ns, svcName, svcPort, portName) {
		// Traefik is a container on the namespace networks, so a pod on those
		// networks is dialed by name like a k8s endpoint (pod address, never
		// the hostPort): a hostPort is an extra publish, and a loopback hostIP
		// would be Traefik's own loopback (tic-090e). Only a hostNetwork pod
		// is reached through the host.
		switch {
		case !target.hostNetwork:
			servers = append(servers, fmt.Sprintf("%s://%s.%s:%d", scheme, target.podName, ns, target.containerPort))
		default:
			if addr := s.hostNetworkTargetAddress(target); addr != "" {
				servers = append(servers, scheme+"://"+addr)
			}
		}
	}
	return servers
}

// externalNameBackendURL builds the single backend URL for an ExternalName
// Service. The port is the Ingress-declared number, or, when the Ingress
// names the port, the matching spec.ports[].port. The second result is false
// when the Service has no usable externalName or the named port does not
// resolve, so the caller can skip the path instead of dialing anything else.
func externalNameBackendURL(svc *corev1.Service, scheme string, svcPort int32, portName string) (string, bool) {
	addr, ok := externalNameBackendAddress(svc, svcPort, portName)
	if !ok {
		return "", false
	}
	return scheme + "://" + addr, true
}

// externalNameBackendAddress is externalNameBackendURL without the scheme:
// host:port for a TCP backend (IngressRouteTCP).
func externalNameBackendAddress(svc *corev1.Service, svcPort int32, portName string) (string, bool) {
	if err := validateExternalName(svc.Spec.ExternalName); err != nil {
		return "", false
	}
	port := svcPort
	if portName != "" {
		port = 0
		for _, p := range svc.Spec.Ports {
			if p.Name == portName {
				port = p.Port
				break
			}
		}
	}
	if port < 1 || port > 65535 {
		return "", false
	}
	// net.JoinHostPort brackets an IPv6 literal and leaves a DNS name alone.
	return net.JoinHostPort(svc.Spec.ExternalName, strconv.Itoa(int(port))), true
}

// externalNameService reports whether the backend Service exists and is of
// type ExternalName. Such a backend never uses the localhost fallback.
func (s *Server) externalNameService(ns, svcName string) bool {
	svc, err := s.config.Store.GetService(ns, svcName)
	return err == nil && svc.Spec.Type == corev1.ServiceTypeExternalName
}

// backendServiceAnnotations returns the annotations of the Ingress backend
// Service, or nil when it does not exist.
func (s *Server) backendServiceAnnotations(ns, svcName string) map[string]string {
	svc, err := s.config.Store.GetService(ns, svcName)
	if err != nil {
		return nil
	}
	return svc.Annotations
}

// backendHostPort is the address an on-host Traefik dials for a published
// port. A pod that pins its publish to one address (hostIP) is only listening
// there, so that address is the backend: this is what lets a service own a
// loopback IP such as 127.25.0.1 and keep its real port, the cheap in-kernel
// equivalent of a ClusterIP. An unset or wildcard hostIP binds every
// interface, so loopback reaches it.
func backendHostPort(hostIP string, port int32) string {
	ip := net.ParseIP(hostIP)
	if ip == nil || ip.IsUnspecified() {
		hostIP = "127.0.0.1"
	}
	return net.JoinHostPort(hostIP, strconv.Itoa(int(port)))
}

// regenerateIngressConfigs rewrites the Traefik dynamic config for every
// Ingress, IngressRouteTCP, Middleware and TLSOption in a namespace. Called
// whenever pod or Service churn can change the backend set a selector resolves
// to (pod create/delete, deployment scale/redeploy, Service
// create/update/delete) so the servers list tracks reality the way Endpoints
// do. Middleware forwardAuth addresses resolve through the same backends.
// TLSOption files have no backends but are cheap to refresh and unchanged
// files are not rewritten.
func (s *Server) regenerateIngressConfigs(ns string) {
	if s.config.TraefikDir == "" {
		return
	}
	for _, ing := range s.config.Store.Ingresses(ns) {
		s.generateTraefikConfig(ing)
	}
	// TCP files have backends too, so they follow the same pod/Service churn.
	s.regenerateTCPConfigs(ns)
	s.regenerateMiddlewareConfigs(ns)
	s.regenerateTLSOptionConfigs(ns)
}

// --- collection delete (deletecollection) ---
//
// Discovery advertises deletecollection for every resource, and kubectl
// uses it for `kubectl delete pods --all`. These helpers give each DELETE
// handler a single-object cleanup routine reused by the collection path.

// deleteCollection deletes every name listFn returns via delFn and answers
// with one Success Status. Errors on individual objects are logged and
// skipped — a collection delete is best-effort like real k8s.
func (s *Server) deleteCollection(w http.ResponseWriter, listFn func() []string, delFn func(name string) error) {
	names := listFn()
	// The store hands objects back in map order. Deleting in name order keeps
	// cleanup (and the tests observing it) reproducible.
	sort.Strings(names)
	deleted := 0
	for _, n := range names {
		if err := delFn(n); err != nil {
			fmt.Printf("deletecollection %s: %v\n", n, err)
			continue
		}
		deleted++
	}
	encode(w, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   "Success",
		Message:  fmt.Sprintf("deleted %d object(s)", deleted),
	}, http.StatusOK)
}

// deleteObjectByName takes the object's write lock and runs del, which is the
// kind-specific delete. Single-object DELETE handlers and every
// deleteCollection callback use it, so an item is locked exactly once per
// request. The caller holds the shared Namespace lock.
func (s *Server) deleteObjectByName(kind, ns, name string, del func(ns, name string) error) error {
	unlock := s.lockObject(kind, ns, name)
	defer unlock()
	return del(ns, name)
}

func (s *Server) deletePodByName(ns, name string) error {
	return s.deletePodByNameWithGrace(ns, name, nil)
}

func (s *Server) deletePodByNameWithGrace(ns, name string, grace *int64) error {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return err
	}
	s.cancelImagePull(imagePullPodKey(ns, name))
	if grace != nil {
		s.stopPodContainers(ns, name, &pod.Spec, *grace)
	}
	s.stopPodUnit(pod)
	s.removePodSockets(ns, name)
	s.removePodQuadlet(pod)
	if err := s.config.Store.DeletePod(ns, name); err != nil {
		return deleteStoreError("pod", name, err)
	}
	s.stopOrphanedPVCVolumeUnits(ns, pod.Spec)
	if !podSharesWorkloadEmptyDir(pod) {
		s.removeEmptyDirVolumes(quadlet.EmptyDirVolumeNames(pod))
	}
	s.regenerateIngressConfigs(ns)
	s.svcProxyChanged()
	return nil
}

// podAppContainerNames returns the Podman container names of the pod's app
// containers, including native sidecars. Plain init containers and ephemeral
// containers are not included.
func podAppContainerNames(ns, name string, spec *corev1.PodSpec) []string {
	if spec == nil || len(spec.Containers) == 0 {
		return nil
	}
	// A container with a preStop hook is left to its unit's stop: the hook
	// runs in the unit's ExecStop and must come before SIGTERM, which an
	// earlier podman stop would send first. It stops with the pod's own grace
	// period.
	if !quadlet.IsPodShape(spec) {
		if quadlet.HasPreStop(spec.Containers[0]) {
			return nil
		}
		return []string{names.Host(names.KindPodContainer, ns, name, "")}
	}
	containers := make([]string, 0, len(spec.Containers)+len(spec.InitContainers))
	for _, c := range spec.Containers {
		if !quadlet.HasPreStop(c) {
			containers = append(containers, names.Host(names.KindPodContainer, ns, name, c.Name))
		}
	}
	for _, c := range spec.InitContainers {
		if quadlet.IsNativeSidecar(c) && !quadlet.HasPreStop(c) {
			containers = append(containers, names.Host(names.KindPodContainer, ns, name, c.Name))
		}
	}
	return containers
}

// stopPodContainers stops every app container of the pod in parallel with an
// explicit podman stop timeout. Each call is bounded by timeout + 15 seconds.
func (s *Server) stopPodContainers(ns, name string, spec *corev1.PodSpec, timeout int64) {
	containers := podAppContainerNames(ns, name, spec)
	var wg sync.WaitGroup
	for _, container := range containers {
		wg.Add(1)
		go func(container string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout+15)*time.Second)
			defer cancel()
			if err := stopContainerHook(ctx, container, timeout); err != nil {
				fmt.Printf("stop container %s: %v\n", container, err)
			}
		}(container)
	}
	wg.Wait()
}

// deletePodForAPI is the Pod DELETE handler's delete. It takes the Pod lock
// and, for a Deployment replica, the Deployment lock first (see the lock order
// in objlock.go), then runs deletePodByNameForAPI. Both locks are taken here
// so an internal call can never re-lock an object the handler already holds.
func (s *Server) deletePodForAPI(ns, name string, grace *int64) (*corev1.Pod, error) {
	unlockPod := s.lockObject("Pod", ns, name)
	defer unlockPod()

	// Read only to decide whether a Deployment lock is needed. A Deployment
	// instance pod names its Deployment in its OwnerReference, and the
	// Deployment write that creates it holds that Deployment's lock, so the
	// only way this pre-read misses is that the pod is created afterwards (in
	// which case this DELETE answers NotFound, as for any absent object).
	if pod, err := s.config.Store.GetPod(ns, name); err == nil {
		if depName, _, ok := quadlet.DeploymentReplica(pod); ok {
			unlockPod()
			unlockDep := s.lockObject("Deployment", ns, depName)
			defer unlockDep()
			unlockPod = s.lockObject("Pod", ns, name)
			defer unlockPod()
		}
	}
	return s.deletePodByNameForAPI(ns, name, grace)
}

// deletePodByNameForAPI is the Pod DELETE handler's delete. Unlike
// deletePodByName it replaces a deleted Deployment replica in the same
// request: q8s has no ReplicaSet controller that would bring it back. Internal
// deletes (Deployment delete, scale-down, namespace delete, rollout) keep
// using deletePodByName and never recreate anything.
func (s *Server) deletePodByNameForAPI(ns, name string, grace *int64) (*corev1.Pod, error) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		return nil, err
	}
	if err := s.deletePodByNameWithGrace(ns, name, grace); err != nil {
		return nil, err
	}
	s.recreateDeploymentReplica(pod)
	return pod, nil
}

// deletedPodResponse is the body of a pod DELETE: a copy of the deleted pod
// with deletionTimestamp set, as the Kubernetes API server returns it.
func deletedPodResponse(pod *corev1.Pod) *corev1.Pod {
	out := pod.DeepCopy()
	out.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
	if out.DeletionTimestamp == nil {
		now := metav1.Now()
		out.DeletionTimestamp = &now
	}
	return out
}

// recreateDeploymentReplica replaces a Deployment replica pod deleted through
// the API. It does nothing for a bare pod, a Job or CronJob run, a pod whose
// Deployment no longer exists, or an index the Deployment no longer wants.
// The delete already succeeded, so a failed recreate is only logged by the
// deploy path; the replica stays missing until the next Deployment write.
func (s *Server) recreateDeploymentReplica(pod *corev1.Pod) {
	deploymentName, index, ok := quadlet.DeploymentReplica(pod)
	if !ok {
		return
	}
	dep, err := s.config.Store.GetDeployment(pod.Namespace, deploymentName)
	if err != nil {
		return
	}
	if index >= deploymentReplicas(dep) {
		return
	}
	depUID := dep.UID
	// Restart, not start: the deleted pod's plain init container units are
	// Type=oneshot with RemainAfterExit=yes and may still be active when the
	// replica is recreated. Starting an already active oneshot unit is a
	// no-op, so the recreated pod would keep the previous pod's init run (and
	// skip the init work) until the next full restart. A recreated pod reruns
	// its init containers, as in Kubernetes. The deleted pod's units are
	// still stopping when the DELETE returns from podman pod rm; restarting
	// a member while the .pod service tears the infra container down fails
	// with "pod has no infra container" and loops, so wait for them first.
	if quadlet.IsPodShape(&pod.Spec) {
		s.waitUnitsStopped(podInstanceUnits(pod.Namespace, pod.Name, &pod.Spec), recreateStopWait)
	}
	dep, err = s.config.Store.GetDeployment(pod.Namespace, deploymentName)
	if err != nil || dep.UID != depUID || index >= deploymentReplicas(dep) {
		return
	}
	s.redeployDeploymentInstanceQuadlet(dep, index)
	s.regenerateIngressConfigs(dep.Namespace)
}

// recreateStopWait bounds how long a recreated replica waits for the deleted
// pod's units to stop.
var recreateStopWait = 30 * time.Second

// replaceStopWait bounds how long a replaced Deployment instance waits for the
// units of the pod it replaces to stop.
var replaceStopWait = 30 * time.Second

// waitUnitsStopped polls until none of units is active, activating,
// deactivating or reloading, or until timeout. Without a systemd manager it
// returns at once.
func (s *Server) waitUnitsStopped(units []string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		busy := ""
		for _, u := range units {
			st, err := s.unitState(u)
			if err != nil || st == nil {
				continue
			}
			switch st.Active {
			case "active", "activating", "deactivating", "reloading":
				busy = u
			}
			if busy != "" {
				break
			}
		}
		if busy == "" {
			return
		}
		if time.Now().After(deadline) {
			fmt.Printf("recreate: %s still %s after %s, restarting anyway\n", busy, "busy", timeout)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (s *Server) deleteServiceByName(ns, name string) error {
	svc, _ := s.config.Store.GetService(ns, name)
	if err := s.config.Store.DeleteService(ns, name); err != nil {
		return err
	}
	if svc != nil {
		s.removeLegacyServiceSockets(svc)
	}
	s.rerenderHostNetworkPods(ns)
	s.regenerateIngressConfigs(ns)
	s.serviceNetworkChanged(ns)
	return nil
}

func (s *Server) deletePVCByName(ns, name string) error {
	pvc, err := s.config.Store.GetPVC(ns, name)
	if err != nil {
		return err
	}
	// A repeated DELETE of a Terminating claim is a no-op: the finish pass
	// owns the real delete once the last user is gone.
	if pvc.DeletionTimestamp != nil {
		return nil
	}
	if kind, user, used := s.pvcClaimUser(ns, name); used {
		// Protect the claim the way Kubernetes does: mark it Terminating and
		// keep the finalizer, the volume unit and the .volume file. The finish
		// pass deletes it when the last user is gone.
		fmt.Printf("mark persistentvolumeclaim %s/%s terminating: %s/%s uses it\n",
			ns, name, kind, user)
		terminating := pvc.DeepCopy()
		now := metav1.Now()
		terminating.DeletionTimestamp = &now
		addPVCFinalizer(terminating, pvcProtectionFinalizer)
		if _, err := s.config.Store.UpdatePVC(terminating); err != nil {
			return err
		}
		return nil
	}
	return s.deletePVCAndVolume(pvc)
}

func (s *Server) deleteConfigMapByName(ns, name string) error {
	cm, _ := s.config.Store.GetConfigMap(ns, name)
	if err := s.config.Store.DeleteConfigMap(ns, name); err != nil {
		return err
	}
	if cm != nil {
		s.removeConfigMapFiles(cm)
	}
	return nil
}

func (s *Server) deleteSecretByName(ns, name string) error {
	sec, _ := s.config.Store.GetSecret(ns, name)
	if err := s.config.Store.DeleteSecret(ns, name); err != nil {
		return err
	}
	if sec != nil {
		s.removeSecretFiles(sec)
	}
	// A TLSOption clientAuth that referenced the Secret must fail closed now:
	// regenerate it with the Secret gone rather than leave a stale CA in the
	// Traefik file.
	s.regenerateClientAuthTLSOptions(ns, name)
	// A basicAuth Middleware that referenced the Secret must fail closed too.
	s.regenerateBasicAuthMiddlewares(ns, name)
	return nil
}

func (s *Server) deleteDeploymentByName(ns, name string) error {
	dep, err := s.config.Store.GetDeployment(ns, name)
	if err != nil {
		return err
	}
	s.cancelImagePullsForDeployment(dep)
	// Compute the per-replica volume names before the pods leave the store:
	// an instance at an index outside spec.replicas must not leave its
	// volume behind either.
	replicaVolumes := s.deploymentEmptyDirVolumes(dep)
	s.stopDeploymentUnits(dep)
	s.removeDeploymentQuadlets(dep)
	podNames := s.deleteDeploymentPods(dep)
	if err := s.config.Store.DeleteDeploymentWithPods(ns, name, podNames); err != nil {
		return deleteStoreError("deployment", name, err)
	}
	s.stopOrphanedPVCVolumeUnits(ns, dep.Spec.Template.Spec)
	s.removeEmptyDirVolumes(replicaVolumes)
	s.regenerateIngressConfigs(dep.Namespace)
	s.svcProxyChanged()
	return nil
}

func (s *Server) deleteJobByName(ns, name string) error {
	job, err := s.config.Store.GetJob(ns, name)
	if err != nil {
		return err
	}
	s.cancelImagePull(imagePullJobKey(ns, name))
	s.stopJobUnit(job)
	s.removeJobQuadlet(job)
	if err := s.config.Store.DeleteJob(ns, name); err != nil {
		return deleteStoreError("job", name, err)
	}
	s.stopOrphanedPVCVolumeUnits(ns, job.Spec.Template.Spec)
	s.removeEmptyDirVolumes(quadlet.EmptyDirVolumeNamesForSpec(job.Namespace, job.Name, &job.Spec.Template.Spec))
	return nil
}

func (s *Server) deleteCronJobByName(ns, name string) error {
	cj, err := s.config.Store.GetCronJob(ns, name)
	if err != nil {
		return err
	}
	s.cancelImagePull(imagePullCronJobKey(ns, name))
	s.removeCronJobQuadlets(cj)
	if err := s.config.Store.DeleteCronJob(ns, name); err != nil {
		return deleteStoreError("cronjob", name, err)
	}
	s.stopOrphanedPVCVolumeUnits(ns, cj.Spec.JobTemplate.Spec.Template.Spec)
	s.removeEmptyDirVolumes(quadlet.EmptyDirVolumeNamesForSpec(cj.Namespace, cj.Name, &cj.Spec.JobTemplate.Spec.Template.Spec))
	return nil
}

func (s *Server) deleteIngressByName(ns, name string) error {
	if err := s.config.Store.DeleteIngress(ns, name); err != nil {
		return err
	}
	s.removeTraefikConfig(ns, name)
	return nil
}

// podWaitingReason is the waiting reason of a pod's container for log
// errors, ContainerCreating when the status has none.
func podWaitingReason(pod *corev1.Pod, container string) string {
	for _, cs := range append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if cs.Name == container && cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			return cs.State.Waiting.Reason
		}
	}
	return "ContainerCreating"
}

// preStopStopWaitCap bounds how long a delete waits for one preStop unit when
// its file carries no TimeoutStopSec line.
const preStopStopWaitCap = 2 * time.Minute

// waitForPreStopUnits waits for the preStop container units among paths;
// see waitForPreStopUnit.
func (s *Server) waitForPreStopUnits(paths []string) {
	for _, p := range paths {
		if strings.HasSuffix(p, ".container") {
			s.waitForPreStopUnit(strings.TrimSuffix(filepath.Base(p), ".container") + ".service")
		}
	}
}

// waitForPreStopUnit waits until a container unit whose file runs a preStop
// hook has stopped. Delete paths stop units without waiting and then force
// remove the container or the unit file; either one cuts the stop short (a
// daemon-reload drops the remaining ExecStop commands, "current command
// vanished from the unit file"), so the preStop hook would never run. Units
// without preStop return at once.
func (s *Server) waitForPreStopUnit(unit string) {
	mgr := s.config.Manager
	if mgr == nil || s.config.QuadletDir == "" {
		return
	}
	content, err := os.ReadFile(filepath.Join(s.config.QuadletDir, strings.TrimSuffix(unit, ".service")+".container"))
	if err != nil || !strings.Contains(string(content), " hook prestop\n") {
		return
	}
	wait := preStopStopWaitCap
	for _, line := range strings.Split(string(content), "\n") {
		if v, ok := strings.CutPrefix(line, "TimeoutStopSec="); ok {
			if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
				wait = time.Duration(secs)*time.Second + 5*time.Second
			}
		}
	}
	// A stop job that was just queued may still show "active" for a moment;
	// a unit nobody is stopping stays active, so only a short grace is given
	// before the stop must have begun.
	start := time.Now()
	deadline := start.Add(wait)
	for time.Now().Before(deadline) {
		state, err := mgr.UnitState(unit)
		if err != nil || state == nil {
			return
		}
		if state.Active == "active" && time.Since(start) > 2*time.Second {
			return
		}
		if state.Active != "active" && state.Active != "deactivating" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// ingressPathRule returns the Traefik path matcher for one Ingress path.
// pathType Exact becomes Path(`p`), also for "/": dropping it would turn an
// exact "/" into a catch-all for the whole host. Prefix and
// ImplementationSpecific become PathPrefix(`p`), as in Traefik's own
// Kubernetes Ingress provider; "/" (or no path) needs no matcher there.
// Named deviation: PathPrefix matches by string, so Prefix "/foo" also
// matches "/foobar", where Kubernetes matches whole path elements only.
func ingressPathRule(path networkingv1.HTTPIngressPath) string {
	p := path.Path
	if path.PathType != nil && *path.PathType == networkingv1.PathTypeExact {
		if p == "" {
			p = "/"
		}
		return fmt.Sprintf("Path(`%s`)", p)
	}
	if p == "" || p == "/" {
		return ""
	}
	return fmt.Sprintf("PathPrefix(`%s`)", p)
}

// podLogsSince returns the start of a pod log request from sinceSeconds or
// sinceTime (RFC 3339), the same parameters the journal path reads. Zero
// means from the container start.
func podLogsSince(q url.Values, now time.Time) time.Time {
	if since := q.Get("sinceSeconds"); since != "" {
		if n, err := strconv.ParseInt(since, 10, 64); err == nil && n > 0 {
			return now.Add(-time.Duration(n) * time.Second)
		}
	}
	if since := q.Get("sinceTime"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			return t
		}
	}
	return time.Time{}
}
