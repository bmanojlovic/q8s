package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/traefik"
)

// OwnerResolver answers whether an owner kind that q8s does not store exists.
// It is the extension point for the custom resource store: the GC asks the
// built-in store first and only then the resolvers. A resolver must return
// known=false for kinds it cannot answer for; the GC keeps the dependent in
// that case because Kubernetes would wait for discovery instead of deleting.
type OwnerResolver func(apiVersion, kind, namespace, name string, uid types.UID) (known, exists bool)

// gcGracePeriod is how long a newly created dependent must wait for its owner
// to appear before a single missing-owner observation is enough to collect it.
const gcGracePeriod = 10 * time.Second

// gcState is the server's garbage collection state. pass serializes passes;
// mu guards the absent-owner set and the resolvers, which can be changed
// while a pass is running.
type gcState struct {
	pass      sync.Mutex
	mu        sync.Mutex
	absent    map[string]bool
	resolvers []OwnerResolver
}

// AddOwnerResolver registers a resolver for owner kinds outside q8s's store.
// Resolvers are tried in registration order; the first one that reports
// known=true decides. A nil resolver is ignored.
func (s *Server) AddOwnerResolver(resolver OwnerResolver) {
	if resolver == nil {
		return
	}
	s.gc.mu.Lock()
	defer s.gc.mu.Unlock()
	s.gc.resolvers = append(s.gc.resolvers, resolver)
}

// gcObject is the metadata the GC needs from one stored object.
type gcObject struct {
	kind              string
	namespace         string
	name              string
	uid               types.UID
	creationTimestamp metav1.Time
	ownerReferences   []metav1.OwnerReference
}

func gcObjectFrom(kind string, clusterScoped bool, obj metav1.Object) gcObject {
	namespace := obj.GetNamespace()
	if clusterScoped {
		namespace = ""
	}
	return gcObject{
		kind:              kind,
		namespace:         namespace,
		name:              obj.GetName(),
		uid:               obj.GetUID(),
		creationTimestamp: obj.GetCreationTimestamp(),
		ownerReferences:   append([]metav1.OwnerReference(nil), obj.GetOwnerReferences()...),
	}
}

// gcKind describes one stored kind for list/get/delete and owner-reference
// updates. delete does not take an object lock; the GC and the API handlers
// take it around the call, so an object is never deleted twice concurrently.
type gcKind struct {
	kind          string
	dependent     bool
	clusterScoped bool
	all           func() []gcObject
	get           func(ns, name string) (gcObject, bool)
	delete        func(ns, name string) error
	// setOwnerReferences replaces metadata.ownerReferences. It is nil for
	// kinds that cannot be dependents.
	setOwnerReferences func(ns, name string, refs []metav1.OwnerReference) error
}

func gcKindFor[T any, PT interface {
	*T
	metav1.Object
}](
	kind string,
	dependent, clusterScoped bool,
	all func() []PT,
	get func(ns, name string) (PT, error),
	update func(PT) error,
	del func(ns, name string) error,
) gcKind {
	k := gcKind{
		kind:          kind,
		dependent:     dependent,
		clusterScoped: clusterScoped,
		all: func() []gcObject {
			items := all()
			out := make([]gcObject, 0, len(items))
			for _, item := range items {
				out = append(out, gcObjectFrom(kind, clusterScoped, item))
			}
			return out
		},
		get: func(ns, name string) (gcObject, bool) {
			item, err := get(ns, name)
			if err != nil {
				return gcObject{}, false
			}
			return gcObjectFrom(kind, clusterScoped, item), true
		},
		delete: del,
	}
	if update != nil {
		k.setOwnerReferences = func(ns, name string, refs []metav1.OwnerReference) error {
			item, err := get(ns, name)
			if err != nil {
				return err
			}
			item.SetOwnerReferences(refs)
			return update(item)
		}
	}
	return k
}

// gcKinds returns the stored kinds the GC reads. Every kind except Namespace,
// ClusterRole and ClusterRoleBinding can be a dependent; all of them can be
// owners, so a reference to an object q8s stores resolves without a resolver.
func (s *Server) gcKinds() []gcKind {
	st := s.config.Store
	return []gcKind{
		gcKindFor("Deployment", true, false,
			st.AllDeployments, st.GetDeployment,
			func(o *appsv1.Deployment) error { _, err := st.UpdateDeployment(o); return err },
			s.deleteDeploymentByName),
		gcKindFor("Job", true, false,
			st.AllJobs, st.GetJob,
			func(o *batchv1.Job) error { _, err := st.UpdateJob(o); return err },
			s.deleteJobByName),
		gcKindFor("CronJob", true, false,
			st.AllCronJobs, st.GetCronJob,
			func(o *batchv1.CronJob) error { _, err := st.UpdateCronJob(o); return err },
			s.deleteCronJobByName),
		gcKindFor("Service", true, false,
			st.AllServices, st.GetService,
			func(o *corev1.Service) error { _, err := st.UpdateService(o); return err },
			s.deleteServiceByName),
		gcKindFor("ConfigMap", true, false,
			st.AllConfigMaps, st.GetConfigMap,
			func(o *corev1.ConfigMap) error { _, err := st.UpdateConfigMap(o); return err },
			s.deleteConfigMapByName),
		gcKindFor("Secret", true, false,
			st.AllSecrets, st.GetSecret,
			func(o *corev1.Secret) error { _, err := st.UpdateSecret(o); return err },
			s.deleteSecretByName),
		gcKindFor("ServiceAccount", true, false,
			st.AllServiceAccounts, st.GetServiceAccount,
			func(o *corev1.ServiceAccount) error { _, err := st.UpdateServiceAccount(o); return err },
			st.DeleteServiceAccount),
		gcKindFor("PersistentVolumeClaim", true, false,
			st.AllPVCs, st.GetPVC,
			func(o *corev1.PersistentVolumeClaim) error { _, err := st.UpdatePVC(o); return err },
			s.deletePVCByName),
		gcKindFor("Ingress", true, false,
			st.AllIngresses, st.GetIngress,
			func(o *networkingv1.Ingress) error { _, err := st.UpdateIngress(o); return err },
			s.deleteIngressByName),
		gcKindFor("Middleware", true, false,
			st.AllMiddlewares, st.GetMiddleware,
			func(o *traefik.Middleware) error { _, err := st.UpdateMiddleware(o); return err },
			s.deleteMiddlewareByName),
		gcKindFor("TLSOption", true, false,
			st.AllTLSOptions, st.GetTLSOption,
			func(o *traefik.TLSOption) error { _, err := st.UpdateTLSOption(o); return err },
			s.deleteTLSOptionByName),
		gcKindFor("IngressRouteTCP", true, false,
			st.AllIngressRouteTCPs, st.GetIngressRouteTCP,
			func(o *traefik.IngressRouteTCP) error { _, err := st.UpdateIngressRouteTCP(o); return err },
			s.deleteIngressRouteTCPByName),
		gcKindFor("Pod", true, false,
			st.AllPods, st.GetPod,
			func(o *corev1.Pod) error { _, err := st.UpdatePod(o); return err },
			s.deletePodByName),
		gcKindFor("Role", true, false,
			st.AllRoles, st.GetRole,
			func(o *rbacv1.Role) error { _, err := st.UpdateRole(o); return err },
			st.DeleteRole),
		gcKindFor("RoleBinding", true, false,
			st.AllRoleBindings, st.GetRoleBinding,
			func(o *rbacv1.RoleBinding) error { _, err := st.UpdateRoleBinding(o); return err },
			st.DeleteRoleBinding),
		gcKindFor("Namespace", false, true,
			st.Namespaces,
			func(_ string, name string) (*corev1.Namespace, error) { return st.GetNamespace(name) },
			nil, nil),
		gcKindFor("ClusterRole", false, true,
			st.AllClusterRoles,
			func(_ string, name string) (*rbacv1.ClusterRole, error) { return st.GetClusterRole(name) },
			nil, nil),
		gcKindFor("ClusterRoleBinding", false, true,
			st.AllClusterRoleBindings,
			func(_ string, name string) (*rbacv1.ClusterRoleBinding, error) { return st.GetClusterRoleBinding(name) },
			nil, nil),
	}
}

// CollectGarbage runs one garbage collection pass. A pass already in flight
// makes this call a no-op, so a slow delete never stacks up behind the sync
// loop.
func (s *Server) CollectGarbage(ctx context.Context) {
	if !s.gc.pass.TryLock() {
		return
	}
	defer s.gc.pass.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	s.collectGarbageAt(ctx, time.Now())
}

// collectGarbageAt is CollectGarbage with an injected clock, for tests.
func (s *Server) collectGarbageAt(ctx context.Context, now time.Time) {
	kinds := s.gcKinds()
	byKind := make(map[string]gcKind, len(kinds))
	uidIndex := make(map[types.UID]gcObject)
	var objects []gcObject
	for _, kind := range kinds {
		byKind[kind.kind] = kind
		for _, obj := range kind.all() {
			objects = append(objects, obj)
			if obj.uid != "" {
				uidIndex[obj.uid] = obj
			}
		}
	}

	s.gc.mu.Lock()
	previous := s.gc.absent
	if previous == nil {
		previous = map[string]bool{}
	}
	resolvers := append([]OwnerResolver(nil), s.gc.resolvers...)
	s.gc.mu.Unlock()

	absentNow := make(map[string]bool)
	type candidate struct {
		kind gcKind
		obj  gcObject
	}
	var candidates []candidate
	for _, obj := range objects {
		kind, ok := byKind[obj.kind]
		if !ok || !kind.dependent {
			continue
		}
		// A Deployment or Job owns its replica pods and stops them itself.
		// Collecting one here would fight that path and, for a CronJob run,
		// delete an object that was never stored.
		if kind.kind == "Pod" && gcPodOwnedByWorkload(obj.ownerReferences) {
			continue
		}
		gone := gcGoneOwners(obj, obj.namespace, uidIndex, byKind, resolvers)
		if len(gone) == 0 {
			continue
		}
		for _, ref := range gone {
			absentNow[gcOwnerKey(ref)] = true
		}
		if len(gone) == len(obj.ownerReferences) {
			if gcDeletable(obj, gone, previous, now) {
				candidates = append(candidates, candidate{kind: kind, obj: obj})
			}
			continue
		}
		// Some owners remain: remove the references of the ones that are
		// gone, as Kubernetes does, and keep the object.
		s.gcStripOwnerReferences(kind, obj, byKind, resolvers)
	}

	s.gc.mu.Lock()
	s.gc.absent = absentNow
	s.gc.mu.Unlock()

	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return
		}
		s.gcCollect(candidate.kind, candidate.obj, byKind, resolvers, previous, now)
	}
}

// gcPodOwnedByWorkload reports whether a Pod has an owner q8s's own workload
// deletion paths manage. Their owner references carry the real Deployment or
// Job UID (materializeDeploymentInstance and jobPods both use it), but the GC
// must leave the pods to those paths rather than deleting them on its own.
func gcPodOwnedByWorkload(refs []metav1.OwnerReference) bool {
	for _, ref := range refs {
		switch ref.Kind {
		case "Deployment", "ReplicaSet", "Job", "CronJob":
			return true
		}
	}
	return false
}

// gcBuiltinGroups is the API group of every kind q8s stores. A reference is
// to a built-in kind only when both the kind and the group of its apiVersion
// match, so a custom resource whose kind reuses a built-in name (a Service in
// another group) is resolved by the resolvers, not judged missing here.
var gcBuiltinGroups = map[string]string{
	"Deployment": "apps", "Job": "batch", "CronJob": "batch",
	"Service": "", "ConfigMap": "", "Secret": "", "ServiceAccount": "",
	"PersistentVolumeClaim": "", "Pod": "", "Namespace": "",
	"Ingress":    "networking.k8s.io",
	"Middleware": "traefik.io", "TLSOption": "traefik.io", "IngressRouteTCP": "traefik.io",
	"Role": "rbac.authorization.k8s.io", "RoleBinding": "rbac.authorization.k8s.io",
	"ClusterRole": "rbac.authorization.k8s.io", "ClusterRoleBinding": "rbac.authorization.k8s.io",
}

// gcBuiltinKind returns the stored kind an owner reference points at, if it
// is one: same kind and same API group.
func gcBuiltinKind(byKind map[string]gcKind, ref metav1.OwnerReference) (gcKind, bool) {
	kind, ok := byKind[ref.Kind]
	if !ok {
		return gcKind{}, false
	}
	group, known := gcBuiltinGroups[ref.Kind]
	if !known {
		return gcKind{}, false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != group {
		return gcKind{}, false
	}
	return kind, true
}

func gcOwnerKey(ref metav1.OwnerReference) string {
	return string(ref.UID) + "\x00" + ref.Kind + "\x00" + ref.Name
}

// gcOwnerExists resolves one owner reference against the index built at the
// start of the pass. A built-in kind is authoritative: a missing UID means the
// owner is gone even when another object with the same name exists (its UID
// differs, so the dependent belongs to an older incarnation). Unknown kinds
// are only resolved by a registered resolver.
func gcOwnerExists(ref metav1.OwnerReference, namespace string, uidIndex map[types.UID]gcObject, byKind map[string]gcKind, resolvers []OwnerResolver) (known, exists bool) {
	if ref.UID == "" {
		// Kubernetes cannot match an owner reference without a UID. Keeping
		// the dependent is the only safe answer.
		return true, true
	}
	if kind, ok := gcBuiltinKind(byKind, ref); ok {
		owner, found := uidIndex[ref.UID]
		if !found || owner.kind != ref.Kind {
			return true, false
		}
		if kind.clusterScoped {
			if owner.name != ref.Name {
				return true, false
			}
		} else if owner.namespace != namespace {
			return true, false
		}
		return true, true
	}
	for _, resolver := range resolvers {
		known, exists := resolver(ref.APIVersion, ref.Kind, namespace, ref.Name, ref.UID)
		if known {
			return known, exists
		}
	}
	return false, false
}

// gcOwnerExistsLive is the same resolution against current store state, used
// after the per-object lock is taken. It catches an owner that was created
// after the pass index was built.
func gcOwnerExistsLive(ref metav1.OwnerReference, namespace string, byKind map[string]gcKind, resolvers []OwnerResolver) (known, exists bool) {
	if ref.UID == "" {
		return true, true
	}
	if kind, ok := gcBuiltinKind(byKind, ref); ok {
		lookupNamespace := namespace
		if kind.clusterScoped {
			lookupNamespace = ""
		}
		owner, found := kind.get(lookupNamespace, ref.Name)
		if !found {
			return true, false
		}
		return true, owner.uid == ref.UID
	}
	for _, resolver := range resolvers {
		known, exists := resolver(ref.APIVersion, ref.Kind, namespace, ref.Name, ref.UID)
		if known {
			return known, exists
		}
	}
	return false, false
}

func gcGoneOwners(obj gcObject, namespace string, uidIndex map[types.UID]gcObject, byKind map[string]gcKind, resolvers []OwnerResolver) []metav1.OwnerReference {
	var gone []metav1.OwnerReference
	for _, ref := range obj.ownerReferences {
		known, exists := gcOwnerExists(ref, namespace, uidIndex, byKind, resolvers)
		if known && !exists {
			gone = append(gone, ref)
		}
	}
	return gone
}

func gcGoneOwnersLive(obj gcObject, byKind map[string]gcKind, resolvers []OwnerResolver) []metav1.OwnerReference {
	var gone []metav1.OwnerReference
	for _, ref := range obj.ownerReferences {
		known, exists := gcOwnerExistsLive(ref, obj.namespace, byKind, resolvers)
		if known && !exists {
			gone = append(gone, ref)
		}
	}
	return gone
}

// gcDeletable applies the grace rule: a dependent created less than ten
// seconds ago needs its owner to have been missing on the previous pass too.
// That protects an object created just before its owner is written, without
// delaying collection of older objects.
func gcDeletable(obj gcObject, gone []metav1.OwnerReference, previous map[string]bool, now time.Time) bool {
	if obj.creationTimestamp.IsZero() || now.Sub(obj.creationTimestamp.Time) >= gcGracePeriod {
		return true
	}
	for _, ref := range gone {
		if !previous[gcOwnerKey(ref)] {
			return false
		}
	}
	return true
}

// gcStripOwnerReferences removes the gone references from a dependent that
// still has at least one live owner. The object lock keeps this serialized
// with an API write, and re-reading under the lock makes the decision use the
// current references rather than the pass snapshot.
func (s *Server) gcStripOwnerReferences(kind gcKind, snapshot gcObject, byKind map[string]gcKind, resolvers []OwnerResolver) {
	unlockNamespace := func() {}
	if !kind.clusterScoped {
		unlockNamespace = s.lockObjectShared("Namespace", "", snapshot.namespace)
	}
	defer unlockNamespace()
	unlock := s.lockObject(kind.kind, snapshot.namespace, snapshot.name)
	defer unlock()

	obj, ok := kind.get(snapshot.namespace, snapshot.name)
	if !ok {
		return
	}
	gone := gcGoneOwnersLive(obj, byKind, resolvers)
	if len(gone) == 0 || len(gone) == len(obj.ownerReferences) {
		// Either every owner is back, or every owner is gone now: the
		// deletion path owns the second case and must not lose the refs.
		return
	}
	s.removeOwnerReferencesLocked(kind, obj, gone)
}

func (s *Server) removeOwnerReferencesLocked(kind gcKind, obj gcObject, refs []metav1.OwnerReference) {
	if kind.setOwnerReferences == nil || len(refs) == 0 {
		return
	}
	remove := make(map[string]bool, len(refs))
	for _, ref := range refs {
		remove[gcOwnerKey(ref)] = true
	}
	kept := make([]metav1.OwnerReference, 0, len(obj.ownerReferences))
	for _, ref := range obj.ownerReferences {
		if !remove[gcOwnerKey(ref)] {
			kept = append(kept, ref)
		}
	}
	if len(kept) == len(obj.ownerReferences) {
		return
	}
	if len(kept) == 0 {
		kept = nil
	}
	if err := kind.setOwnerReferences(obj.namespace, obj.name, kept); err != nil {
		fmt.Printf("garbage collection: remove owner reference from %s %s/%s: %v\n",
			kind.kind, obj.namespace, obj.name, err)
	}
}

// gcCollect re-checks one candidate under its object lock and deletes it
// through the same kind-specific delete the API handlers use.
func (s *Server) gcCollect(kind gcKind, snapshot gcObject, byKind map[string]gcKind, resolvers []OwnerResolver, previous map[string]bool, now time.Time) {
	unlockNamespace := func() {}
	if !kind.clusterScoped {
		unlockNamespace = s.lockObjectShared("Namespace", "", snapshot.namespace)
	}
	defer unlockNamespace()
	unlock := s.lockObject(kind.kind, snapshot.namespace, snapshot.name)
	defer unlock()

	obj, ok := kind.get(snapshot.namespace, snapshot.name)
	if !ok || obj.uid != snapshot.uid {
		// Deleted or replaced while the pass was running.
		return
	}
	gone := gcGoneOwnersLive(obj, byKind, resolvers)
	if len(gone) == 0 {
		return
	}
	if len(gone) != len(obj.ownerReferences) {
		s.removeOwnerReferencesLocked(kind, obj, gone)
		return
	}
	if !gcDeletable(obj, gone, previous, now) {
		return
	}
	owners := make([]string, 0, len(gone))
	for _, ref := range gone {
		owners = append(owners, fmt.Sprintf("%s %s/%s (uid %s)", ref.Kind, obj.namespace, ref.Name, ref.UID))
	}
	fmt.Printf("garbage collection: deleting %s %s/%s: owner %s is gone\n",
		kind.kind, obj.namespace, obj.name, joinOwnerDescriptions(owners))
	if err := kind.delete(obj.namespace, obj.name); err != nil {
		fmt.Printf("garbage collection: delete %s %s/%s: %v\n", kind.kind, obj.namespace, obj.name, err)
	}
}

func joinOwnerDescriptions(owners []string) string {
	if len(owners) == 1 {
		return owners[0]
	}
	joined := ""
	for i, owner := range owners {
		if i > 0 {
			joined += ", "
		}
		joined += owner
	}
	return joined
}

// orphanDependents implements propagationPolicy=Orphan: before the owner is
// deleted, every stored dependent that references its UID loses that
// reference and survives. The owner's own cascade (for example a Deployment's
// replica pods) is not run by the caller in that case.
func (s *Server) orphanDependents(ownerKind, namespace, name string) error {
	kinds := s.gcKinds()
	var ownerKindDesc *gcKind
	for i := range kinds {
		if kinds[i].kind == ownerKind {
			ownerKindDesc = &kinds[i]
			break
		}
	}
	if ownerKindDesc == nil {
		return nil
	}
	lookupNamespace := namespace
	if ownerKindDesc.clusterScoped {
		lookupNamespace = ""
	}
	owner, ok := ownerKindDesc.get(lookupNamespace, name)
	if !ok || owner.uid == "" {
		return nil
	}

	var firstErr error
	for _, kind := range kinds {
		if !kind.dependent {
			continue
		}
		for _, obj := range kind.all() {
			if obj.uid == "" {
				continue
			}
			if !ownerKindDesc.clusterScoped && obj.namespace != namespace {
				continue
			}
			matches := false
			for _, ref := range obj.ownerReferences {
				if ref.Kind == ownerKind && ref.UID == owner.uid {
					matches = true
					break
				}
			}
			if !matches {
				continue
			}
			if err := s.removeDependentOwnerReference(kind, obj.namespace, obj.name, ownerKind, owner.uid); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (s *Server) removeDependentOwnerReference(kind gcKind, namespace, name, ownerKind string, ownerUID types.UID) error {
	if kind.setOwnerReferences == nil {
		return nil
	}
	// The caller may already hold the namespace's shared lock (the namespaced
	// DELETE handlers do), so only the dependent's own lock is taken here.
	unlock := s.lockObject(kind.kind, namespace, name)
	defer unlock()

	obj, ok := kind.get(namespace, name)
	if !ok {
		return nil
	}
	kept := make([]metav1.OwnerReference, 0, len(obj.ownerReferences))
	for _, ref := range obj.ownerReferences {
		if ref.Kind == ownerKind && ref.UID == ownerUID {
			continue
		}
		kept = append(kept, ref)
	}
	if len(kept) == len(obj.ownerReferences) {
		return nil
	}
	if len(kept) == 0 {
		kept = nil
	}
	return kind.setOwnerReferences(namespace, name, kept)
}
