package server

import (
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

// fieldGetter reads one supported field of an object as the string a field
// selector compares against.
type fieldGetter func(metav1.Object) string

var metadataFieldGetters = map[string]fieldGetter{
	"metadata.name":      func(o metav1.Object) string { return o.GetName() },
	"metadata.namespace": func(o metav1.Object) string { return o.GetNamespace() },
}

func withMetadataFields(extra map[string]fieldGetter) map[string]fieldGetter {
	all := make(map[string]fieldGetter, len(metadataFieldGetters)+len(extra))
	for name, get := range metadataFieldGetters {
		all[name] = get
	}
	for name, get := range extra {
		all[name] = get
	}
	return all
}

func podField(get func(*corev1.Pod) string) fieldGetter {
	return func(o metav1.Object) string {
		if pod, ok := o.(*corev1.Pod); ok {
			return get(pod)
		}
		return ""
	}
}

func secretField(get func(*corev1.Secret) string) fieldGetter {
	return func(o metav1.Object) string {
		if secret, ok := o.(*corev1.Secret); ok {
			return get(secret)
		}
		return ""
	}
}

func namespaceField(get func(*corev1.Namespace) string) fieldGetter {
	return func(o metav1.Object) string {
		if ns, ok := o.(*corev1.Namespace); ok {
			return get(ns)
		}
		return ""
	}
}

func nodeField(get func(*corev1.Node) string) fieldGetter {
	return func(o metav1.Object) string {
		if node, ok := o.(*corev1.Node); ok {
			return get(node)
		}
		return ""
	}
}

func jobField(get func(*batchv1.Job) string) fieldGetter {
	return func(o metav1.Object) string {
		if job, ok := o.(*batchv1.Job); ok {
			return get(job)
		}
		return ""
	}
}

func replicaSetField(get func(*appsv1.ReplicaSet) string) fieldGetter {
	return func(o metav1.Object) string {
		if rs, ok := o.(*appsv1.ReplicaSet); ok {
			return get(rs)
		}
		return ""
	}
}

func eventField(get func(*corev1.Event) string) fieldGetter {
	return func(o metav1.Object) string {
		if ev, ok := o.(*corev1.Event); ok {
			return get(ev)
		}
		return ""
	}
}

// kindFieldGetters is the per-kind field table of kube-apiserver. A kind that
// is not listed supports only metadata.name and metadata.namespace, which is
// also the rule for custom resources and CustomResourceDefinitions.
var kindFieldGetters = map[string]map[string]fieldGetter{
	"Pod": withMetadataFields(map[string]fieldGetter{
		"spec.nodeName": podField(func(p *corev1.Pod) string { return p.Spec.NodeName }),
		"spec.restartPolicy": podField(func(p *corev1.Pod) string {
			return string(p.Spec.RestartPolicy)
		}),
		"spec.schedulerName": podField(func(p *corev1.Pod) string {
			return p.Spec.SchedulerName
		}),
		"spec.serviceAccountName": podField(func(p *corev1.Pod) string {
			return p.Spec.ServiceAccountName
		}),
		"spec.hostNetwork": podField(func(p *corev1.Pod) string {
			return strconv.FormatBool(p.Spec.HostNetwork)
		}),
		"status.phase": podField(func(p *corev1.Pod) string {
			return string(p.Status.Phase)
		}),
		"status.podIP": podField(func(p *corev1.Pod) string {
			return p.Status.PodIP
		}),
		"status.nominatedNodeName": podField(func(p *corev1.Pod) string {
			return p.Status.NominatedNodeName
		}),
	}),
	"Secret": withMetadataFields(map[string]fieldGetter{
		"type": secretField(func(s *corev1.Secret) string { return string(s.Type) }),
	}),
	"Namespace": withMetadataFields(map[string]fieldGetter{
		"status.phase": namespaceField(func(ns *corev1.Namespace) string {
			return string(ns.Status.Phase)
		}),
	}),
	"Node": withMetadataFields(map[string]fieldGetter{
		"spec.unschedulable": nodeField(func(n *corev1.Node) string {
			if n.Spec.Unschedulable {
				return "true"
			}
			return "false"
		}),
	}),
	"Job": withMetadataFields(map[string]fieldGetter{
		"status.successful": jobField(func(j *batchv1.Job) string {
			return strconv.FormatInt(int64(j.Status.Succeeded), 10)
		}),
	}),
	"ReplicaSet": withMetadataFields(map[string]fieldGetter{
		"status.replicas": replicaSetField(func(rs *appsv1.ReplicaSet) string {
			return strconv.FormatInt(int64(rs.Status.Replicas), 10)
		}),
	}),
	"Event": withMetadataFields(map[string]fieldGetter{
		"involvedObject.kind": eventField(func(ev *corev1.Event) string {
			return ev.InvolvedObject.Kind
		}),
		"involvedObject.namespace": eventField(func(ev *corev1.Event) string {
			return ev.InvolvedObject.Namespace
		}),
		"involvedObject.name": eventField(func(ev *corev1.Event) string {
			return ev.InvolvedObject.Name
		}),
		"involvedObject.apiVersion": eventField(func(ev *corev1.Event) string {
			return ev.InvolvedObject.APIVersion
		}),
		"reason": eventField(func(ev *corev1.Event) string { return ev.Reason }),
		"reportingComponent": eventField(func(ev *corev1.Event) string {
			return ev.ReportingController
		}),
		"source": eventField(func(ev *corev1.Event) string { return ev.Source.Component }),
		"type":   eventField(func(ev *corev1.Event) string { return ev.Type }),
	}),
}

// eventIgnoredFields are accepted for events but not evaluated. q8s records
// some events before the object's UID is known, and name plus kind is unique,
// so dropping involvedObject.uid (which kubectl describe sends) keeps an
// object's events visible. resourceVersion and fieldPath cannot be evaluated
// on the synthetic event either. The other event fields are filters.
var eventIgnoredFields = map[string]bool{
	"involvedObject.uid":             true,
	"involvedObject.resourceVersion": true,
	"involvedObject.fieldPath":       true,
}

func fieldGettersFor(kind string) map[string]fieldGetter {
	if getters, ok := kindFieldGetters[kind]; ok {
		return getters
	}
	return metadataFieldGetters
}

// fieldSelector is a parsed fieldSelector together with the field table of
// the resource kind it applies to.
type fieldSelector struct {
	selector fields.Selector
	kind     string
}

func (f fieldSelector) empty() bool {
	return f.selector == nil || f.selector.Empty()
}

func (f fieldSelector) matches(o metav1.Object) bool {
	if f.empty() {
		return true
	}
	getters := fieldGettersFor(f.kind)
	set := make(fields.Set, len(getters))
	for name, get := range getters {
		set[name] = get(o)
	}
	return f.selector.Matches(set)
}

// parseFieldSelector parses a fieldSelector query value with the Kubernetes
// parser and checks every term against the fields the kind supports. An empty
// value selects everything. A malformed value and an unsupported field are
// errors the caller answers with 400, as kube-apiserver does. kind "" is for
// custom resources and others that support only metadata.name and
// metadata.namespace.
func parseFieldSelector(sel, kind string) (fieldSelector, error) {
	if strings.TrimSpace(sel) == "" {
		return fieldSelector{selector: fields.Everything(), kind: kind}, nil
	}
	selector, err := fields.ParseSelector(sel)
	if err != nil {
		return fieldSelector{}, fmt.Errorf("unable to parse fieldSelector: %s", err.Error())
	}
	getters := fieldGettersFor(kind)
	for _, req := range selector.Requirements() {
		if _, ok := getters[req.Field]; ok {
			continue
		}
		if kind == "Event" && eventIgnoredFields[req.Field] {
			continue
		}
		return fieldSelector{}, fmt.Errorf("field label not supported: %s", req.Field)
	}
	if kind == "Event" {
		selector, err = selector.Transform(func(field, value string) (string, string, error) {
			if eventIgnoredFields[field] {
				return "", "", nil
			}
			return field, value, nil
		})
		if err != nil {
			return fieldSelector{}, fmt.Errorf("unable to parse fieldSelector: %s", err.Error())
		}
	}
	return fieldSelector{selector: selector, kind: kind}, nil
}
