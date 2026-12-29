package server

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/inf.v0"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"q8s/internal/quadlet"
)

// Supported downward API env field paths and resource names. Kubernetes
// accepts exactly these for env valueFrom.fieldRef and
// valueFrom.resourceFieldRef; q8s rejects anything else with 422 instead of
// rendering an empty Environment= line.
const (
	downwardFieldMetadataName      = "metadata.name"
	downwardFieldMetadataNamespace = "metadata.namespace"
	downwardFieldMetadataUID       = "metadata.uid"
	downwardFieldMetadataLabels    = "metadata.labels['<KEY>']"
	downwardFieldMetadataAnnots    = "metadata.annotations['<KEY>']"
	downwardFieldSpecNodeName      = "spec.nodeName"
	downwardFieldServiceAccount    = "spec.serviceAccountName"
	downwardFieldHostIP            = "status.hostIP"
	downwardFieldHostIPs           = "status.hostIPs"
	downwardFieldPodIP             = "status.podIP"
	downwardFieldPodIPs            = "status.podIPs"

	downwardLabelPrefix      = "metadata.labels['"
	downwardAnnotationPrefix = "metadata.annotations['"

	// Whole-map form fields. A downwardAPI volume can write a whole label or
	// annotation map as one key="value" line per entry; the single-key form
	// above writes one unquoted value.
	downwardFieldMetadataLabelsMap      = "metadata.labels"
	downwardFieldMetadataAnnotationsMap = "metadata.annotations"
)

var downwardEnvFieldPaths = []string{
	downwardFieldMetadataName,
	downwardFieldMetadataNamespace,
	downwardFieldMetadataUID,
	downwardFieldMetadataLabels,
	downwardFieldMetadataAnnots,
	downwardFieldSpecNodeName,
	downwardFieldServiceAccount,
	downwardFieldHostIP,
	downwardFieldHostIPs,
	downwardFieldPodIP,
	downwardFieldPodIPs,
}

var downwardEnvResourceFields = []string{
	"limits.cpu",
	"limits.memory",
	"limits.ephemeral-storage",
	"requests.cpu",
	"requests.memory",
	"requests.ephemeral-storage",
}

// downwardVolumeFieldPaths are the ObjectFieldSelector paths Kubernetes
// allows in a downwardAPI volume. Unlike env, a volume cannot expose the pod
// status or the pod spec fields (status.podIP, status.hostIP, spec.nodeName,
// spec.serviceAccountName); Kubernetes rejects them and so does q8s.
var downwardVolumeFieldPaths = []string{
	downwardFieldMetadataAnnotationsMap,
	downwardFieldMetadataAnnots,
	downwardFieldMetadataLabelsMap,
	downwardFieldMetadataLabels,
	downwardFieldMetadataName,
	downwardFieldMetadataNamespace,
	downwardFieldMetadataUID,
}

// downwardMapFile renders a whole label or annotation map the way Kubernetes
// writes it into a downwardAPI file: one key="value" line per entry, keys
// sorted, the value quoted with Go %q semantics.
func downwardMapFile(values map[string]string) []byte {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, fmt.Sprintf("%s=%q", key, values[key]))
	}
	return []byte(strings.Join(lines, "\n"))
}

// downwardQuotedList renders a supported-values list the way the Kubernetes
// API does, each value in double quotes.
func downwardQuotedList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}
	return strings.Join(quoted, ", ")
}

// downwardMapKey reports whether fieldPath is metadata.labels['key'] or
// metadata.annotations['key'] and returns key. Only the single-quoted form
// Kubernetes allows is accepted; bare metadata.labels is not.
func downwardMapKey(fieldPath, prefix string) (string, bool) {
	if !strings.HasPrefix(fieldPath, prefix) || !strings.HasSuffix(fieldPath, "']") {
		return "", false
	}
	key := fieldPath[len(prefix) : len(fieldPath)-2]
	// A single quoted key cannot itself contain a quote or bracket; a value
	// such as metadata.labels['a']['b'] is not one of the supported forms.
	if key == "" || strings.ContainsAny(key, "'[]") {
		return "", false
	}
	return key, true
}

// validatePodEnvSources checks every env valueFrom in spec. fieldPath is the
// location of the pod spec in the object (spec, spec.template.spec, ...) and
// prefixes the Kubernetes-style message. denied lists supported field paths
// this workload kind cannot resolve when its unit is rendered, with the reason
// shown in the message.
func validatePodEnvSources(fieldPath string, spec *corev1.PodSpec, denied map[string]string) error {
	if spec == nil {
		return nil
	}
	containerNames := make(map[string]bool, len(spec.Containers)+len(spec.InitContainers))
	for _, c := range quadlet.AllContainers(spec) {
		containerNames[c.Name] = true
	}
	targets := []struct {
		field string
		list  []corev1.Container
	}{
		{fieldPath + ".initContainers", spec.InitContainers},
		{fieldPath + ".containers", spec.Containers},
	}
	for _, target := range targets {
		for i := range target.list {
			c := &target.list[i]
			for j := range c.Env {
				src := c.Env[j].ValueFrom
				if src == nil {
					continue
				}
				field := fmt.Sprintf("%s[%d].env[%d].valueFrom", target.field, i, j)
				sources := 0
				for _, set := range []bool{
					src.ConfigMapKeyRef != nil,
					src.SecretKeyRef != nil,
					src.FieldRef != nil,
					src.ResourceFieldRef != nil,
				} {
					if set {
						sources++
					}
				}
				switch {
				case sources == 0:
					return fmt.Errorf("%s: Required value: must specify one of: configMapKeyRef, secretKeyRef, fieldRef, resourceFieldRef", field)
				case sources > 1:
					return fmt.Errorf("%s: Forbidden: may not have more than one field specified at a time", field)
				}
				if ref := src.FieldRef; ref != nil {
					if err := validateEnvFieldRef(field+".fieldRef", ref, denied); err != nil {
						return err
					}
				}
				if ref := src.ResourceFieldRef; ref != nil {
					if err := validateEnvResourceFieldRef(field+".resourceFieldRef", ref, containerNames); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func validateEnvFieldRef(field string, ref *corev1.ObjectFieldSelector, denied map[string]string) error {
	if ref.APIVersion != "" && ref.APIVersion != "v1" {
		return fmt.Errorf("%s.apiVersion: Invalid value: %q: not a valid version", field, ref.APIVersion)
	}
	if ref.FieldPath == "" {
		return fmt.Errorf("%s.fieldPath: Required value: must specify a fieldPath", field)
	}
	path := ref.FieldPath
	_, labelKey := downwardMapKey(path, downwardLabelPrefix)
	_, annotationKey := downwardMapKey(path, downwardAnnotationPrefix)
	supported := labelKey || annotationKey
	for _, candidate := range downwardEnvFieldPaths {
		if path == candidate {
			supported = true
			break
		}
	}
	if !supported {
		return fmt.Errorf("%s.fieldPath: Unsupported value: %q: supported values: %s", field, path, downwardQuotedList(downwardEnvFieldPaths))
	}
	if reason, ok := denied[path]; ok {
		return fmt.Errorf("%s.fieldPath: Unsupported value: %q: %s", field, path, reason)
	}
	return nil
}

func validateEnvResourceFieldRef(field string, ref *corev1.ResourceFieldSelector, containerNames map[string]bool) error {
	if ref.Resource == "" {
		return fmt.Errorf("%s.resource: Required value: must specify a resource", field)
	}
	supported := false
	for _, candidate := range downwardEnvResourceFields {
		if ref.Resource == candidate {
			supported = true
			break
		}
	}
	if !supported {
		return fmt.Errorf("%s.resource: Unsupported value: %q: supported values: %s", field, ref.Resource, downwardQuotedList(downwardEnvResourceFields))
	}
	if ref.Divisor.Sign() < 0 {
		return fmt.Errorf("%s.divisor: Invalid value: %q: divisor must be positive", field, ref.Divisor.String())
	}
	if ref.ContainerName != "" && !containerNames[ref.ContainerName] {
		return fmt.Errorf("%s.containerName: Invalid value: %q: must be the name of a container of the pod", field, ref.ContainerName)
	}
	return nil
}

// validateDownwardAPIVolumeItems checks the items of a downwardAPI volume.
// field is the location of the volume source (spec.volumes[0].downwardAPI or
// a projected source) and prefixes the Kubernetes-style message.
func validateDownwardAPIVolumeItems(field string, defaultMode *int32, items []corev1.DownwardAPIVolumeFile, spec *corev1.PodSpec, denied map[string]string) error {
	if defaultMode != nil && (*defaultMode < 0 || *defaultMode > 0777) {
		return fmt.Errorf("%s.defaultMode: Invalid value: %d: must be between 0 and 0777", field, *defaultMode)
	}
	containerNames := make(map[string]bool)
	if spec != nil {
		for _, c := range quadlet.AllContainers(spec) {
			containerNames[c.Name] = true
		}
	}
	for i := range items {
		item := &items[i]
		itemField := fmt.Sprintf("%s.items[%d]", field, i)
		if item.User != nil && *item.User < 0 {
			return fmt.Errorf("%s.user: Invalid value: %d: must be greater than or equal to 0", itemField, *item.User)
		}
		if _, err := quadlet.ProjectedVolumeItemPath(item.Path); err != nil {
			return fmt.Errorf("%s.path: Invalid value: %q: %v", itemField, item.Path, err)
		}
		if item.Mode != nil && (*item.Mode < 0 || *item.Mode > 0777) {
			return fmt.Errorf("%s.mode: Invalid value: %d: must be between 0 and 0777", itemField, *item.Mode)
		}
		switch {
		case item.FieldRef != nil && item.ResourceFieldRef != nil:
			return fmt.Errorf("%s: Forbidden: may not have more than one field specified at a time", itemField)
		case item.FieldRef != nil:
			if err := validateVolumeFieldRef(itemField+".fieldRef", item.FieldRef, denied); err != nil {
				return err
			}
		case item.ResourceFieldRef != nil:
			if err := validateVolumeResourceFieldRef(itemField+".resourceFieldRef", item.ResourceFieldRef, containerNames); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s: Required value: must specify one of: fieldRef, resourceFieldRef", itemField)
		}
	}
	return nil
}

// validateVolumeFieldRef checks a downwardAPI volume fieldRef against the
// paths Kubernetes allows in a volume. It rejects status.podIP and the other
// env-only paths with the Kubernetes supported-values message.
func validateVolumeFieldRef(field string, ref *corev1.ObjectFieldSelector, denied map[string]string) error {
	if ref.APIVersion != "" && ref.APIVersion != "v1" {
		return fmt.Errorf("%s.apiVersion: Invalid value: %q: not a valid version", field, ref.APIVersion)
	}
	if ref.FieldPath == "" {
		return fmt.Errorf("%s.fieldPath: Required value: must specify a fieldPath", field)
	}
	supported := false
	for _, candidate := range downwardVolumeFieldPaths {
		if ref.FieldPath == candidate {
			supported = true
			break
		}
	}
	if _, ok := downwardMapKey(ref.FieldPath, downwardLabelPrefix); ok {
		supported = true
	}
	if _, ok := downwardMapKey(ref.FieldPath, downwardAnnotationPrefix); ok {
		supported = true
	}
	if !supported {
		return fmt.Errorf("%s.fieldPath: Unsupported value: %q: supported values: %s", field, ref.FieldPath, downwardQuotedList(downwardVolumeFieldPaths))
	}
	if reason, ok := denied[ref.FieldPath]; ok {
		return fmt.Errorf("%s.fieldPath: Unsupported value: %q: %s", field, ref.FieldPath, reason)
	}
	return nil
}

// validateVolumeResourceFieldRef checks a downwardAPI volume
// resourceFieldRef. Kubernetes requires containerName there, because a volume
// has no implicit container context.
func validateVolumeResourceFieldRef(field string, ref *corev1.ResourceFieldSelector, containerNames map[string]bool) error {
	if ref.ContainerName == "" {
		return fmt.Errorf("%s.containerName: Required value: must specify a containerName in a downwardAPI volume", field)
	}
	return validateEnvResourceFieldRef(field, ref, containerNames)
}

// cronJobPodSpecValidation rejects the downward API env field paths whose
// value is only known when a CronJob run starts. A hostNetwork run pod always
// reports the node InternalIP, so its pod address stays resolvable.
func cronJobPodSpecValidation(spec *corev1.PodSpec) podSpecValidation {
	denied := map[string]string{
		downwardFieldMetadataName: "the pod name of a CronJob run is only known when the run starts",
		downwardFieldMetadataUID:  "the pod UID of a CronJob run is only known when the run starts",
	}
	if spec == nil || (!spec.HostNetwork && !quadlet.PodNetworkIsolated(spec)) {
		reason := "the pod address of a CronJob run is only known when the run starts"
		denied[downwardFieldPodIP] = reason
		denied[downwardFieldPodIPs] = reason
	}
	return podSpecValidation{
		fieldPath: "spec.jobTemplate.spec.template.spec",
		envDenied: denied,
		volumeDenied: map[string]string{
			downwardFieldMetadataName: "the pod name of a CronJob run is only known when the run starts",
			downwardFieldMetadataUID:  "the pod UID of a CronJob run is only known when the run starts",
		},
	}
}

// downwardEnvFacts is what an env valueFrom.fieldRef or
// valueFrom.resourceFieldRef resolves from when the unit is rendered. The
// known flags distinguish a value that is genuinely not known yet (a CronJob
// run's pod name) from an empty label value, which Kubernetes also reports as
// an empty string.
type downwardEnvFacts struct {
	namespace      string
	name           string
	nameKnown      bool
	uid            string
	uidKnown       bool
	labels         map[string]string
	annotations    map[string]string
	nodeName       string
	serviceAccount string
	hostIP         string
	hostIPs        []string
	podIP          string
	podIPKnown     bool
	podIPs         []string
}

func downwardServiceAccount(name string) string {
	// Kubernetes defaults an unset serviceAccountName to "default" before the
	// pod exists, so the downward API reports "default", not "".
	if name == "" {
		return "default"
	}
	return name
}

func downwardCopyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// downwardPodIPs normalizes the pod address and its list. fallback is used
// when the status carries no address at all (a hostNetwork pod reports the
// node IP, which q8s already knows).
func downwardPodIPs(ip string, ips []corev1.PodIP, fallback string) (string, []string, bool) {
	list := make([]string, 0, len(ips))
	for _, candidate := range ips {
		if normalized, ok := normalizePodIPv4(candidate.IP); ok {
			list = append(list, normalized)
		}
	}
	if normalized, ok := normalizePodIPv4(ip); ok {
		ip = normalized
	} else {
		ip = ""
	}
	if ip == "" && len(list) > 0 {
		ip = list[0]
	}
	if ip == "" {
		if normalized, ok := normalizePodIPv4(fallback); ok {
			ip = normalized
		}
	}
	if len(list) == 0 && ip != "" {
		list = []string{ip}
	}
	return ip, list, ip != ""
}

func (f *downwardEnvFacts) setPodIPs(ip string, ips []corev1.PodIP, fallback string) {
	f.podIP, f.podIPs, f.podIPKnown = downwardPodIPs(ip, ips, fallback)
}

func (f *downwardEnvFacts) setHostIPs(ip string, ips []corev1.HostIP) {
	list := make([]string, 0, len(ips))
	for _, candidate := range ips {
		if candidate.IP != "" {
			list = append(list, candidate.IP)
		}
	}
	if ip == "" && len(list) > 0 {
		ip = list[0]
	}
	if ip == "" {
		ip = getInternalIP()
	}
	if len(list) == 0 {
		list = []string{ip}
	}
	f.hostIP = ip
	f.hostIPs = list
}

func (f *downwardEnvFacts) setNodeIPs() {
	ip := getInternalIP()
	f.hostIP = ip
	f.hostIPs = []string{ip}
}

// downwardEnvFactsForPod reads the facts of a Pod being rendered. A replica
// Pod carries its own name, UID and address, never the Deployment's. A pod
// that is not stored yet (a Deployment template in RestoreEnvFiles) falls back
// to the stored instance with the same name so metadata.uid is available.
func (s *Server) downwardEnvFactsForPod(pod *corev1.Pod) downwardEnvFacts {
	if pod.UID == "" && s.config.Store != nil {
		if current, err := s.config.Store.GetPod(pod.Namespace, pod.Name); err == nil {
			pod = current
		}
	}
	facts := downwardEnvFacts{
		namespace:      pod.Namespace,
		name:           pod.Name,
		nameKnown:      true,
		uid:            string(pod.UID),
		uidKnown:       pod.UID != "",
		labels:         pod.Labels,
		annotations:    pod.Annotations,
		nodeName:       pod.Spec.NodeName,
		serviceAccount: downwardServiceAccount(pod.Spec.ServiceAccountName),
	}
	if facts.nodeName == "" {
		facts.nodeName = nodeName()
	}
	facts.setHostIPs(pod.Status.HostIP, pod.Status.HostIPs)
	if quadlet.PodNetworkIsolated(&pod.Spec) {
		facts.podIP = ""
		facts.podIPs = nil
		facts.podIPKnown = true
		return facts
	}
	fallback := ""
	if pod.Spec.HostNetwork {
		fallback = getInternalIP()
	}
	facts.setPodIPs(pod.Status.PodIP, pod.Status.PodIPs, fallback)
	return facts
}

// downwardEnvFactsForJob reads the facts of a Job's derived run pod. The run
// pod is named <job>-run and its UID and fixed address are derived from the
// stored Job before the unit is rendered.
func downwardEnvFactsForJob(job *batchv1.Job) downwardEnvFacts {
	template := job.Spec.Template
	labels := downwardCopyMap(template.Labels)
	if labels == nil {
		labels = make(map[string]string, 2)
	}
	labels[jobNameLabel] = job.Name
	labels[batchJobNameLabel] = job.Name
	facts := downwardEnvFacts{
		namespace:      job.Namespace,
		name:           job.Name + jobPodSuffix,
		nameKnown:      true,
		uid:            string(jobPodUID(job)),
		uidKnown:       true,
		labels:         labels,
		annotations:    template.Annotations,
		nodeName:       nodeName(),
		serviceAccount: downwardServiceAccount(template.Spec.ServiceAccountName),
	}
	facts.setNodeIPs()
	if quadlet.PodNetworkIsolated(&template.Spec) {
		facts.podIP = ""
		facts.podIPs = nil
		facts.podIPKnown = true
		return facts
	}
	fallback := ""
	ip := ""
	if template.Spec.HostNetwork {
		fallback = getInternalIP()
	} else {
		ip = job.Annotations[quadlet.AnnotationPodIP]
	}
	facts.setPodIPs(ip, nil, fallback)
	return facts
}

// downwardEnvFactsForCronJob reads the facts of a CronJob's pod template. The
// run pod's name and UID are only known when the timer fires, so they stay
// unknown here and validation rejects those field paths.
func downwardEnvFactsForCronJob(cj *batchv1.CronJob) downwardEnvFacts {
	template := cj.Spec.JobTemplate.Spec.Template
	facts := downwardEnvFacts{
		namespace:      cj.Namespace,
		labels:         template.Labels,
		annotations:    template.Annotations,
		nodeName:       nodeName(),
		serviceAccount: downwardServiceAccount(template.Spec.ServiceAccountName),
	}
	facts.setNodeIPs()
	if template.Spec.HostNetwork {
		facts.setPodIPs("", nil, getInternalIP())
	} else if quadlet.PodNetworkIsolated(&template.Spec) {
		facts.podIP = ""
		facts.podIPs = nil
		facts.podIPKnown = true
	}
	return facts
}

// downwardFieldRefValue resolves one env valueFrom.fieldRef.
func downwardFieldRefValue(facts downwardEnvFacts, ref *corev1.ObjectFieldSelector) (string, error) {
	unknown := func() (string, error) {
		return "", fmt.Errorf("fieldRef.fieldPath %q is not known when the unit is rendered", ref.FieldPath)
	}
	if ref.APIVersion != "" && ref.APIVersion != "v1" {
		return "", fmt.Errorf("fieldRef.apiVersion %q is not supported", ref.APIVersion)
	}
	if key, ok := downwardMapKey(ref.FieldPath, downwardLabelPrefix); ok {
		return facts.labels[key], nil
	}
	if key, ok := downwardMapKey(ref.FieldPath, downwardAnnotationPrefix); ok {
		return facts.annotations[key], nil
	}
	switch ref.FieldPath {
	case downwardFieldMetadataName:
		if !facts.nameKnown {
			return unknown()
		}
		return facts.name, nil
	case downwardFieldMetadataNamespace:
		return facts.namespace, nil
	case downwardFieldMetadataUID:
		if !facts.uidKnown {
			return unknown()
		}
		return facts.uid, nil
	case downwardFieldSpecNodeName:
		if facts.nodeName == "" {
			return unknown()
		}
		return facts.nodeName, nil
	case downwardFieldServiceAccount:
		return facts.serviceAccount, nil
	case downwardFieldHostIP:
		if facts.hostIP == "" {
			return unknown()
		}
		return facts.hostIP, nil
	case downwardFieldHostIPs:
		if len(facts.hostIPs) == 0 {
			return unknown()
		}
		return strings.Join(facts.hostIPs, ","), nil
	case downwardFieldPodIP:
		if !facts.podIPKnown {
			return unknown()
		}
		return facts.podIP, nil
	case downwardFieldPodIPs:
		if !facts.podIPKnown {
			return unknown()
		}
		return strings.Join(facts.podIPs, ","), nil
	}
	return "", fmt.Errorf("fieldRef.fieldPath %q is not supported", ref.FieldPath)
}

// nodeCapacityQuantity returns the node value Kubernetes falls back to when a
// container sets no limit. It is the same capacity q8s reports on its
// synthetic Node object.
func nodeCapacityQuantity(name corev1.ResourceName) resource.Quantity {
	switch name {
	case corev1.ResourceCPU:
		return *resource.NewQuantity(int64(runtime.NumCPU()), resource.DecimalSI)
	case corev1.ResourceMemory:
		if quantity, err := resource.ParseQuantity(getMemoryCapacity()); err == nil {
			return quantity
		}
	case corev1.ResourceEphemeralStorage:
		if quantity, err := resource.ParseQuantity(getEphemeralStorage()); err == nil {
			return quantity
		}
	}
	return *resource.NewQuantity(0, resource.DecimalSI)
}

// downwardResourceFieldRefValue resolves one env valueFrom.resourceFieldRef.
// The value is the quantity divided by divisor, rounded up to an integer. A
// missing request defaults to the limit, as Kubernetes admission defaults it;
// a missing limit falls back to the node capacity.
func downwardResourceFieldRefValue(spec *corev1.PodSpec, containerName string, ref *corev1.ResourceFieldSelector) (string, error) {
	name := ref.ContainerName
	current := name == ""
	if current {
		name = containerName
	}
	var resources *corev1.ResourceRequirements
	if spec != nil {
		for i := range spec.InitContainers {
			if spec.InitContainers[i].Name == name {
				resources = &spec.InitContainers[i].Resources
				break
			}
		}
		if resources == nil {
			for i := range spec.Containers {
				if spec.Containers[i].Name == name {
					resources = &spec.Containers[i].Resources
					break
				}
			}
		}
	}
	if resources == nil {
		return "", fmt.Errorf("resourceFieldRef.containerName %q is not a container of the pod", name)
	}
	parts := strings.SplitN(ref.Resource, ".", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("resourceFieldRef.resource %q is not supported", ref.Resource)
	}
	resourceName := corev1.ResourceName(parts[1])
	var quantity resource.Quantity
	switch parts[0] {
	case "limits":
		if value, ok := resources.Limits[resourceName]; ok {
			quantity = value
		} else {
			quantity = nodeCapacityQuantity(resourceName)
		}
	case "requests":
		if value, ok := resources.Requests[resourceName]; ok {
			quantity = value
		} else if value, ok := resources.Limits[resourceName]; ok {
			quantity = value
		} else {
			quantity = *resource.NewQuantity(0, resource.DecimalSI)
		}
	default:
		return "", fmt.Errorf("resourceFieldRef.resource %q is not supported", ref.Resource)
	}
	divisor := ref.Divisor
	if divisor.IsZero() {
		divisor = *resource.NewQuantity(1, resource.DecimalSI)
	}
	if divisor.Sign() < 0 {
		return "", fmt.Errorf("resourceFieldRef.divisor must be positive")
	}
	value := new(inf.Dec).QuoRound(quantity.AsDec(), divisor.AsDec(), 0, inf.RoundCeil)
	return value.String(), nil
}
