package server

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/pod-security-admission/api"
	"k8s.io/pod-security-admission/policy"
	"q8s/internal/quadlet"
)

// podSecurityBlockedAnnotation marks a workload whose pod template the
// caller wrote with a violation of the namespace's Pod Security enforce
// level. The object is stored (as Kubernetes stores a pod template), but no
// unit is rendered for it. The value is the violation message and is
// recomputed on every write, so a later write that fixes the template clears
// it. It is an internal q8s marker, like q8s.io/daemonset.
const podSecurityBlockedAnnotation = "q8s.io/pod-security-blocked"

// podSecurityWarningMaxPods caps how many existing pods a Namespace write
// names in its Warning headers when the effective enforce level changes.
const podSecurityWarningMaxPods = 10

// podSecurityViolation is one evaluated Pod Security level that the object
// does not satisfy.
type podSecurityViolation struct {
	Level  api.LevelVersion
	Detail string
}

// forbidden is the message the API server puts into a 403 Forbidden.
func (v podSecurityViolation) forbidden() string {
	return fmt.Sprintf("violates PodSecurity %q: %s", v.Level.String(), v.Detail)
}

// warning is the message an HTTP Warning header carries.
func (v podSecurityViolation) warning() string {
	return fmt.Sprintf("would violate PodSecurity %q: %s", v.Level.String(), v.Detail)
}

// podSecurityEvaluation holds the result for the three modes. A nil field
// means the pod satisfies that level.
type podSecurityEvaluation struct {
	Enforce *podSecurityViolation
	Warn    *podSecurityViolation
	Audit   *podSecurityViolation
}

// podSecurityEvaluator returns the process-wide PSS evaluator, building it
// on first use. The default checks never change within one binary, and a
// Server built in a test without New still gets a working evaluator.
func (s *Server) podSecurityEvaluator() policy.Evaluator {
	s.podSecurityOnce.Do(func() {
		evaluator, err := policy.NewEvaluator(policy.DefaultChecks(), nil)
		if err != nil {
			log.Printf("pod security: building the evaluator: %v", err)
			return
		}
		s.podSecurity = evaluator
	})
	return s.podSecurity
}

// podSecurityPolicyLabels returns the effective Pod Security policy for a
// set of namespace labels. A nil namespace (one that does not exist) is
// unlabelled, so it gets the configured defaults, exactly like a Namespace
// object without pod-security.kubernetes.io labels.
func (s *Server) podSecurityPolicyLabels(labels map[string]string) api.Policy {
	p, _ := api.PolicyToEvaluate(labels, s.config.PodSecurity.PodSecurityPolicy())
	return p
}

// podSecurityPolicyFor returns the effective policy of namespace.
func (s *Server) podSecurityPolicyFor(namespace string) api.Policy {
	var labels map[string]string
	if ns, err := s.config.Store.GetNamespace(namespace); err == nil {
		labels = ns.Labels
	}
	return s.podSecurityPolicyLabels(labels)
}

// podSecurityExtras lists the q8s-only host access the Pod Security
// Standards do not know about. They are allowed only at the privileged
// level, so they are violations at every other level.
func (s *Server) podSecurityExtras(namespace string, meta *metav1.ObjectMeta, spec *corev1.PodSpec) []string {
	if spec == nil {
		return nil
	}
	var reasons []string
	if meta != nil {
		if raw, ok := meta.Annotations[quadlet.AnnotationAttachAllNetworks]; ok {
			if attachAll, err := strconv.ParseBool(raw); err == nil && attachAll {
				reasons = append(reasons, "q8s.io/attach-all-networks annotation")
			}
		}
	}
	if spec.HostUsers != nil && *spec.HostUsers {
		reasons = append(reasons, "hostUsers=true")
	}
	for _, vol := range spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}
		pvc, err := s.config.Store.GetPVC(namespace, vol.PersistentVolumeClaim.ClaimName)
		if err != nil {
			// A missing claim fails elsewhere; it is not a pod security
			// violation here.
			continue
		}
		if pvcStorageClass(pvc) == quadlet.StorageClassHostPath {
			reasons = append(reasons, fmt.Sprintf("hostpath PersistentVolumeClaim %q", pvc.Name))
		}
	}
	seen := make(map[string]bool)
	addDevice := func(resources corev1.ResourceList) {
		for name := range resources {
			resource := string(name)
			if _, ok := s.config.Devices[resource]; !ok || seen[resource] {
				continue
			}
			seen[resource] = true
			reasons = append(reasons, fmt.Sprintf("device resource %q", resource))
		}
	}
	for i := range spec.InitContainers {
		addDevice(spec.InitContainers[i].Resources.Limits)
		addDevice(spec.InitContainers[i].Resources.Requests)
	}
	for i := range spec.Containers {
		addDevice(spec.Containers[i].Resources.Limits)
		addDevice(spec.Containers[i].Resources.Requests)
	}
	return reasons
}

// podSecurityDetail evaluates meta and spec at lv and returns the aggregated
// violation detail, or "" when the pod satisfies the level. The PSS reasons
// come first, the q8s extras follow.
func (s *Server) podSecurityDetail(namespace string, meta *metav1.ObjectMeta, spec *corev1.PodSpec, lv api.LevelVersion) string {
	var parts []string
	if evaluator := s.podSecurityEvaluator(); evaluator != nil {
		result := policy.AggregateCheckResults(evaluator.EvaluatePod(lv, meta, spec))
		if !result.Allowed {
			parts = append(parts, result.ForbiddenDetail())
		}
	}
	if lv.Level != api.LevelPrivileged {
		parts = append(parts, s.podSecurityExtras(namespace, meta, spec)...)
	}
	return strings.Join(parts, ", ")
}

// evaluatePodSecurity evaluates the pod at the namespace's effective
// enforce, warn and audit levels.
func (s *Server) evaluatePodSecurity(namespace string, meta *metav1.ObjectMeta, spec *corev1.PodSpec) podSecurityEvaluation {
	p := s.podSecurityPolicyFor(namespace)
	cache := make(map[api.LevelVersion]string)
	detail := func(lv api.LevelVersion) string {
		if value, ok := cache[lv]; ok {
			return value
		}
		value := s.podSecurityDetail(namespace, meta, spec, lv)
		cache[lv] = value
		return value
	}
	var out podSecurityEvaluation
	if d := detail(p.Enforce); d != "" {
		out.Enforce = &podSecurityViolation{Level: p.Enforce, Detail: d}
	}
	if d := detail(p.Warn); d != "" {
		out.Warn = &podSecurityViolation{Level: p.Warn, Detail: d}
	}
	if d := detail(p.Audit); d != "" {
		out.Audit = &podSecurityViolation{Level: p.Audit, Detail: d}
	}
	return out
}

// addPodSecurityWarning adds a Kubernetes API warning header, the form kubectl
// prints as "Warning: ...".
func addPodSecurityWarning(w http.ResponseWriter, message string) {
	w.Header().Add("Warning", fmt.Sprintf("299 %s %q", "-", message))
}

// logPodSecurityAudit writes the audit record to the journal. Kubernetes
// writes an audit annotation; q8s has no audit log, so this is the named
// deviation.
func logPodSecurityAudit(kind, namespace, name, user string, violation *podSecurityViolation) {
	if violation == nil {
		return
	}
	log.Printf("pod security audit: %s %s/%s by %q %s", kind, namespace, name, user, violation.warning())
}

// podSecurityExempt reports whether the caller bypasses Pod Security, like a
// Kubernetes exempt user. Administrators are exempt, and so is a request
// without an authenticated identity (development mode), matching
// rejectHostAccess.
func (s *Server) podSecurityExempt(r *http.Request) bool {
	caller, ok := callerInfo(r)
	return !ok || s.isAdministrator(caller)
}

// admitPodSecurity enforces Pod Security Admission on a Pod write. It answers
// 403 Forbidden and returns true when the pod violates the namespace's
// enforce level; otherwise it adds the warn Warning headers and the audit
// journal line and returns false. An exempt caller gets no headers at all,
// as in Kubernetes.
func (s *Server) admitPodSecurity(w http.ResponseWriter, r *http.Request, namespace, name string, meta *metav1.ObjectMeta, spec *corev1.PodSpec) bool {
	if s.podSecurityExempt(r) {
		return false
	}
	caller, _ := callerInfo(r)
	result := s.evaluatePodSecurity(namespace, meta, spec)
	logPodSecurityAudit("Pod", namespace, name, caller.Name, result.Audit)
	if result.Enforce != nil {
		// A refused request carries no Warning headers, as in Kubernetes.
		s.respondStatus(w, http.StatusForbidden, "Forbidden",
			"pods %q is forbidden: %s", name, result.Enforce.forbidden())
		return true
	}
	if result.Warn != nil {
		addPodSecurityWarning(w, result.Warn.warning())
	}
	return false
}

// workloadPodSecurity evaluates a workload's pod template at the namespace's
// enforce and warn levels, adds a Warning header for each violation, writes
// the audit journal line and reports whether the template violates the
// enforce level. The returned message is the violation without the
// "pods <name> is forbidden: " prefix.
func (s *Server) workloadPodSecurity(w http.ResponseWriter, r *http.Request, kind, namespace, name string, meta *metav1.ObjectMeta, spec *corev1.PodSpec) (blocked bool, message string) {
	if s.podSecurityExempt(r) {
		return false, ""
	}
	caller, _ := callerInfo(r)
	result := s.evaluatePodSecurity(namespace, meta, spec)
	logPodSecurityAudit(kind, namespace, name, caller.Name, result.Audit)
	warnings := make(map[string]bool)
	if result.Enforce != nil {
		addPodSecurityWarning(w, result.Enforce.warning())
		warnings[result.Enforce.warning()] = true
	}
	if result.Warn != nil && !warnings[result.Warn.warning()] {
		addPodSecurityWarning(w, result.Warn.warning())
	}
	if result.Enforce == nil {
		return false, ""
	}
	return true, result.Enforce.forbidden()
}

// podSecurityBlockedMessage returns the stored hold-back message of a
// workload, or "" when it is not held back.
func podSecurityBlockedMessage(obj metav1.Object) string {
	return obj.GetAnnotations()[podSecurityBlockedAnnotation]
}

// setPodSecurityBlocked stores message as the hold-back marker, or removes
// the marker when message is empty.
func setPodSecurityBlocked(obj metav1.Object, message string) {
	annotations := obj.GetAnnotations()
	if message == "" {
		if _, ok := annotations[podSecurityBlockedAnnotation]; !ok {
			return
		}
		delete(annotations, podSecurityBlockedAnnotation)
		if len(annotations) == 0 {
			obj.SetAnnotations(nil)
		}
		return
	}
	if annotations == nil {
		annotations = make(map[string]string, 1)
	}
	annotations[podSecurityBlockedAnnotation] = message
	obj.SetAnnotations(annotations)
}

// recordPodSecurityFailedCreate emits the FailedCreate Event a Kubernetes
// controller records when its pod creation is refused by Pod Security
// Admission.
func (s *Server) recordPodSecurityFailedCreate(kind, namespace, name, podName string, uid types.UID, message string) {
	s.config.Store.RecordEvent(kind, namespace, name, uid, corev1.EventTypeWarning, "FailedCreate",
		fmt.Sprintf("pods %q is forbidden: %s", podName, message))
}

// validatePodSecurityLabels checks the six Pod Security labels of a
// Namespace write and answers 422 Invalid in the kube-apiserver shape when
// one is malformed. It reports true when the write may continue.
func (s *Server) validatePodSecurityLabels(w http.ResponseWriter, kind, name string, labels map[string]string) bool {
	_, errs := api.PolicyToEvaluate(labels, s.config.PodSecurity.PodSecurityPolicy())
	if len(errs) == 0 {
		return true
	}
	s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid",
		"%s %q is invalid: %s", kind, name, errs.ToAggregate().Error())
	return false
}

// namespacePodSecurityChanged runs the Namespace write side effects of a
// change of the effective enforce level: Warning headers for the existing
// pods that violate the new level, and the release of workloads that were
// held back at write time and now pass. before is nil on create. Tightening
// the level never stops a running workload.
func (s *Server) namespacePodSecurityChanged(w http.ResponseWriter, before, after *corev1.Namespace) {
	if after == nil {
		return
	}
	var beforeLabels map[string]string
	if before != nil {
		beforeLabels = before.Labels
	}
	oldPolicy := s.podSecurityPolicyLabels(beforeLabels)
	newPolicy := s.podSecurityPolicyLabels(after.Labels)
	if oldPolicy.Enforce.Equivalent(&newPolicy.Enforce) {
		return
	}
	for _, warning := range s.namespaceEnforceWarnings(after.Name, newPolicy.Enforce) {
		addPodSecurityWarning(w, warning)
	}
	s.releaseHeldWorkloads(after.Name)
}

// namespaceEnforceWarnings returns kube-apiserver-shaped warnings about the
// existing pods of namespace that would violate enforce.
func (s *Server) namespaceEnforceWarnings(namespace string, enforce api.LevelVersion) []string {
	pods := s.config.Store.Pods(namespace)
	type podWarningCount struct {
		first string
		count int
	}
	counts := make(map[string]*podWarningCount)
	var reasons []string
	checked := 0
	for _, pod := range pods {
		if checked >= podSecurityWarningMaxPods {
			break
		}
		checked++
		detail := s.podSecurityDetail(namespace, &pod.ObjectMeta, &pod.Spec, enforce)
		if detail == "" {
			continue
		}
		count, seen := counts[detail]
		if !seen {
			counts[detail] = &podWarningCount{first: pod.Name, count: 1}
			reasons = append(reasons, detail)
			continue
		}
		count.count++
		if pod.Name < count.first {
			count.first = pod.Name
		}
	}
	var warnings []string
	if checked < len(pods) {
		warnings = append(warnings, fmt.Sprintf(
			"new PodSecurity enforce level only checked against the first %d of %d existing pods", checked, len(pods)))
	}
	if len(reasons) > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"existing pods in namespace %q violate the new PodSecurity enforce level %q", namespace, enforce.String()))
	}
	// Prefix each grouped reason with the pod name, as kube-apiserver does.
	for _, reason := range reasons {
		count := counts[reason]
		switch count.count {
		case 1:
			warnings = append(warnings, fmt.Sprintf("%s: %s", count.first, reason))
		case 2:
			warnings = append(warnings, fmt.Sprintf("%s (and 1 other pod): %s", count.first, reason))
		default:
			warnings = append(warnings, fmt.Sprintf("%s (and %d other pods): %s", count.first, count.count-1, reason))
		}
	}
	return warnings
}

// releaseHeldWorkloads re-evaluates every workload of namespace that was
// held back at write time and renders and starts the ones the effective
// enforce level now allows.
func (s *Server) releaseHeldWorkloads(namespace string) {
	for _, dep := range s.config.Store.Deployments(namespace) {
		message := podSecurityBlockedMessage(dep)
		if message == "" {
			continue
		}
		unlock := s.lockObject("Deployment", namespace, dep.Name)
		current, err := s.config.Store.GetDeployment(namespace, dep.Name)
		if err != nil || podSecurityBlockedMessage(current) == "" {
			unlock()
			continue
		}
		if blocked := workloadTemplateBlocked(s, namespace, &current.Spec.Template.ObjectMeta, &current.Spec.Template.Spec); blocked {
			unlock()
			continue
		}
		if isDaemonSetDeployment(current) {
			// syncDaemonSetReplicas skips a held-back DaemonSet, so bring
			// the replica count up to date before releasing it.
			replicas := s.daemonSetReplicas(current)
			current.Spec.Replicas = &replicas
		}
		setPodSecurityBlocked(current, "")
		updated, err := s.config.Store.UpdateDeployment(current)
		if err != nil {
			unlock()
			fmt.Printf("pod security: release deployment %s/%s: %v\n", namespace, dep.Name, err)
			continue
		}
		oldR := deploymentReplicas(updated)
		s.applyDeploymentUpdate(updated, updated, oldR)
		s.regenerateIngressConfigs(namespace)
		s.svcProxyChanged()
		unlock()
	}
	for _, job := range s.config.Store.Jobs(namespace) {
		message := podSecurityBlockedMessage(job)
		if message == "" {
			continue
		}
		unlock := s.lockObject("Job", namespace, job.Name)
		current, err := s.config.Store.GetJob(namespace, job.Name)
		if err != nil || podSecurityBlockedMessage(current) == "" {
			unlock()
			continue
		}
		if blocked := workloadTemplateBlocked(s, namespace, &current.Spec.Template.ObjectMeta, &current.Spec.Template.Spec); blocked {
			unlock()
			continue
		}
		setPodSecurityBlocked(current, "")
		updated, err := s.config.Store.UpdateJob(current)
		if err != nil {
			unlock()
			fmt.Printf("pod security: release job %s/%s: %v\n", namespace, job.Name, err)
			continue
		}
		s.generateJobQuadlet(updated)
		unlock()
	}
	for _, cj := range s.config.Store.CronJobs(namespace) {
		message := podSecurityBlockedMessage(cj)
		if message == "" {
			continue
		}
		unlock := s.lockObject("CronJob", namespace, cj.Name)
		current, err := s.config.Store.GetCronJob(namespace, cj.Name)
		if err != nil || podSecurityBlockedMessage(current) == "" {
			unlock()
			continue
		}
		if blocked := workloadTemplateBlocked(s, namespace, &current.Spec.JobTemplate.Spec.Template.ObjectMeta, &current.Spec.JobTemplate.Spec.Template.Spec); blocked {
			unlock()
			continue
		}
		setPodSecurityBlocked(current, "")
		updated, err := s.config.Store.UpdateCronJob(current)
		if err != nil {
			unlock()
			fmt.Printf("pod security: release cronjob %s/%s: %v\n", namespace, cj.Name, err)
			continue
		}
		s.generateCronJobQuadlets(updated)
		unlock()
	}
}

// workloadTemplateBlocked reports whether the template violates the
// namespace's effective enforce level.
func workloadTemplateBlocked(s *Server, namespace string, meta *metav1.ObjectMeta, spec *corev1.PodSpec) bool {
	p := s.podSecurityPolicyFor(namespace)
	return s.podSecurityDetail(namespace, meta, spec, p.Enforce) != ""
}

// deploymentPodName is the pod name a Deployment or DaemonSet violation
// message names: its first replica, like the ReplicaSet controller does.
func deploymentPodName(name string) string {
	return quadlet.DeploymentInstanceName(name, 0)
}

// jobPodName is the pod name a Job or CronJob violation message names.
func jobPodName(name string) string {
	return name
}

// deploymentReplicaFailureCondition is the derived ReplicaFailure condition
// of a held-back Deployment.
func deploymentReplicaFailureCondition(dep *appsv1.Deployment, message string) appsv1.DeploymentCondition {
	since := dep.CreationTimestamp
	return appsv1.DeploymentCondition{
		Type:               appsv1.DeploymentReplicaFailure,
		Status:             corev1.ConditionTrue,
		LastUpdateTime:     since,
		LastTransitionTime: since,
		Reason:             "FailedCreate",
		Message:            fmt.Sprintf("pods %q is forbidden: %s", deploymentPodName(dep.Name), message),
	}
}
