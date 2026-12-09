package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/quadlet"
)

// isTableRequest returns true when kubectl (or any client) wants a Table response.
func isTableRequest(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "as=Table")
}

// table is a minimal meta.k8s.io/v1 Table that kubectl understands.
type table struct {
	Kind              string            `json:"kind"`
	APIVersion        string            `json:"apiVersion"`
	Metadata          map[string]string `json:"metadata"`
	ColumnDefinitions []columnDef       `json:"columnDefinitions,omitempty"`
	Rows              []tableRow        `json:"rows"`
}

type columnDef struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Format      string `json:"format,omitempty"`
	Description string `json:"description"`
	Priority    int    `json:"priority"`
}

type tableRow struct {
	Cells  []interface{} `json:"cells"`
	Object partialMeta   `json:"object"`
}

type partialMeta struct {
	Kind       string            `json:"kind"`
	APIVersion string            `json:"apiVersion"`
	Metadata   metav1.ObjectMeta `json:"metadata"`
}

func encodeTable(w http.ResponseWriter, t *table) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(t)
}

func newTable(rv string, cols []columnDef) *table {
	return &table{
		Kind:              "Table",
		APIVersion:        "meta.k8s.io/v1",
		Metadata:          map[string]string{"resourceVersion": rv},
		ColumnDefinitions: cols,
	}
}

// --- Node table ---

var nodeColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "Node name", Priority: 0},
	{Name: "Status", Type: "string", Description: "Node status", Priority: 0},
	{Name: "Roles", Type: "string", Description: "Node roles", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
	{Name: "Version", Type: "string", Description: "Kubelet version", Priority: 0},
	{Name: "Internal-IP", Type: "string", Description: "Internal IP address", Priority: 1},
	{Name: "External-IP", Type: "string", Description: "External IP address", Priority: 1},
	{Name: "OS-Image", Type: "string", Description: "OS image", Priority: 1},
	{Name: "Kernel-Version", Type: "string", Description: "Kernel version", Priority: 1},
	{Name: "Container-Runtime", Type: "string", Description: "Container runtime", Priority: 1},
}

// --- Pod table ---

var podColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "Pod name", Priority: 0},
	{Name: "Ready", Type: "string", Description: "Containers ready", Priority: 0},
	{Name: "Status", Type: "string", Description: "Pod phase", Priority: 0},
	{Name: "Restarts", Type: "string", Description: "Restart count", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
	{Name: "IP", Type: "string", Description: "Pod IP address", Priority: 1},
	{Name: "Node", Type: "string", Description: "Node name", Priority: 1},
}

func podsToTable(pods []*corev1.Pod, rv string) *table {
	t := newTable(rv, podColumns)
	for _, p := range pods {
		ready, total := 0, len(p.Status.ContainerStatuses)
		restarts := 0
		var lastFinished time.Time
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Ready {
				ready++
			}
			restarts += int(cs.RestartCount)
			if t := cs.LastTerminationState.Terminated; t != nil && !t.FinishedAt.IsZero() {
				if lastFinished.IsZero() || t.FinishedAt.Time.After(lastFinished) {
					lastFinished = t.FinishedAt.Time
				}
			}
		}
		if total == 0 {
			total = len(p.Spec.Containers)
		}
		// An app container is not started or ready until every init container
		// finished, even if a stale status still says it is. Native sidecars
		// are reported under initContainerStatuses and never count here.
		if initStatusCell(p) != "" {
			ready = 0
		}
		// kubectl shows the restart count and, once a container has a last
		// termination time, how long ago that was: "2 (5m ago)".
		restartsCell := fmt.Sprintf("%d", restarts)
		if restarts > 0 && !lastFinished.IsZero() {
			restartsCell = fmt.Sprintf("%d (%s ago)", restarts, age(lastFinished))
		}
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				p.Name,
				fmt.Sprintf("%d/%d", ready, total),
				podStatus(p),
				restartsCell,
				age(p.CreationTimestamp.Time),
				podIPCell(p),
				p.Spec.NodeName,
			},
			Object: partialMeta{Kind: "Pod", APIVersion: "v1", Metadata: p.ObjectMeta},
		})
	}
	return t
}

// podIPCell is the IP column kubectl shows with -o wide: the pod IP, or
// <none> before one is known.
func podIPCell(p *corev1.Pod) string {
	if p.Status.PodIP == "" {
		return "<none>"
	}
	return p.Status.PodIP
}

func podStatus(p *corev1.Pod) string {
	if p.DeletionTimestamp != nil {
		return "Terminating"
	}
	// The Secret/ConfigMap wait marker carries the reason a kubelet would
	// show, even before a container status exists or while init containers
	// have not started.
	if reason, _, ok := configWaitFromPod(p); ok {
		return reason
	}
	// A pod that cannot be placed (a missing claim, an unavailable device)
	// shows Pending in kubectl: it has no container to report yet.
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return "Pending"
		}
	}
	// Init containers have their own STATUS prefix, as in kubectl. Once all of
	// them finished (Initialized), the pod status falls through to the app
	// containers below.
	if init := initStatusCell(p); init != "" {
		return init
	}
	// Mimic kubectl: check container statuses for waiting/terminated reasons.
	// CrashLoopBackOff is the waiting reason while a crashed container waits
	// for its restart; once it runs again the pod shows Running, even though
	// its last run ended with an error.
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			return cs.State.Waiting.Reason
		}
		if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" {
			return cs.State.Terminated.Reason
		}
	}
	// kubectl shows a finished pod as Completed (the container's
	// terminated reason); keep that when no container status says so.
	if p.Status.Phase == corev1.PodSucceeded {
		return "Completed"
	}
	if p.Status.Phase != "" {
		return string(p.Status.Phase)
	}
	return "Pending"
}

// initStatusCell returns kubectl's Init:N/M, Init:Error or
// Init:CrashLoopBackOff status for a pod whose init containers are still
// running or failed. It returns "" once every init container has finished
// (plain init container completed, native sidecar started), or when the pod
// has no init containers.
func initStatusCell(p *corev1.Pod) string {
	if len(p.Spec.InitContainers) == 0 {
		return ""
	}
	statuses := make(map[string]corev1.ContainerStatus, len(p.Status.InitContainerStatuses))
	for _, cs := range p.Status.InitContainerStatuses {
		statuses[cs.Name] = cs
	}
	completed := 0
	failed := false
	crashLoop := false
	for _, c := range p.Spec.InitContainers {
		cs, ok := statuses[c.Name]
		if !ok {
			continue
		}
		if last := cs.LastTerminationState.Terminated; last != nil && last.ExitCode != 0 && cs.RestartCount > 0 {
			crashLoop = true
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			failed = true
			if cs.RestartCount > 0 {
				crashLoop = true
			}
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
			crashLoop = true
		}
		if initContainerFinished(c, cs) {
			completed++
		}
	}
	switch {
	case crashLoop:
		return "Init:CrashLoopBackOff"
	case failed:
		return "Init:Error"
	case completed < len(p.Spec.InitContainers):
		return fmt.Sprintf("Init:%d/%d", completed, len(p.Spec.InitContainers))
	default:
		return ""
	}
}

// initContainerFinished reports whether an init container no longer blocks the
// pod: a plain init container must have terminated with exit code 0, a native
// sidecar only has to have started.
func initContainerFinished(c corev1.Container, cs corev1.ContainerStatus) bool {
	if quadlet.IsNativeSidecar(c) {
		return cs.Started != nil && *cs.Started ||
			cs.State.Running != nil || cs.State.Terminated != nil
	}
	return cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0
}

// --- Service table ---

var svcColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Type", Type: "string", Priority: 0},
	{Name: "Cluster-IP", Type: "string", Priority: 0},
	{Name: "Port(s)", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func svcsToTable(svcs []*corev1.Service, rv string) *table {
	t := newTable(rv, svcColumns)
	for _, s := range svcs {
		ports := make([]string, len(s.Spec.Ports))
		for j, p := range s.Spec.Ports {
			// Match kubectl: a NodePort/LoadBalancer service renders each
			// port as "port:nodePort/protocol"; ClusterIP as "port/protocol".
			if p.NodePort != 0 && (s.Spec.Type == corev1.ServiceTypeNodePort || s.Spec.Type == corev1.ServiceTypeLoadBalancer) {
				ports[j] = fmt.Sprintf("%d:%d/%s", p.Port, p.NodePort, p.Protocol)
			} else {
				ports[j] = fmt.Sprintf("%d/%s", p.Port, p.Protocol)
			}
		}
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				s.Name,
				string(s.Spec.Type),
				s.Spec.ClusterIP,
				strings.Join(ports, ","),
				age(s.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "Service", APIVersion: "v1", Metadata: s.ObjectMeta},
		})
	}
	return t
}

// --- Endpoints and EndpointSlice tables ---

var endpointsColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "Endpoints name", Priority: 0},
	{Name: "Endpoints", Type: "string", Description: "Ready addresses and their ports", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

//lint:ignore SA1019 q8s serves core/v1 Endpoints on purpose (see endpoints.go).
func endpointsToTable(endpoints []*corev1.Endpoints, rv string) *table {
	t := newTable(rv, endpointsColumns)
	for _, ep := range endpoints {
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				ep.Name,
				endpointsCell(ep),
				age(ep.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "Endpoints", APIVersion: "v1", Metadata: ep.ObjectMeta},
		})
	}
	return t
}

// endpointsCell renders ready ip:port pairs the way kubectl does, showing at
// most three and then a "+ N more..." entry.
//
//lint:ignore SA1019 q8s serves core/v1 Endpoints on purpose (see endpoints.go).
func endpointsCell(ep *corev1.Endpoints) string {
	var values []string
	for _, subset := range ep.Subsets {
		for _, address := range subset.Addresses {
			for _, port := range subset.Ports {
				values = append(values, fmt.Sprintf("%s:%d", address.IP, port.Port))
			}
		}
	}
	return truncatedCell(values)
}

var endpointSliceColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "EndpointSlice name", Priority: 0},
	{Name: "AddressType", Type: "string", Description: "Type of address carried by this slice", Priority: 0},
	{Name: "Ports", Type: "string", Description: "Ports exposed by this slice", Priority: 0},
	{Name: "Endpoints", Type: "string", Description: "Addresses in this slice", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func endpointSlicesToTable(slices []*discoveryv1.EndpointSlice, rv string) *table {
	t := newTable(rv, endpointSliceColumns)
	for _, slice := range slices {
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				slice.Name,
				string(slice.AddressType),
				endpointSlicePortsCell(slice.Ports),
				endpointSliceEndpointsCell(slice),
				age(slice.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "EndpointSlice", APIVersion: "discovery.k8s.io/v1", Metadata: slice.ObjectMeta},
		})
	}
	return t
}

func endpointSlicePortsCell(ports []discoveryv1.EndpointPort) string {
	values := make([]string, 0, len(ports))
	for _, port := range ports {
		if port.Port == nil {
			continue
		}
		protocol := ""
		if port.Protocol != nil {
			protocol = string(*port.Protocol)
		}
		value := fmt.Sprintf("%d/%s", *port.Port, protocol)
		if port.Name != nil && *port.Name != "" {
			value = *port.Name + ":" + value
		}
		values = append(values, value)
	}
	return strings.Join(values, ",")
}

func endpointSliceEndpointsCell(slice *discoveryv1.EndpointSlice) string {
	values := make([]string, 0, len(slice.Endpoints))
	for _, endpoint := range slice.Endpoints {
		values = append(values, endpoint.Addresses...)
	}
	return truncatedCell(values)
}

func truncatedCell(values []string) string {
	const limit = 3
	if len(values) > limit {
		return strings.Join(values[:limit], ",") + fmt.Sprintf(" + %d more...", len(values)-limit)
	}
	return strings.Join(values, ",")
}

// --- Namespace table ---

var nsColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Status", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func namespacesToTable(nss []*corev1.Namespace, rv string) *table {
	t := newTable(rv, nsColumns)
	for _, ns := range nss {
		status := "Active"
		if ns.Status.Phase != "" {
			status = string(ns.Status.Phase)
		}
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{ns.Name, status, age(ns.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "Namespace", APIVersion: "v1", Metadata: ns.ObjectMeta},
		})
	}
	return t
}

// --- PVC table ---

var pvcColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Status", Type: "string", Priority: 0},
	{Name: "Volume", Type: "string", Priority: 0},
	{Name: "Capacity", Type: "string", Priority: 0},
	{Name: "Access Modes", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func pvcsToTable(pvcs []*corev1.PersistentVolumeClaim, rv string) *table {
	t := newTable(rv, pvcColumns)
	for _, pvc := range pvcs {
		capacity := ""
		if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
			capacity = q.String()
		}
		modes := make([]string, len(pvc.Spec.AccessModes))
		for i, m := range pvc.Spec.AccessModes {
			modes[i] = string(m)
		}
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				pvc.Name,
				string(pvc.Status.Phase),
				pvc.Spec.VolumeName,
				capacity,
				strings.Join(modes, ","),
				age(pvc.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1", Metadata: pvc.ObjectMeta},
		})
	}
	return t
}

// --- ConfigMap table ---

var cmColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Data", Type: "integer", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func configMapsToTable(cms []*corev1.ConfigMap, rv string) *table {
	t := newTable(rv, cmColumns)
	for _, cm := range cms {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{cm.Name, len(cm.Data), age(cm.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "ConfigMap", APIVersion: "v1", Metadata: cm.ObjectMeta},
		})
	}
	return t
}

// --- Secret table ---

var secretColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Type", Type: "string", Priority: 0},
	{Name: "Data", Type: "integer", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func secretsToTable(secrets []*corev1.Secret, rv string) *table {
	t := newTable(rv, secretColumns)
	for _, s := range secrets {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{s.Name, string(s.Type), len(s.Data), age(s.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "Secret", APIVersion: "v1", Metadata: s.ObjectMeta},
		})
	}
	return t
}

// --- ServiceAccount table ---

var serviceAccountColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Secrets", Type: "integer", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func serviceAccountsToTable(sas []*corev1.ServiceAccount, rv string) *table {
	t := newTable(rv, serviceAccountColumns)
	for _, sa := range sas {
		// q8s never creates token Secrets, so the SECRETS column is always
		// 0 even if a client stored a secrets list on the object.
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{sa.Name, 0, age(sa.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "ServiceAccount", APIVersion: "v1", Metadata: sa.ObjectMeta},
		})
	}
	return t
}

// --- Deployment table ---

var deploymentColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Ready", Type: "string", Priority: 0},
	{Name: "Up-to-date", Type: "integer", Priority: 0},
	{Name: "Available", Type: "integer", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func deploymentsToTable(deps []*appsv1.Deployment, rv string) *table {
	t := newTable(rv, deploymentColumns)
	for _, dep := range deps {
		desired := int32(1)
		if dep.Spec.Replicas != nil {
			desired = *dep.Spec.Replicas
		}
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				dep.Name,
				fmt.Sprintf("%d/%d", dep.Status.ReadyReplicas, desired),
				dep.Status.UpdatedReplicas,
				dep.Status.AvailableReplicas,
				age(dep.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "Deployment", APIVersion: "apps/v1", Metadata: dep.ObjectMeta},
		})
	}
	return t
}

// --- DaemonSet table ---

var daemonsetColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Desired", Type: "integer", Priority: 0},
	{Name: "Current", Type: "integer", Priority: 0},
	{Name: "Ready", Type: "integer", Priority: 0},
	{Name: "Up-to-date", Type: "integer", Priority: 0},
	{Name: "Available", Type: "integer", Priority: 0},
	{Name: "Node Selector", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func daemonsetsToTable(dss []*appsv1.DaemonSet, rv string) *table {
	t := newTable(rv, daemonsetColumns)
	for _, ds := range dss {
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				ds.Name,
				ds.Status.DesiredNumberScheduled,
				ds.Status.CurrentNumberScheduled,
				ds.Status.NumberReady,
				ds.Status.UpdatedNumberScheduled,
				ds.Status.NumberAvailable,
				daemonSetNodeSelectorCell(ds),
				age(ds.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "DaemonSet", APIVersion: "apps/v1", Metadata: ds.ObjectMeta},
		})
	}
	return t
}

// --- Stub tables (statefulsets/replicasets are always empty) ---

var statefulsetColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Ready", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func statefulsetsToTable(sss []*appsv1.StatefulSet, rv string) *table {
	return newTable(rv, statefulsetColumns)
}

var replicasetColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Desired", Type: "integer", Priority: 0},
	{Name: "Current", Type: "integer", Priority: 0},
	{Name: "Ready", Type: "integer", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func replicasetsToTable(rss []*appsv1.ReplicaSet, rv string) *table {
	return newTable(rv, replicasetColumns)
}

// --- Job table ---

var jobColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Completions", Type: "string", Priority: 0},
	{Name: "Duration", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func jobsToTable(jobs []*batchv1.Job, rv string) *table {
	t := newTable(rv, jobColumns)
	for _, j := range jobs {
		completions := fmt.Sprintf("%d/1", j.Status.Succeeded)
		dur := ""
		if j.Status.StartTime != nil {
			now := time.Now()
			end := now
			if j.Status.CompletionTime != nil {
				end = j.Status.CompletionTime.Time
			}
			// age() formats now-t, so pass now minus the run's duration.
			dur = age(now.Add(-end.Sub(j.Status.StartTime.Time)))
		}
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{j.Name, completions, dur, age(j.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "Job", APIVersion: "batch/v1", Metadata: j.ObjectMeta},
		})
	}
	return t
}

// --- CronJob table ---

var cronJobColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Schedule", Type: "string", Priority: 0},
	{Name: "Suspend", Type: "boolean", Priority: 0},
	{Name: "Active", Type: "integer", Priority: 0},
	{Name: "Last Schedule", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func cronJobsToTable(cjs []*batchv1.CronJob, rv string) *table {
	t := newTable(rv, cronJobColumns)
	for _, cj := range cjs {
		suspend := cj.Spec.Suspend != nil && *cj.Spec.Suspend
		active := len(cj.Status.Active)
		lastSchedule := "<none>"
		if cj.Status.LastScheduleTime != nil {
			lastSchedule = age(cj.Status.LastScheduleTime.Time)
		}
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{cj.Name, cj.Spec.Schedule, suspend, active, lastSchedule, age(cj.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "CronJob", APIVersion: "batch/v1", Metadata: cj.ObjectMeta},
		})
	}
	return t
}

// --- Ingress table ---

var ingressColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Priority: 0},
	{Name: "Class", Type: "string", Priority: 0},
	{Name: "Hosts", Type: "string", Priority: 0},
	{Name: "Address", Type: "string", Priority: 0},
	{Name: "Ports", Type: "string", Priority: 0},
	{Name: "Age", Type: "string", Priority: 0},
}

func ingressesToTable(ings []*networkingv1.Ingress, rv string) *table {
	t := newTable(rv, ingressColumns)
	for _, ing := range ings {
		class := "<none>"
		if ing.Spec.IngressClassName != nil {
			class = *ing.Spec.IngressClassName
		}
		var hosts []string
		for _, rule := range ing.Spec.Rules {
			if rule.Host != "" {
				hosts = append(hosts, rule.Host)
			}
		}
		hostStr := "*"
		if len(hosts) > 0 {
			hostStr = strings.Join(hosts, ",")
		}
		var addrs []string
		for _, lbIng := range ing.Status.LoadBalancer.Ingress {
			if lbIng.IP != "" {
				addrs = append(addrs, lbIng.IP)
			}
			if lbIng.Hostname != "" {
				addrs = append(addrs, lbIng.Hostname)
			}
		}
		ports := "80"
		if len(ing.Spec.TLS) > 0 {
			ports = "80, 443"
		}
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{ing.Name, class, hostStr, strings.Join(addrs, ","), ports, age(ing.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "Ingress", APIVersion: "networking.k8s.io/v1", Metadata: ing.ObjectMeta},
		})
	}
	return t
}

// --- RBAC tables ---

var roleColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "Role name", Priority: 0},
	{Name: "Created At", Type: "string", Description: "Time since creation", Priority: 0},
}

func rolesToTable(roles []*rbacv1.Role, rv string) *table {
	t := newTable(rv, roleColumns)
	for _, role := range roles {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{role.Name, role.CreationTimestamp.UTC().Format(time.RFC3339)},
			Object: partialMeta{Kind: "Role", APIVersion: rbacAPIVersion, Metadata: role.ObjectMeta},
		})
	}
	return t
}

var clusterRoleColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "ClusterRole name", Priority: 0},
	{Name: "Created At", Type: "string", Description: "Time since creation", Priority: 0},
}

func clusterRolesToTable(roles []*rbacv1.ClusterRole, rv string) *table {
	t := newTable(rv, clusterRoleColumns)
	for _, role := range roles {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{role.Name, role.CreationTimestamp.UTC().Format(time.RFC3339)},
			Object: partialMeta{Kind: "ClusterRole", APIVersion: rbacAPIVersion, Metadata: role.ObjectMeta},
		})
	}
	return t
}

var roleBindingColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "RoleBinding name", Priority: 0},
	{Name: "Role", Type: "string", Description: "Role reference", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func roleBindingRoleCell(rb *rbacv1.RoleBinding) string {
	return rb.RoleRef.Kind + "/" + rb.RoleRef.Name
}

func roleBindingsToTable(bindings []*rbacv1.RoleBinding, rv string) *table {
	t := newTable(rv, roleBindingColumns)
	for _, rb := range bindings {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{rb.Name, roleBindingRoleCell(rb), age(rb.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "RoleBinding", APIVersion: rbacAPIVersion, Metadata: rb.ObjectMeta},
		})
	}
	return t
}

var clusterRoleBindingColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "ClusterRoleBinding name", Priority: 0},
	{Name: "Role", Type: "string", Description: "Role reference", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func clusterRoleBindingsToTable(bindings []*rbacv1.ClusterRoleBinding, rv string) *table {
	t := newTable(rv, clusterRoleBindingColumns)
	for _, crb := range bindings {
		t.Rows = append(t.Rows, tableRow{
			Cells:  []interface{}{crb.Name, crb.RoleRef.Kind + "/" + crb.RoleRef.Name, age(crb.CreationTimestamp.Time)},
			Object: partialMeta{Kind: "ClusterRoleBinding", APIVersion: rbacAPIVersion, Metadata: crb.ObjectMeta},
		})
	}
	return t
}

// --- Event table ---

var eventColumns = []columnDef{
	{Name: "Last Seen", Type: "string", Priority: 0},
	{Name: "Type", Type: "string", Priority: 0},
	{Name: "Reason", Type: "string", Priority: 0},
	{Name: "Object", Type: "string", Priority: 0},
	{Name: "Message", Type: "string", Priority: 0},
}

func eventsToTable(evs []*corev1.Event, rv string) *table {
	t := newTable(rv, eventColumns)
	for _, e := range evs {
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				age(e.LastTimestamp.Time),
				e.Type,
				e.Reason,
				fmt.Sprintf("%s/%s", strings.ToLower(e.InvolvedObject.Kind), e.InvolvedObject.Name),
				e.Message,
			},
			Object: partialMeta{Kind: "Event", APIVersion: "v1", Metadata: e.ObjectMeta},
		})
	}
	return t
}

// --- Helpers ---

func age(t time.Time) string {
	if t.IsZero() {
		return "<unknown>"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
