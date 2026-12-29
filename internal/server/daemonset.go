package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// daemonSetMarkerAnnotation marks a stored Deployment that is served as a
// DaemonSet. It never leaves the API: the conversion back to a DaemonSet
// removes it, and the Deployment endpoints hide marked objects completely.
const daemonSetMarkerAnnotation = "q8s.io/daemonset"

// daemonSetStrategyAnnotation carries the DaemonSet updateStrategy, which has
// no Deployment equivalent, so a read returns what the client wrote. It is
// internal like the marker annotation and stripped when converting back.
const daemonSetStrategyAnnotation = "q8s.io/daemonset-update-strategy"

// isDaemonSetDeployment reports whether a stored Deployment is the storage
// form of a DaemonSet.
func isDaemonSetDeployment(dep *appsv1.Deployment) bool {
	return dep != nil && dep.Annotations[daemonSetMarkerAnnotation] == "true"
}

// daemonSetReplicaCount is the whole scheduling policy for a single node: one
// pod when the node labels satisfy the pod template, none otherwise.
func daemonSetReplicaCount(spec *corev1.PodSpec, labels map[string]string) int32 {
	if nodeSelectorMatches(spec, labels) {
		return 1
	}
	return 0
}

// daemonSetToDeployment converts the API shape to the stored shape. The
// replica count is set by the caller, which is the only place that can read
// the node labels.
func daemonSetToDeployment(ds *appsv1.DaemonSet) *appsv1.Deployment {
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: *ds.ObjectMeta.DeepCopy(),
		Spec: appsv1.DeploymentSpec{
			Selector:             ds.Spec.Selector.DeepCopy(),
			Template:             *ds.Spec.Template.DeepCopy(),
			MinReadySeconds:      ds.Spec.MinReadySeconds,
			RevisionHistoryLimit: ds.Spec.RevisionHistoryLimit,
		},
	}
	if dep.Annotations == nil {
		dep.Annotations = make(map[string]string, 2)
	}
	// Server-owned annotations: a client cannot set or clear them.
	delete(dep.Annotations, daemonSetMarkerAnnotation)
	delete(dep.Annotations, daemonSetStrategyAnnotation)
	dep.Annotations[daemonSetMarkerAnnotation] = "true"
	if !daemonSetUpdateStrategyEmpty(ds.Spec.UpdateStrategy) {
		if raw, err := json.Marshal(ds.Spec.UpdateStrategy); err == nil {
			dep.Annotations[daemonSetStrategyAnnotation] = string(raw)
		}
	}
	return dep
}

// deploymentToDaemonSet converts the stored shape back to the API shape,
// removing the internal annotations.
func deploymentToDaemonSet(dep *appsv1.Deployment) *appsv1.DaemonSet {
	ds := &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: *dep.ObjectMeta.DeepCopy(),
		Spec: appsv1.DaemonSetSpec{
			Selector:             dep.Spec.Selector.DeepCopy(),
			Template:             *dep.Spec.Template.DeepCopy(),
			MinReadySeconds:      dep.Spec.MinReadySeconds,
			RevisionHistoryLimit: dep.Spec.RevisionHistoryLimit,
		},
	}
	delete(ds.Annotations, daemonSetMarkerAnnotation)
	if raw, ok := ds.Annotations[daemonSetStrategyAnnotation]; ok {
		var strategy appsv1.DaemonSetUpdateStrategy
		if json.Unmarshal([]byte(raw), &strategy) == nil {
			ds.Spec.UpdateStrategy = strategy
		}
		delete(ds.Annotations, daemonSetStrategyAnnotation)
	}
	if len(ds.Annotations) == 0 {
		ds.Annotations = nil
	}
	return ds
}

// daemonSetUpdateStrategyEmpty reports whether strategy carries no client
// value, so the internal annotation is only written when it matters.
func daemonSetUpdateStrategyEmpty(strategy appsv1.DaemonSetUpdateStrategy) bool {
	return strategy.Type == "" && strategy.RollingUpdate == nil
}

// daemonSetReplicas is the replica count the current node labels ask for.
func (s *Server) daemonSetReplicas(dep *appsv1.Deployment) int32 {
	return daemonSetReplicaCount(&dep.Spec.Template.Spec, s.nodeLabels())
}

// withDaemonSetStatus returns the stored Deployment rendered as a DaemonSet
// with its status computed on read. There is no controller writing status:
// desired and current are the stored replica count, and the readiness numbers
// come from the one instance pod (<name>-0), matching the derived status the
// Deployment endpoints already show.
func (s *Server) withDaemonSetStatus(dep *appsv1.Deployment) *appsv1.DaemonSet {
	computed := s.withDeploymentStatus(dep)
	ds := deploymentToDaemonSet(computed)
	desired := computed.Status.Replicas
	ds.Status = appsv1.DaemonSetStatus{
		CurrentNumberScheduled: desired,
		NumberMisscheduled:     0,
		DesiredNumberScheduled: desired,
		NumberReady:            computed.Status.ReadyReplicas,
		NumberAvailable:        computed.Status.AvailableReplicas,
		NumberUnavailable:      desired - computed.Status.ReadyReplicas,
		UpdatedNumberScheduled: computed.Status.UpdatedReplicas,
		ObservedGeneration:     computed.Status.ObservedGeneration,
	}
	return ds
}

// daemonSetsWithStatus converts and filters the stored Deployments in one
// namespace ("" for all) to the DaemonSets the API serves.
func (s *Server) daemonSetsWithStatus(ns string) []*appsv1.DaemonSet {
	var deps []*appsv1.Deployment
	if ns == "" {
		deps = s.config.Store.AllDeployments()
	} else {
		deps = s.config.Store.Deployments(ns)
	}
	result := make([]*appsv1.DaemonSet, 0, len(deps))
	for _, dep := range deps {
		if !isDaemonSetDeployment(dep) {
			continue
		}
		result = append(result, s.withDaemonSetStatus(dep))
	}
	return result
}

// validateDaemonSetWrite runs every check a Deployment write runs, on the
// Deployment the DaemonSet converts to, and applies the
// write-time Pod Security decision to the stored Deployment shape. blocked
// reports whether the pod template violates the namespace's enforce level;
// the caller stores the object either way but renders no unit for it.
func (s *Server) validateDaemonSetWrite(w http.ResponseWriter, r *http.Request, dep *appsv1.Deployment) (ok bool, blocked bool, blockedMessage string) {
	defaultDaemonSet(dep)
	if err := validateName("namespace", dep.Namespace); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := validateName("name", dep.Name); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := validateSingleContainer("daemonset spec.template.spec", &dep.Spec.Template.Spec, true); err != nil {
		s.respondStatus(w, http.StatusBadRequest, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := validateDeploymentLabels(dep); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := validatePodAnnotations("daemonset spec.template", &dep.Spec.Template.Spec, dep.Spec.Template.Labels, dep.Spec.Template.Annotations, deploymentReplicas(dep)); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := s.validateCommandSecretRefs(dep.Namespace, "spec.template.spec", &dep.Spec.Template.Spec, downwardEnvFacts{}); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return false, false, ""
	}
	if err := s.deploymentHostPortConflict(dep); err != nil {
		s.respondStatus(w, http.StatusConflict, "Conflict", "%s", err.Error())
		return false, false, ""
	}
	blocked, blockedMessage = s.workloadPodSecurity(w, r, "DaemonSet", dep.Namespace, dep.Name, &dep.Spec.Template.ObjectMeta, &dep.Spec.Template.Spec)
	setPodSecurityBlocked(dep, blockedMessage)
	if s.rejectServiceAccountEscalation(w, r, "daemonsets", dep.Namespace, dep.Name, &dep.Spec.Template.Spec, "run a workload as ServiceAccount") {
		return false, false, ""
	}
	return true, blocked, blockedMessage
}

// syncDaemonSetReplicas recomputes every stored DaemonSet's replica count
// after the node labels were written and applies a change through the same
// scale path a Deployment scale uses. It runs only from the node write and
// from startup reconcile: there is no loop, timer or watcher.
func (s *Server) syncDaemonSetReplicas() {
	for _, dep := range s.config.Store.AllDeployments() {
		if !isDaemonSetDeployment(dep) {
			continue
		}
		if podSecurityBlockedMessage(dep) != "" {
			continue
		}
		desired := s.daemonSetReplicas(dep)
		oldR := deploymentReplicas(dep)
		if desired == oldR {
			continue
		}
		unlock := s.lockObject("Deployment", dep.Namespace, dep.Name)
		// Re-read under the lock: a concurrent DaemonSet write or scale may
		// have changed the stored object between the snapshot and this write.
		current, err := s.config.Store.GetDeployment(dep.Namespace, dep.Name)
		if err != nil || !isDaemonSetDeployment(current) {
			unlock()
			continue
		}
		desired = s.daemonSetReplicas(current)
		oldR = deploymentReplicas(current)
		if desired == oldR {
			unlock()
			continue
		}
		updated := current.DeepCopy()
		updated.Spec.Replicas = &desired
		updated, err = s.config.Store.UpdateDeployment(updated)
		if err != nil {
			unlock()
			fmt.Printf("daemonset %s/%s: update replicas: %v\n", dep.Namespace, dep.Name, err)
			continue
		}
		s.scaleDeployment(updated, oldR, desired)
		s.regenerateIngressConfigs(updated.Namespace)
		s.svcProxyChanged()
		unlock()
	}
}

// handleDaemonSets serves /apis/apps/v1/namespaces/{ns}/daemonsets[/{name}].
func (s *Server) handleDaemonSets(w http.ResponseWriter, r *http.Request, ns, name string) {
	if i := strings.IndexByte(name, '/'); i >= 0 {
		dsName, sub := name[:i], name[i+1:]
		if sub == "status" {
			s.handleDaemonSetStatus(w, r, ns, dsName)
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
			respondList(w, r, s, func() []*appsv1.DaemonSet { return s.daemonSetsWithStatus(ns) }, daemonsetsToTable,
				func(items []appsv1.DaemonSet) *appsv1.DaemonSetList {
					return &appsv1.DaemonSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSetList"}, Items: items}
				})
			return
		}
		dep, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || !isDaemonSetDeployment(dep) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "daemonset %q not found in namespace %q", name, ns)
			return
		}
		ds := s.withDaemonSetStatus(dep)
		if isTableRequest(r) {
			encodeTable(w, daemonsetsToTable([]*appsv1.DaemonSet{ds}, s.rv()))
			return
		}
		encode(w, ds, http.StatusOK)
	case http.MethodPost:
		var ds appsv1.DaemonSet
		if !s.decodeOrRespond(w, r, &ds) {
			return
		}
		ds.APIVersion = "apps/v1"
		ds.Kind = "DaemonSet"
		if !s.objectIdentityMatchesURL(w, &ds, ns, "") {
			return
		}
		dep := daemonSetToDeployment(&ds)
		replicas := s.daemonSetReplicas(dep)
		dep.Spec.Replicas = &replicas
		ok, blocked, blockedMessage := s.validateDaemonSetWrite(w, r, dep)
		if !ok {
			return
		}
		unlock := s.lockObject("Deployment", ns, dep.Name)
		defer unlock()
		if dry {
			if _, gerr := s.config.Store.GetDeployment(dep.Namespace, dep.Name); gerr == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"a DaemonSet or Deployment named %q already exists in namespace %q; a DaemonSet and a Deployment cannot share a name", dep.Name, dep.Namespace)
				return
			}
			s.dryRunDeploymentCreated(dep)
			encode(w, s.withDaemonSetStatus(dep), http.StatusCreated)
			return
		}
		created, err := s.config.Store.CreateDeployment(dep)
		if err != nil {
			if _, gerr := s.config.Store.GetDeployment(dep.Namespace, dep.Name); gerr == nil {
				s.respondStatus(w, http.StatusConflict, "AlreadyExists",
					"a DaemonSet or Deployment named %q already exists in namespace %q; a DaemonSet and a Deployment cannot share a name", dep.Name, dep.Namespace)
				return
			}
			s.respondStoreError(w, err, http.StatusConflict, "AlreadyExists")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("DaemonSet", ns, created.Name, deploymentPodName(created.Name), created.UID, blockedMessage)
		} else {
			s.generateDeploymentQuadlets(created)
		}
		s.regenerateIngressConfigs(created.Namespace)
		s.svcProxyChanged()
		encode(w, s.withDaemonSetStatus(created), http.StatusCreated)
	case http.MethodPut:
		unlock := s.lockObject("Deployment", ns, name)
		defer unlock()
		var ds appsv1.DaemonSet
		if !s.decodeOrRespond(w, r, &ds) {
			return
		}
		ds.APIVersion = "apps/v1"
		ds.Kind = "DaemonSet"
		if !s.objectIdentityMatchesURL(w, &ds, ns, name) {
			return
		}
		dep := daemonSetToDeployment(&ds)
		replicas := s.daemonSetReplicas(dep)
		dep.Spec.Replicas = &replicas
		ok, blocked, blockedMessage := s.validateDaemonSetWrite(w, r, dep)
		if !ok {
			return
		}
		existing, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || !isDaemonSetDeployment(existing) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "daemonset %q not found in namespace %q", name, ns)
			return
		}
		if dry {
			s.dryRunDeploymentUpdated(dep, existing)
			encode(w, s.withDaemonSetStatus(dep), http.StatusOK)
			return
		}
		oldR := deploymentReplicas(existing)
		updated, err := s.config.Store.UpdateDeployment(dep)
		if err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("DaemonSet", ns, updated.Name, deploymentPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.applyDeploymentUpdate(existing, updated, oldR)
		}
		s.regenerateIngressConfigs(updated.Namespace)
		s.svcProxyChanged()
		encode(w, s.withDaemonSetStatus(updated), http.StatusOK)
	case http.MethodPatch:
		unlock := s.lockObject("Deployment", ns, name)
		defer unlock()
		dep, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || !isDaemonSetDeployment(dep) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "daemonset %q not found in namespace %q", name, ns)
			return
		}
		oldR := deploymentReplicas(dep)
		// Patch the DaemonSet shape, never the stored Deployment shape, so the
		// internal annotations and the computed replicas cannot be reached.
		existing, _ := json.Marshal(deploymentToDaemonSet(dep))
		var base map[string]interface{}
		json.Unmarshal(existing, &base)
		body, ok := s.readBody(w, r)
		if !ok {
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
			applyPatchOverlay(r, base, overlay)
		}
		merged, _ := json.Marshal(base)
		var patchedDS appsv1.DaemonSet
		if !s.decodeChecked(w, r, merged, &patchedDS) {
			return
		}
		if !s.objectIdentityMatchesURL(w, &patchedDS, ns, name) {
			return
		}
		patched := daemonSetToDeployment(&patchedDS)
		replicas := s.daemonSetReplicas(patched)
		patched.Spec.Replicas = &replicas
		ok, blocked, blockedMessage := s.validateDaemonSetWrite(w, r, patched)
		if !ok {
			return
		}
		if dry {
			s.dryRunDeploymentUpdated(patched, dep)
			encode(w, s.withDaemonSetStatus(patched), http.StatusOK)
			return
		}
		updated, err := s.config.Store.UpdateDeployment(patched)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		if blocked {
			s.recordPodSecurityFailedCreate("DaemonSet", ns, updated.Name, deploymentPodName(updated.Name), updated.UID, blockedMessage)
		} else {
			s.applyDeploymentUpdate(dep, updated, oldR)
		}
		s.regenerateIngressConfigs(updated.Namespace)
		s.svcProxyChanged()
		encode(w, s.withDaemonSetStatus(updated), http.StatusOK)
	case http.MethodDelete:
		policy, ok := s.deletePropagation(w, r)
		if !ok {
			return
		}
		if name == "" {
			names := func() []string {
				var out []string
				for _, dep := range s.config.Store.Deployments(ns) {
					if isDaemonSetDeployment(dep) {
						out = append(out, dep.Name)
					}
				}
				return out
			}
			if dry {
				s.respondDryRunDeleteCollection(w, len(names()))
				return
			}
			s.deleteCollection(w, names, func(n string) error {
				return s.deleteKindWithPropagation(policy, "Deployment", ns, n, s.deleteDeploymentByName)
			})
			return
		}
		dep, err := s.config.Store.GetDeployment(ns, name)
		if err != nil || !isDaemonSetDeployment(dep) {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "daemonset %q not found in namespace %q", name, ns)
			return
		}
		if dry {
			encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
			return
		}
		// The stored object is a Deployment and so are its replica pods, so
		// the Deployment delete path (and its propagation rules) is the same.
		if err := s.deleteKindWithPropagation(policy, "Deployment", ns, name, s.deleteDeploymentByName); err != nil {
			s.respondStoreError(w, err, http.StatusNotFound, "NotFound")
			return
		}
		encode(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDaemonSetStatus serves the read-only status subresource. Status is
// computed on read, so a write is not accepted.
func (s *Server) handleDaemonSetStatus(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dep, err := s.config.Store.GetDeployment(ns, name)
	if err != nil || !isDaemonSetDeployment(dep) {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "daemonset %q not found in namespace %q", name, ns)
		return
	}
	encode(w, s.withDaemonSetStatus(dep), http.StatusOK)
}

// daemonSetNodeSelectorCell renders the NODE SELECTOR column the way kubectl
// does: key=value pairs joined with commas, and <none> for an empty selector.
func daemonSetNodeSelectorCell(ds *appsv1.DaemonSet) string {
	selector := ds.Spec.Template.Spec.NodeSelector
	if len(selector) == 0 {
		return "<none>"
	}
	keys := make([]string, 0, len(selector))
	for key := range selector {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+selector[key])
	}
	return strings.Join(parts, ",")
}

// servedPod presents a stored pod the way clients should see it. A DaemonSet
// replica is stored with a Deployment ownerReference because that is the
// internal linkage the whole Deployment machinery uses; on the wire its kind
// is DaemonSet.
func (s *Server) servedPod(pod *corev1.Pod) *corev1.Pod {
	for _, or := range pod.OwnerReferences {
		if or.Kind != "Deployment" {
			continue
		}
		dep, err := s.config.Store.GetDeployment(pod.Namespace, or.Name)
		if err != nil || !isDaemonSetDeployment(dep) {
			continue
		}
		out := pod.DeepCopy()
		for i := range out.OwnerReferences {
			ref := &out.OwnerReferences[i]
			if ref.Kind == "Deployment" && ref.Name == or.Name && ref.UID == or.UID {
				ref.Kind = "DaemonSet"
			}
		}
		return out
	}
	return pod
}

// servedPods maps servedPod over a list read.
func (s *Server) servedPods(pods []*corev1.Pod) []*corev1.Pod {
	out := make([]*corev1.Pod, len(pods))
	for i, pod := range pods {
		out[i] = s.servedPod(pod)
	}
	return out
}
