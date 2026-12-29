package server

import (
	"fmt"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"q8s/internal/quadlet"
	"q8s/internal/volumeown"
)

// nameRE matches RFC 1123 DNS label format, the same rule real k8s enforces
// on object names/namespaces (lowercase alphanumeric or '-', must start and
// end with an alphanumeric character).
//
// This isn't just k8s-compatibility pedantry: Namespace/Name get spliced
// directly into filesystem paths (ConfigMap/Secret file trees under
// ConfigDir/SecretDir) and podman/systemd command arguments (container
// names, quadlet filenames) all over this package, without a shell in
// between. An unvalidated name containing "../" is a path traversal into
// arbitrary-file-write; one starting with "-" is argument injection into
// whatever podman/systemctl command receives it. Rejecting anything that
// isn't a safe identifier at the API boundary closes the whole class at
// once, instead of trying to sanitize every individual call site downstream.
var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func validateName(kind, value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("%s must be between 1 and 253 characters", kind)
	}
	if !nameRE.MatchString(value) {
		return fmt.Errorf("%s %q is invalid: a lowercase RFC 1123 label must consist of lowercase alphanumeric characters or '-', and must start and end with an alphanumeric character", kind, value)
	}
	return nil
}

// validateLabels applies the Kubernetes label rules to a map of labels. q8s
// copies pod labels onto the generated container, where a value is written
// into a whitespace-separated Label= list; an unvalidated value could add
// more label items and claim another pod's identity. The API rejects such a
// value with 422 before the object is stored.
func validateLabels(field string, labels map[string]string) error {
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if msgs := content.IsLabelKey(k); len(msgs) > 0 {
			return fmt.Errorf("%s: Invalid value: %q: %s", field, k, strings.Join(msgs, "; "))
		}
		if msgs := content.IsLabelValue(labels[k]); len(msgs) > 0 {
			return fmt.Errorf("%s[%q]: Invalid value: %q: %s", field, k, labels[k], strings.Join(msgs, "; "))
		}
	}
	return nil
}

// validateAnnotations applies the Kubernetes annotation-key rule. Annotation
// values are free-form, so only the keys are checked; an invalid key cannot be
// rendered into an object's metadata safely.
func validateAnnotations(field string, annotations map[string]string) error {
	if len(annotations) == 0 {
		return nil
	}
	keys := make([]string, 0, len(annotations))
	for k := range annotations {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if msgs := content.IsLabelKey(k); len(msgs) > 0 {
			return fmt.Errorf("%s: Invalid value: %q: %s", field, k, strings.Join(msgs, "; "))
		}
	}
	return nil
}

// validateLabelSelector applies the same key and value rules to a label
// selector. Selector values are compared with pod labels, so accepting a
// shape Kubernetes rejects would make a selector that can never match.
func validateLabelSelector(field string, selector *metav1.LabelSelector) error {
	if selector == nil {
		return nil
	}
	if err := validateLabels(field+".matchLabels", selector.MatchLabels); err != nil {
		return err
	}
	for i, expr := range selector.MatchExpressions {
		exprField := fmt.Sprintf("%s.matchExpressions[%d]", field, i)
		if msgs := content.IsLabelKey(expr.Key); len(msgs) > 0 {
			return fmt.Errorf("%s.key: Invalid value: %q: %s", exprField, expr.Key, strings.Join(msgs, "; "))
		}
		for _, value := range expr.Values {
			if msgs := content.IsLabelValue(value); len(msgs) > 0 {
				return fmt.Errorf("%s.values: Invalid value: %q: %s", exprField, value, strings.Join(msgs, "; "))
			}
		}
	}
	return nil
}

// validateDeploymentScheduling rejects Deployment gang scheduling, which has
// no meaning on q8s's single node.
func validateDeploymentScheduling(dep *appsv1.Deployment) error {
	if dep != nil && dep.Spec.Scheduling != nil {
		return fmt.Errorf("spec.scheduling: Unsupported value: gang scheduling is not supported by q8s on a single node")
	}
	return nil
}

// validateJobScheduling rejects Job gang scheduling, which has no meaning on
// q8s's single node.
func validateJobScheduling(field string, scheduling *batchv1.JobSchedulingConfiguration) error {
	if scheduling != nil {
		return fmt.Errorf("%s.scheduling: Unsupported value: gang scheduling is not supported by q8s on a single node", field)
	}
	return nil
}

// validateDeploymentLabels validates the labels and selector q8s stores for a
// Deployment, including the pod template metadata, and rejects gang scheduling.
func validateDeploymentLabels(dep *appsv1.Deployment) error {
	if err := validateDeploymentScheduling(dep); err != nil {
		return err
	}
	if err := validateLabels("metadata.labels", dep.Labels); err != nil {
		return err
	}
	if err := validateLabelSelector("spec.selector", dep.Spec.Selector); err != nil {
		return err
	}
	return validateLabels("spec.template.metadata.labels", dep.Spec.Template.Labels)
}

// validateJobLabels validates the labels and selector q8s stores for a Job and
// rejects gang scheduling.
func validateJobLabels(job *batchv1.Job) error {
	if err := validateJobScheduling("spec", job.Spec.Scheduling); err != nil {
		return err
	}
	if err := validateLabels("metadata.labels", job.Labels); err != nil {
		return err
	}
	if err := validateLabelSelector("spec.selector", job.Spec.Selector); err != nil {
		return err
	}
	return validateLabels("spec.template.metadata.labels", job.Spec.Template.Labels)
}

// validateCronJobLabels validates the labels and selectors q8s stores for a
// CronJob, including both metadata levels and the pod template, and rejects
// gang scheduling in the Job template.
func validateCronJobLabels(cj *batchv1.CronJob) error {
	if err := validateJobScheduling("spec.jobTemplate.spec", cj.Spec.JobTemplate.Spec.Scheduling); err != nil {
		return err
	}
	if err := validateLabels("metadata.labels", cj.Labels); err != nil {
		return err
	}
	if err := validateLabels("spec.jobTemplate.metadata.labels", cj.Spec.JobTemplate.Labels); err != nil {
		return err
	}
	if err := validateLabelSelector("spec.jobTemplate.spec.selector", cj.Spec.JobTemplate.Spec.Selector); err != nil {
		return err
	}
	return validateLabels("spec.jobTemplate.spec.template.metadata.labels", cj.Spec.JobTemplate.Spec.Template.Labels)
}

// volumeSourceType returns the JSON field name of the one source set on a
// volume (hostPath, emptyDir, ...). An empty source returns "none".
func volumeSourceType(vol corev1.Volume) string {
	src := reflect.ValueOf(vol.VolumeSource)
	typ := src.Type()
	for i := 0; i < src.NumField(); i++ {
		if src.Field(i).IsZero() {
			continue
		}
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" {
			return typ.Field(i).Name
		}
		return strings.Split(tag, ",")[0]
	}
	return "none"
}

// validateVolumes rejects volume sources q8s cannot render safely. Only
// persistentVolumeClaim, configMap, secret, emptyDir, hostPath, projected and
// downwardAPI have a rendering; every other source used to fall through to a
// host-global named volume named after the pod's volume, sharing storage
// across namespaces.
func validateVolumes(spec *corev1.PodSpec, denied map[string]string) error {
	if spec == nil {
		return nil
	}
	if err := quadlet.ValidateEmptyDirModes(spec); err != nil {
		return err
	}
	for i, vol := range spec.Volumes {
		// The volume name becomes a host path element (emptyDir volumes and
		// projected Secret/ConfigMap directories), so it must be a safe label
		// as in Kubernetes: "../x" would otherwise write outside the
		// workload's own directory.
		if err := validateName(fmt.Sprintf("spec.volumes[%d].name", i), vol.Name); err != nil {
			return err
		}
		typ := volumeSourceType(vol)
		switch typ {
		case "persistentVolumeClaim", "configMap", "secret", "emptyDir", "hostPath", "projected", "downwardAPI":
		case "image":
			if volumeMountHasBindMountOptions(spec, vol.Name) {
				return fmt.Errorf("spec.volumes[%d].image: Unsupported value: bindMountOptions is not supported with image volumes", i)
			}
			fallthrough
		default:
			return fmt.Errorf("spec.volumes[%d]: Unsupported value: %s: q8s supports persistentVolumeClaim, configMap, secret, emptyDir, hostPath (administrators only), projected and downwardAPI volumes", i, typ)
		}
		switch {
		case vol.Secret != nil:
			if err := validateVolumeProjection(fmt.Sprintf("spec.volumes[%d].secret", i), vol.Secret.DefaultMode, vol.Secret.DefaultUser, vol.Secret.Items); err != nil {
				return err
			}
		case vol.ConfigMap != nil:
			if err := validateVolumeProjection(fmt.Sprintf("spec.volumes[%d].configMap", i), vol.ConfigMap.DefaultMode, vol.ConfigMap.DefaultUser, vol.ConfigMap.Items); err != nil {
				return err
			}
		case vol.Projected != nil:
			if err := validateProjectedVolumeSource(fmt.Sprintf("spec.volumes[%d].projected", i), vol.Projected, spec, denied); err != nil {
				return err
			}
		case vol.DownwardAPI != nil:
			if vol.DownwardAPI.DefaultUser != nil && *vol.DownwardAPI.DefaultUser < 0 {
				return fmt.Errorf("spec.volumes[%d].downwardAPI.defaultUser: Invalid value: %d: must be greater than or equal to 0", i, *vol.DownwardAPI.DefaultUser)
			}
			if err := validateDownwardAPIVolumeItems(fmt.Sprintf("spec.volumes[%d].downwardAPI", i), vol.DownwardAPI.DefaultMode, vol.DownwardAPI.Items, spec, denied); err != nil {
				return err
			}
		case vol.HostPath != nil:
			if err := validateHostPathVolume(fmt.Sprintf("spec.volumes[%d].hostPath", i), vol.HostPath); err != nil {
				return err
			}
		}
	}
	return validateVolumeMountSubPaths(spec)
}

// volumeMountHasBindMountOptions reports whether any container mount of the
// named volume asks for bindMountOptions.
func volumeMountHasBindMountOptions(spec *corev1.PodSpec, volume string) bool {
	for _, c := range quadlet.AllContainers(spec) {
		for _, vm := range c.VolumeMounts {
			if vm.Name == volume && len(vm.BindMountOptions) > 0 {
				return true
			}
		}
	}
	return false
}

// validateConfigObjectName accepts a Kubernetes DNS subdomain name, the form
// ConfigMap and Secret names take. Projected sources use it instead of the
// stricter RFC 1123 label rule so the virtual kube-root-ca.crt ConfigMap,
// whose dotted name is not a label, can be projected.
func validateConfigObjectName(field, value string) error {
	if msgs := validation.IsDNS1123Subdomain(value); len(msgs) > 0 {
		return fmt.Errorf("%s: Invalid value: %q: %s", field, value, strings.Join(msgs, "; "))
	}
	return nil
}

// validateProjectedVolumeSource checks one projected volume and its sources.
// Exactly one field may be set per source, clusterTrustBundle and
// podCertificate are not implemented, and every item path and mode follows
// the same rules a plain projected Secret or ConfigMap volume already
// follows.
func validateProjectedVolumeSource(field string, source *corev1.ProjectedVolumeSource, spec *corev1.PodSpec, denied map[string]string) error {
	if len(source.Sources) == 0 {
		return fmt.Errorf("%s.sources: Required value: must specify at least one source", field)
	}
	if source.DefaultMode != nil && (*source.DefaultMode < 0 || *source.DefaultMode > 0777) {
		return fmt.Errorf("%s.defaultMode: Invalid value: %d: must be between 0 and 0777", field, *source.DefaultMode)
	}
	if source.DefaultUser != nil && *source.DefaultUser < 0 {
		return fmt.Errorf("%s.defaultUser: Invalid value: %d: must be greater than or equal to 0", field, *source.DefaultUser)
	}
	for i := range source.Sources {
		projection := &source.Sources[i]
		sourceField := fmt.Sprintf("%s.sources[%d]", field, i)
		if projection.ServiceAccountToken != nil && projection.ServiceAccountToken.User != nil && *projection.ServiceAccountToken.User < 0 {
			return fmt.Errorf("%s.serviceAccountToken.user: Invalid value: %d: must be greater than or equal to 0", sourceField, *projection.ServiceAccountToken.User)
		}
		if projection.ClusterTrustBundle != nil && projection.ClusterTrustBundle.User != nil && *projection.ClusterTrustBundle.User < 0 {
			return fmt.Errorf("%s.clusterTrustBundle.user: Invalid value: %d: must be greater than or equal to 0", sourceField, *projection.ClusterTrustBundle.User)
		}
		if projection.PodCertificate != nil && projection.PodCertificate.User != nil && *projection.PodCertificate.User < 0 {
			return fmt.Errorf("%s.podCertificate.user: Invalid value: %d: must be greater than or equal to 0", sourceField, *projection.PodCertificate.User)
		}
		set := 0
		for _, present := range []bool{
			projection.Secret != nil,
			projection.ConfigMap != nil,
			projection.DownwardAPI != nil,
			projection.ServiceAccountToken != nil,
			projection.ClusterTrustBundle != nil,
			projection.PodCertificate != nil,
		} {
			if present {
				set++
			}
		}
		switch {
		case set == 0:
			return fmt.Errorf("%s: Required value: must specify one of: secret, configMap, downwardAPI, serviceAccountToken", sourceField)
		case set > 1:
			return fmt.Errorf("%s: Forbidden: may not have more than one field specified at a time", sourceField)
		}
		switch {
		case projection.Secret != nil:
			if err := validateConfigObjectName(sourceField+".secret.name", projection.Secret.Name); err != nil {
				return err
			}
			if err := validateVolumeProjection(sourceField+".secret", nil, nil, projection.Secret.Items); err != nil {
				return err
			}
		case projection.ConfigMap != nil:
			if err := validateConfigObjectName(sourceField+".configMap.name", projection.ConfigMap.Name); err != nil {
				return err
			}
			if err := validateVolumeProjection(sourceField+".configMap", nil, nil, projection.ConfigMap.Items); err != nil {
				return err
			}
		case projection.DownwardAPI != nil:
			if err := validateDownwardAPIVolumeItems(sourceField+".downwardAPI", nil, projection.DownwardAPI.Items, spec, denied); err != nil {
				return err
			}
		case projection.ServiceAccountToken != nil:
			// audience and expirationSeconds are accepted and ignored: q8s
			// writes no token file. The path still has to be a safe relative
			// path so a future token writer cannot escape the volume.
			if _, err := quadlet.ProjectedVolumeItemPath(projection.ServiceAccountToken.Path); err != nil {
				return fmt.Errorf("%s.serviceAccountToken.path: Invalid value: %q: %v", sourceField, projection.ServiceAccountToken.Path, err)
			}
		case projection.ClusterTrustBundle != nil:
			return fmt.Errorf("%s.clusterTrustBundle: Unsupported value: not supported by q8s", sourceField)
		case projection.PodCertificate != nil:
			return fmt.Errorf("%s.podCertificate: Unsupported value: not supported by q8s", sourceField)
		}
	}
	return nil
}

// validateHostPathVolume checks one spec.volumes[i].hostPath. The path must
// be absolute and clean and survive the renderer's quadlet field validation,
// because it becomes the source of a Volume=<src>:<dst> line. The type is
// accepted as intent only: q8s does not stat the host, and an unsupported
// value is rejected instead of being passed to podman.
func validateHostPathVolume(field string, hp *corev1.HostPathVolumeSource) error {
	if err := quadlet.ValidateHostPath(hp.Path); err != nil {
		return fmt.Errorf("%s.path: Invalid value: %q: %v", field, hp.Path, err)
	}
	if hp.Type == nil {
		return nil
	}
	switch *hp.Type {
	case "", corev1.HostPathDirectory, corev1.HostPathDirectoryOrCreate,
		corev1.HostPathFile, corev1.HostPathFileOrCreate,
		corev1.HostPathSocket, corev1.HostPathCharDev, corev1.HostPathBlockDev:
		return nil
	default:
		return fmt.Errorf("%s.type: Unsupported value: %q: q8s supports Directory, DirectoryOrCreate, File, FileOrCreate, Socket, CharDevice and BlockDevice", field, *hp.Type)
	}
}

// validateVolumeMountSubPaths applies the Kubernetes subPath rules to every
// container of a pod spec, including init containers and native sidecars.
// subPathExpr stays unsupported and is rejected rather than ignored. The
// memory-backed emptyDir at /dev/shm is rendered as ShmSize= instead of a
// volume mount, so it cannot carry a subPath either. The generator rechecks
// the same rules for stored objects that predate this validation.
func validateVolumeMountSubPaths(spec *corev1.PodSpec) error {
	volumes := make(map[string]corev1.Volume, len(spec.Volumes))
	for _, vol := range spec.Volumes {
		volumes[vol.Name] = vol
	}
	targets := []struct {
		field string
		list  []corev1.Container
	}{
		{"spec.containers", spec.Containers},
		{"spec.initContainers", spec.InitContainers},
	}
	for _, target := range targets {
		for i, c := range target.list {
			for j, vm := range c.VolumeMounts {
				field := fmt.Sprintf("%s[%d].volumeMounts[%d]", target.field, i, j)
				if err := quadlet.ValidateBindMountOptions(field+".bindMountOptions", vm.BindMountOptions); err != nil {
					return err
				}
				if vol, ok := volumes[vm.Name]; ok && vol.Image != nil && len(vm.BindMountOptions) > 0 {
					return fmt.Errorf("%s.bindMountOptions: Forbidden: bindMountOptions is not supported with image volumes", field)
				}
				if vm.SubPathExpr != "" {
					return fmt.Errorf("%s.subPathExpr: Unsupported value: %q: subPathExpr is not supported", field, vm.SubPathExpr)
				}
				if vm.SubPath == "" {
					continue
				}
				if err := quadlet.ValidateSubPath(vm.SubPath); err != nil {
					return fmt.Errorf("%s.subPath: Invalid value: %q: %v", field, vm.SubPath, err)
				}
				// A PVC or emptyDir is a named Podman volume, and its
				// subPath becomes a directory the pre hook creates, so it
				// follows the narrower Kubernetes-style name rule.
				if vol, ok := volumes[vm.Name]; ok && (vol.PersistentVolumeClaim != nil || vol.EmptyDir != nil) {
					if err := quadlet.ValidateNamedVolumeSubPath(vm.SubPath); err != nil {
						return fmt.Errorf("%s.subPath: Invalid value: %q: %v", field, vm.SubPath, err)
					}
				}
				if vol, ok := volumes[vm.Name]; ok && vol.EmptyDir != nil &&
					vol.EmptyDir.Medium == corev1.StorageMediumMemory && vm.MountPath == "/dev/shm" {
					return fmt.Errorf("%s.subPath: Unsupported value: %q: a memory-backed emptyDir mounted at /dev/shm cannot have a subPath", field, vm.SubPath)
				}
			}
		}
	}
	return nil
}

// validateVolumeProjection rejects items and modes that cannot be materialized
// as files below a projected per-workload directory. Kubernetes rejects the
// same shapes. The generator and the file writer would otherwise refuse them
// later, after the object was already accepted.
func validateVolumeProjection(field string, defaultMode *int32, defaultUser *int64, items []corev1.KeyToPath) error {
	if defaultMode != nil && (*defaultMode < 0 || *defaultMode > 0777) {
		return fmt.Errorf("%s.defaultMode: Invalid value: %d: must be between 0 and 0777", field, *defaultMode)
	}
	if defaultUser != nil && *defaultUser < 0 {
		return fmt.Errorf("%s.defaultUser: Invalid value: %d: must be greater than or equal to 0", field, *defaultUser)
	}
	for j, item := range items {
		itemField := fmt.Sprintf("%s.items[%d]", field, j)
		if item.User != nil && *item.User < 0 {
			return fmt.Errorf("%s.user: Invalid value: %d: must be greater than or equal to 0", itemField, *item.User)
		}
		if _, err := quadlet.ProjectedVolumeItemPath(item.Path); err != nil {
			return fmt.Errorf("%s.path: Invalid value: %q: %v", itemField, item.Path, err)
		}
		if item.Mode != nil && (*item.Mode < 0 || *item.Mode > 0777) {
			return fmt.Errorf("%s.mode: Invalid value: %d: must be between 0 and 0777", itemField, *item.Mode)
		}
	}
	return nil
}

// dataKeyRE matches the key format real k8s allows for ConfigMap/Secret data
// entries. These keys become filenames under ConfigDir/SecretDir the same
// way Namespace/Name do, and — unlike Namespace/Name — they can be
// introduced or changed via a JSON merge patch on an already-valid object,
// so they need their own check wherever Data/BinaryData/StringData is
// written, not just at create time.
var dataKeyRE = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

func validateDataKey(key string) error {
	if len(key) == 0 || len(key) > 253 || key == "." || key == ".." {
		return fmt.Errorf("key %q is invalid", key)
	}
	if !dataKeyRE.MatchString(key) {
		return fmt.Errorf("key %q is invalid: must consist of alphanumeric characters, '-', '_' or '.'", key)
	}
	return nil
}

func validateDataKeys(data map[string]string, binaryData map[string][]byte) error {
	for k := range data {
		if err := validateDataKey(k); err != nil {
			return err
		}
	}
	for k := range binaryData {
		if err := validateDataKey(k); err != nil {
			return err
		}
	}
	return nil
}

// maxObjectDataBytes is the total ConfigMap/Secret data limit enforced by
// Kubernetes apimachinery validation. Keys are not counted, only values.
const maxObjectDataBytes = 1 << 20

func validateConfigMapSize(cm *corev1.ConfigMap) error {
	total := 0
	for _, v := range cm.Data {
		total += len(v)
	}
	for _, v := range cm.BinaryData {
		total += len(v)
	}
	if total > maxObjectDataBytes {
		return fmt.Errorf("ConfigMap %q is invalid: []: Too long: must have at most %d bytes", cm.Name, maxObjectDataBytes)
	}
	return nil
}

// validateSecretSize counts the Secret as it will be stored: StringData is
// folded into Data on write, so a key present in both maps is counted once
// and the StringData value wins. Callers may pass the object before or after
// normalizeSecret.
func validateSecretSize(sec *corev1.Secret) error {
	total := 0
	for _, v := range sec.Data {
		total += len(v)
	}
	for k, v := range sec.StringData {
		if old, ok := sec.Data[k]; ok {
			total -= len(old)
		}
		total += len(v)
	}
	if total > maxObjectDataBytes {
		//lint:ignore ST1005 the message mirrors the Kubernetes API error text
		return fmt.Errorf("Secret %q is invalid: data: Too long: must have at most %d bytes", sec.Name, maxObjectDataBytes)
	}
	return nil
}

// hostRE matches an RFC 1123 DNS subdomain (dot-separated labels), optionally
// prefixed with a single wildcard label ("*.example.com") — the host format
// Ingress rules and TLS entries accept in real k8s. Unlike nameRE this is
// deliberately multi-label: object names are a single DNS label, but a Host
// is a full domain name.
var hostRE = regexp.MustCompile(`^(\*\.)?[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func validateHost(value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("host must be between 1 and 253 characters")
	}
	if !hostRE.MatchString(value) {
		return fmt.Errorf("host %q is invalid", value)
	}
	return nil
}

// ingressPathRE rejects control characters/newlines in an Ingress path.
// Those values get spliced into the generated Traefik dynamic-config file,
// so an unescaped newline is the same injection shape as the quadlet bug:
// it can break out of its field and add attacker-controlled config blocks.
// Backtick (0x60) and double quote (0x22) are rejected for the same reason:
// the path is interpolated into a Traefik rule expression (PathPrefix(`…`))
// and into a YAML double-quoted scalar — either character terminates its
// enclosing context and injects rule/config syntax.
var ingressPathRE = regexp.MustCompile(`^/[^\x00-\x1f\x22\x60]*$`)

func validateIngressPath(value string) error {
	if value == "" {
		return nil
	}
	if !ingressPathRE.MatchString(value) {
		return fmt.Errorf("path %q is invalid: must start with '/' and contain no control characters", value)
	}
	for _, seg := range strings.Split(value, "/") {
		if seg == ".." || seg == "." {
			return fmt.Errorf("path %q is invalid: '.' and '..' segments are not allowed", value)
		}
	}
	return nil
}

func validatePathType(pt string) error {
	switch pt {
	case "Exact", "Prefix", "ImplementationSpecific":
		return nil
	default:
		return fmt.Errorf("pathType %q is invalid", pt)
	}
}

func validatePort(port int32) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port %d is invalid: must be between 1 and 65535", port)
	}
	return nil
}

// Traefik's own router annotations, read by its KubernetesIngress provider.
// q8s honors the same keys with the same meaning so an Ingress manifest
// written for real k8s + Traefik works here unchanged; other
// traefik.ingress.kubernetes.io/* annotations are deliberately ignored.
const (
	annRouterEntryPoints     = "traefik.ingress.kubernetes.io/router.entrypoints"
	annRouterMiddlewares     = "traefik.ingress.kubernetes.io/router.middlewares"
	annRouterTLSOptions      = "traefik.ingress.kubernetes.io/router.tls.options"
	annRouterTLS             = "traefik.ingress.kubernetes.io/router.tls"
	annRouterTLSCertResolver = "traefik.ingress.kubernetes.io/router.tls.certresolver"
	annRouterPriority        = "traefik.ingress.kubernetes.io/router.priority"
)

// Traefik's own Service annotations. They select how Traefik dials a backend
// Service and are read from the backend Service, not the Ingress.
const (
	annServiceServersScheme    = "traefik.ingress.kubernetes.io/service.serversscheme"
	annServiceServersTransport = "traefik.ingress.kubernetes.io/service.serverstransport"
	annServicePassHostHeader   = "traefik.ingress.kubernetes.io/service.passhostheader"
)

// traefikNameRE matches an entrypoint, certresolver or middleware name;
// traefikProviderRE matches the provider suffix of a middleware reference.
// Both values are spliced into the generated YAML, so anything that could
// terminate a quoted scalar is rejected here.
var (
	traefikNameRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	traefikProviderRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

func validateTraefikName(annotation, value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("annotation %s: value must be between 1 and 253 characters", annotation)
	}
	if !traefikNameRE.MatchString(value) {
		return fmt.Errorf("annotation %s: value %q is invalid: must start with an alphanumeric character and contain only alphanumeric characters, '.', '_' or '-'", annotation, value)
	}
	return nil
}

// dns1123SubdomainRE matches an RFC 1123 DNS subdomain without the wildcard
// prefix hostRE accepts. externalName uses it: Kubernetes validates the field
// as a DNS subdomain (an IPv4 literal passes that syntax) or an IPv6 literal.
var dns1123SubdomainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// validateExternalName checks spec.externalName for a type: ExternalName
// Service. The value is spliced into a backend URL in a YAML file Traefik
// loads, so a quote, newline or colon there would be a config-injection
// shape. IPv4 literals pass the DNS1123 subdomain syntax, exactly as in
// Kubernetes; IPv6 literals are accepted explicitly and bracketed when the
// URL is rendered.
func validateExternalName(value string) error {
	if len(value) == 0 {
		return fmt.Errorf("spec.externalName is required when spec.type is ExternalName")
	}
	if ip := net.ParseIP(value); ip != nil && ip.To4() == nil {
		return nil
	}
	if len(value) > 253 {
		return fmt.Errorf("spec.externalName must be at most 253 characters")
	}
	if !dns1123SubdomainRE.MatchString(value) {
		return fmt.Errorf("spec.externalName %q is invalid: must be a DNS-1123 subdomain or an IPv6 literal", value)
	}
	return nil
}

func validateServiceServersScheme(value string) error {
	switch value {
	case "http", "https", "h2c":
		return nil
	default:
		return fmt.Errorf("annotation %s: value %q is invalid: must be one of http, https or h2c", annServiceServersScheme, value)
	}
}

// validateServicePassHostHeader accepts only the exact strings Traefik's
// boolean file-provider field understands. Anything else is rejected rather
// than coerced, so the generated YAML is always either true or false.
func validateServicePassHostHeader(value string) error {
	switch value {
	case "true", "false":
		return nil
	default:
		return fmt.Errorf("annotation %s: value %q is invalid: must be true or false", annServicePassHostHeader, value)
	}
}

// validateTraefikTransportRef validates a serversTransport reference. Both
// name and provider are spliced into the generated YAML, so the same rules as
// middleware references apply: name matches traefikNameRE, provider matches
// traefikProviderRE, and a provider is required.
func validateTraefikTransportRef(annotation, value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("annotation %s: transport reference must be between 1 and 253 characters", annotation)
	}
	i := strings.IndexByte(value, '@')
	if i <= 0 || i == len(value)-1 {
		return fmt.Errorf("annotation %s: transport reference %q is invalid: expected <name>@<provider>", annotation, value)
	}
	name, provider := value[:i], value[i+1:]
	if !traefikNameRE.MatchString(name) || !traefikProviderRE.MatchString(provider) {
		return fmt.Errorf("annotation %s: transport reference %q is invalid: expected <name>@<provider>", annotation, value)
	}
	return nil
}

// validateServiceAnnotations vets the Service annotations q8s translates
// into Traefik configuration. Their values land in a YAML file Traefik loads,
// so an invalid one is rejected at the API rather than written there.
func validateServiceAnnotations(annotations map[string]string) error {
	if v, ok := annotations[annServiceServersScheme]; ok {
		if err := validateServiceServersScheme(v); err != nil {
			return err
		}
	}
	if v, ok := annotations[annServiceServersTransport]; ok {
		if err := validateTraefikTransportRef(annServiceServersTransport, v); err != nil {
			return err
		}
	}
	if v, ok := annotations[annServicePassHostHeader]; ok {
		if err := validateServicePassHostHeader(v); err != nil {
			return err
		}
	}
	return nil
}

// validateService checks the fields q8s translates into Traefik config or
// names outside the pod network on Service create/update/patch.
func validateService(svc *corev1.Service) error {
	if err := validateLabels("metadata.labels", svc.Labels); err != nil {
		return err
	}
	if err := validateLabels("spec.selector", svc.Spec.Selector); err != nil {
		return err
	}
	if err := validateServiceAnnotations(svc.Annotations); err != nil {
		return err
	}
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		if err := validateExternalName(svc.Spec.ExternalName); err != nil {
			return err
		}
	}
	return nil
}

func validateTraefikMiddlewareRef(annotation, value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("annotation %s: middleware reference must be between 1 and 253 characters", annotation)
	}
	name, provider := value, ""
	hasProvider := false
	if i := strings.IndexByte(value, '@'); i >= 0 {
		name, provider = value[:i], value[i+1:]
		hasProvider = true
	}
	if !traefikNameRE.MatchString(name) || (hasProvider && !traefikProviderRE.MatchString(provider)) {
		return fmt.Errorf("annotation %s: middleware reference %q is invalid: expected <name> or <name>@<provider>", annotation, value)
	}
	return nil
}

// validateTraefikTLSOptionRef validates a TLSOption reference from the
// router.tls.options annotation. The rules match a middleware reference: the
// name matches traefikNameRE, the optional provider matches
// traefikProviderRE, and the value is spliced into YAML.
func validateTraefikTLSOptionRef(annotation, value string) error {
	if len(value) == 0 || len(value) > 253 {
		return fmt.Errorf("annotation %s: TLS options reference must be between 1 and 253 characters", annotation)
	}
	name, provider := value, ""
	hasProvider := false
	if i := strings.IndexByte(value, '@'); i >= 0 {
		name, provider = value[:i], value[i+1:]
		hasProvider = true
	}
	if !traefikNameRE.MatchString(name) || (hasProvider && !traefikProviderRE.MatchString(provider)) {
		return fmt.Errorf("annotation %s: TLS options reference %q is invalid: expected <name> or <name>@<provider>", annotation, value)
	}
	return nil
}

// splitAnnotationList splits a comma-separated annotation value the way
// Traefik does: surrounding spaces are trimmed and empty items are dropped.
func splitAnnotationList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// validateTraefikAnnotations vets the router annotations before the object is
// stored. The values land in a YAML file Traefik loads, so a quote, newline,
// colon or '#' there is a config-injection shape, the same as an Ingress path.
func validateTraefikAnnotations(annotations map[string]string) error {
	if v, ok := annotations[annRouterEntryPoints]; ok {
		for _, ep := range splitAnnotationList(v) {
			if err := validateTraefikName(annRouterEntryPoints, ep); err != nil {
				return err
			}
		}
	}
	if v, ok := annotations[annRouterMiddlewares]; ok {
		for _, mw := range splitAnnotationList(v) {
			if err := validateTraefikMiddlewareRef(annRouterMiddlewares, mw); err != nil {
				return err
			}
		}
	}
	if v, ok := annotations[annRouterTLSOptions]; ok {
		if err := validateTraefikTLSOptionRef(annRouterTLSOptions, v); err != nil {
			return err
		}
	}
	if v, ok := annotations[annRouterTLS]; ok {
		if _, err := strconv.ParseBool(v); err != nil {
			return fmt.Errorf("annotation %s: value %q is invalid: must be a boolean", annRouterTLS, v)
		}
	}
	if v, ok := annotations[annRouterTLSCertResolver]; ok {
		if err := validateTraefikName(annRouterTLSCertResolver, v); err != nil {
			return err
		}
	}
	if v, ok := annotations[annRouterPriority]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("annotation %s: value %q is invalid: must be a non-negative integer", annRouterPriority, v)
		}
	}
	return nil
}

// validateIngress checks every user-controlled string field that ends up in
// the generated Traefik dynamic config or references another object by name.
func validateIngress(ing *networkingv1.Ingress) error {
	if err := validateLabels("metadata.labels", ing.Labels); err != nil {
		return err
	}
	if err := validateTraefikAnnotations(ing.Annotations); err != nil {
		return err
	}
	for _, rule := range ing.Spec.Rules {
		if rule.Host != "" {
			if err := validateHost(rule.Host); err != nil {
				return err
			}
		}
		if rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			if err := validateIngressPath(p.Path); err != nil {
				return err
			}
			if p.PathType != nil {
				if err := validatePathType(string(*p.PathType)); err != nil {
					return err
				}
			}
			if p.Backend.Service != nil {
				if err := validateName("backend service name", p.Backend.Service.Name); err != nil {
					return err
				}
				if p.Backend.Service.Port.Number != 0 {
					if err := validatePort(p.Backend.Service.Port.Number); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, tls := range ing.Spec.TLS {
		for _, h := range tls.Hosts {
			if err := validateHost(h); err != nil {
				return err
			}
		}
		// secretName is validated for shape only and then deliberately
		// ignored: TLS termination is Traefik's job (its default cert unless
		// the admin configures one there). q8s does not read certificate
		// secrets — see "TLS termination" in docs/ingress.md before adding
		// anything here.
		if tls.SecretName != "" {
			if err := validateName("tls secretName", tls.SecretName); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateSingleContainer rejects pod specs q8s cannot faithfully run.
// Pods and Deployments may carry any number of containers and init
// containers (they become a Podman pod). A Job or CronJob may carry init
// containers, including native sidecars, but only one app container: its unit,
// timer, run history and logs are all keyed on that one app unit. An additional
// app container would be silently never started, so it stays rejected with a
// message that points at the supported sidecar shape.
// ephemeralContainers are owned by the pods/<name>/ephemeralcontainers
// subresource for Pods. A Pod create or patch passes allowEphemeral so the
// stored list can survive a regular update; every other kind keeps rejecting
// them, because a pod template has no ephemeral container subresource.
func validateSingleContainer(kind string, spec *corev1.PodSpec, allowMultipleContainers bool, allowEphemeral ...bool) error {
	n := 0
	if spec != nil {
		n = len(spec.Containers)
	}
	if n == 0 {
		return fmt.Errorf("%s has no containers", kind)
	}
	if n > 1 && !allowMultipleContainers {
		return fmt.Errorf("%s has %d containers: sidecars in Jobs/CronJobs must be native sidecars (initContainers with restartPolicy: Always)", kind, n)
	}
	if len(spec.EphemeralContainers) > 0 && !(len(allowEphemeral) > 0 && allowEphemeral[0]) {
		return fmt.Errorf("%s has %d ephemeralContainers: ephemeralContainers are not supported", kind, len(spec.EphemeralContainers))
	}
	return nil
}

// annAttachAllNetworks asks q8s to attach the pod to every namespace
// network. Only pods carrying this opted-in annotation may join a network
// outside their own namespace.
const annAttachAllNetworks = quadlet.AnnotationAttachAllNetworks

// podSpecValidation carries the object-specific parts of pod spec validation:
// where the pod spec lives in the object (for Kubernetes-style field paths in
// messages) and the downward API env field paths this workload kind cannot
// resolve when its unit is rendered.
type podSpecValidation struct {
	fieldPath string
	envDenied map[string]string
	// volumeDenied lists downwardAPI volume field paths this workload kind
	// cannot resolve, with the reason shown in the message.
	volumeDenied map[string]string
}

// podTemplateSpecFieldPath is the path of the pod spec inside the object named
// by the kind string validatePodAnnotations receives. Jobs and CronJobs call
// validatePodSpecShape directly with their full path.
func podTemplateSpecFieldPath(kind string) string {
	if strings.HasPrefix(kind, "deployment") || strings.HasPrefix(kind, "daemonset") {
		return "spec.template.spec"
	}
	return "spec"
}

// validatePodSpecShape applies the q8s-only pod spec restrictions shared by
// Pods, Deployments, Jobs and CronJobs. Besides the probe shapes, it rejects
// a user volume mount at the path reserved for the ServiceAccount workload
// directory, which would collide with the mount q8s adds for opted-in pods.
func validatePodSpecShape(kind string, spec *corev1.PodSpec, values ...podSpecValidation) error {
	validation := podSpecValidation{fieldPath: "spec"}
	if len(values) > 0 {
		validation = values[0]
		if validation.fieldPath == "" {
			validation.fieldPath = "spec"
		}
	}
	defaultPodSpec(spec, !strings.HasPrefix(kind, "job") && !strings.HasPrefix(kind, "cronjob"))
	defaultHostNetworkHostPorts(spec)
	if spec != nil && spec.TerminationGracePeriodSeconds != nil && *spec.TerminationGracePeriodSeconds < 0 {
		return fmt.Errorf("%s.terminationGracePeriodSeconds: Invalid value: %d: must be greater than or equal to 0",
			validation.fieldPath, *spec.TerminationGracePeriodSeconds)
	}
	if err := validatePodHostAliases(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validateHostNetworkHostPorts(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validatePodNetwork(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validatePodEvictionResponders(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validateContainerRestartPolicies(kind, spec); err != nil {
		return err
	}
	if err := validateContainerNamesUnique(kind, spec); err != nil {
		return err
	}
	if err := validatePodEnvSources(validation.fieldPath, spec, validation.envDenied); err != nil {
		return err
	}
	if err := validatePodCapabilities(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validatePodSecurityContext(validation.fieldPath, spec); err != nil {
		return err
	}
	if err := validateWorkloadMountConflict(kind, spec); err != nil {
		return err
	}
	if err := validateVolumes(spec, validation.volumeDenied); err != nil {
		return err
	}
	if err := validatePodSysctls(kind, spec); err != nil {
		return err
	}
	if err := validatePodExecStrings(kind, spec); err != nil {
		return err
	}
	if err := validatePodLifecycle(kind, spec); err != nil {
		return err
	}
	return validatePodProbes(kind, spec)
}

// validatePodHostAliases checks spec.hostAliases before any value reaches an
// AddHost= line. The ip must be a bare IPv4 or IPv6 literal and every hostname
// an RFC 1123 subdomain. The values are written into a quadlet unit, so a
// newline, '=' or any other text that could add a directive is rejected here
// and again at render time.
func validatePodHostAliases(fieldPath string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	for i, alias := range spec.HostAliases {
		ipField := fmt.Sprintf("%s.hostAliases[%d].ip", fieldPath, i)
		if alias.IP == "" {
			return fmt.Errorf("%s: Required value: must not be empty", ipField)
		}
		if err := quadlet.ValidateHostAliasIP(alias.IP); err != nil {
			return fmt.Errorf("%s: Invalid value: %q: %v", ipField, alias.IP, err)
		}
		if len(alias.Hostnames) == 0 {
			return fmt.Errorf("%s.hostAliases[%d].hostnames: Required value: must contain at least one hostname", fieldPath, i)
		}
		for j, hostname := range alias.Hostnames {
			if err := quadlet.ValidateHostAliasHostname(hostname); err != nil {
				return fmt.Errorf("%s.hostAliases[%d].hostnames[%d]: Invalid value: %q: %v", fieldPath, i, j, hostname, err)
			}
		}
	}
	return nil
}

// validateContainerRestartPolicies rejects a container-level restartPolicy q8s
// cannot honor. Kubernetes accepts exactly Always, and only on an init
// container (a native sidecar); a regular container must leave the field
// unset. The handlers answer 422 for an unsupported value instead of silently
// running the container as a plain init container or app container.
func validateContainerRestartPolicies(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	for i, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy != corev1.ContainerRestartPolicyAlways {
			return fmt.Errorf("%s: spec.initContainers[%d] %q: Unsupported value: %q: the only supported container restartPolicy is Always", kind, i, c.Name, *c.RestartPolicy)
		}
	}
	for i, c := range spec.Containers {
		if c.RestartPolicy != nil {
			return fmt.Errorf("%s: spec.containers[%d] %q: Forbidden: restartPolicy must not be set for non-init containers", kind, i, c.Name)
		}
	}
	return nil
}

// validateContainerNamesUnique rejects a name used by two containers. Init
// and app containers share one .container filename family, so a clash would
// render one unit over the other.
func validateContainerNamesUnique(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	seen := make(map[string]bool, len(spec.Containers)+len(spec.InitContainers))
	for _, c := range quadlet.AllContainers(spec) {
		if seen[c.Name] {
			return fmt.Errorf("%s has duplicate container name %q", kind, c.Name)
		}
		seen[c.Name] = true
	}
	return nil
}

// validatePodSecurityContext checks the Kubernetes securityContext fields
// q8s renders (runAsUser, runAsGroup, fsGroup, supplementalGroups,
// fsGroupChangePolicy and supplementalGroupsPolicy). A runAsGroup without an
// effective runAsUser is rejected because Quadlet's Group= needs User=.
func validatePodSecurityContext(fieldPath string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	if sc := spec.SecurityContext; sc != nil {
		podField := fieldPath + ".securityContext"
		if sc.RunAsUser != nil && *sc.RunAsUser < 0 {
			return fmt.Errorf("%s.runAsUser: Invalid value: %d: must be greater than or equal to 0", podField, *sc.RunAsUser)
		}
		if sc.RunAsGroup != nil && *sc.RunAsGroup < 0 {
			return fmt.Errorf("%s.runAsGroup: Invalid value: %d: must be greater than or equal to 0", podField, *sc.RunAsGroup)
		}
		if sc.FSGroup != nil && *sc.FSGroup < 0 {
			return fmt.Errorf("%s.fsGroup: Invalid value: %d: must be greater than or equal to 0", podField, *sc.FSGroup)
		}
		for i, gid := range sc.SupplementalGroups {
			if gid < 0 {
				return fmt.Errorf("%s.supplementalGroups[%d]: Invalid value: %d: must be greater than or equal to 0", podField, i, gid)
			}
		}
		if sc.SupplementalGroupsPolicy != nil {
			switch *sc.SupplementalGroupsPolicy {
			case corev1.SupplementalGroupsPolicyMerge:
			case corev1.SupplementalGroupsPolicyStrict:
				return fmt.Errorf("%s.supplementalGroupsPolicy: Unsupported value: %q: Strict supplementalGroupsPolicy is not supported by q8s; Podman always merges image groups", podField, *sc.SupplementalGroupsPolicy)
			default:
				return fmt.Errorf("%s.supplementalGroupsPolicy: Unsupported value: %q: must be Merge or Strict", podField, *sc.SupplementalGroupsPolicy)
			}
		}
		if sc.FSGroupChangePolicy != nil {
			if _, err := volumeown.NormalizePolicy(*sc.FSGroupChangePolicy); err != nil {
				return fmt.Errorf("%s.fsGroupChangePolicy: Unsupported value: %q: must be Always or OnRootMismatch", podField, *sc.FSGroupChangePolicy)
			}
		}
	}
	podField := fieldPath + ".securityContext"
	var podSC *corev1.PodSecurityContext
	if spec.SecurityContext != nil {
		podSC = spec.SecurityContext
	}
	for i := range spec.InitContainers {
		containerField := fmt.Sprintf("%s.initContainers[%d]", fieldPath, i)
		if err := validateContainerRunAs(podField, containerField, podSC, spec.InitContainers[i].SecurityContext); err != nil {
			return err
		}
	}
	for i := range spec.Containers {
		containerField := fmt.Sprintf("%s.containers[%d]", fieldPath, i)
		if err := validateContainerRunAs(podField, containerField, podSC, spec.Containers[i].SecurityContext); err != nil {
			return err
		}
	}
	for i := range spec.EphemeralContainers {
		containerField := fmt.Sprintf("%s.ephemeralContainers[%d]", fieldPath, i)
		if err := validateContainerRunAs(podField, containerField, podSC, spec.EphemeralContainers[i].SecurityContext); err != nil {
			return err
		}
	}
	return nil
}

// validateContainerRunAs validates one container's runAsUser and runAsGroup
// against the pod defaults and the Quadlet Group= requires User= rule.
func validateContainerRunAs(podField, containerField string, podSC *corev1.PodSecurityContext, cSC *corev1.SecurityContext) error {
	if cSC != nil {
		if cSC.RunAsUser != nil && *cSC.RunAsUser < 0 {
			return fmt.Errorf("%s.securityContext.runAsUser: Invalid value: %d: must be greater than or equal to 0", containerField, *cSC.RunAsUser)
		}
		if cSC.RunAsGroup != nil && *cSC.RunAsGroup < 0 {
			return fmt.Errorf("%s.securityContext.runAsGroup: Invalid value: %d: must be greater than or equal to 0", containerField, *cSC.RunAsGroup)
		}
	}
	var uid, gid *int64
	if podSC != nil {
		uid = podSC.RunAsUser
		gid = podSC.RunAsGroup
	}
	gidFromContainer := false
	if cSC != nil {
		if cSC.RunAsUser != nil {
			uid = cSC.RunAsUser
		}
		if cSC.RunAsGroup != nil {
			gid = cSC.RunAsGroup
			gidFromContainer = true
		}
	}
	if gid != nil && uid == nil {
		field := podField + ".runAsGroup"
		if gidFromContainer {
			field = containerField + ".securityContext.runAsGroup"
		}
		return fmt.Errorf("%s: Unsupported value: runAsGroup requires runAsUser on q8s", field)
	}
	return nil
}

// validatePodCapabilities rejects a capability name q8s cannot render or
// cannot verify as a known Linux capability, and rejects malformed
// securityContext.seLinuxOptions at pod and container level. It reuses the
// generator's rules, so a Pod, Deployment, Job or CronJob with an unknown,
// lower-case or whitespace-containing capability or SELinux option fails with
// 422 at the API instead of being stored and then failing to render.
func validatePodCapabilities(fieldPath string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	if spec.SecurityContext != nil {
		if err := quadlet.ValidateSELinuxOptions(fieldPath+".securityContext.seLinuxOptions", spec.SecurityContext.SELinuxOptions); err != nil {
			return err
		}
		if err := quadlet.ValidateSeccompProfile(fieldPath+".securityContext.seccompProfile", spec.SecurityContext.SeccompProfile); err != nil {
			return err
		}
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
			field := fmt.Sprintf("%s[%d]", target.field, i)
			if err := quadlet.ValidateContainerCapabilities(field, target.list[i]); err != nil {
				return err
			}
			if target.list[i].HostCgroupNamespace != nil && *target.list[i].HostCgroupNamespace &&
				spec.HostUsers != nil && !*spec.HostUsers {
				return fmt.Errorf("%s.hostCgroupNamespace: Forbidden: must not be true when spec.hostUsers is false", field)
			}
		}
	}
	return nil
}

// validateWorkloadMountConflict rejects a container that mounts a volume at
// quadlet.WorkloadMountPath or quadlet.WorkloadSockMountPath. The paths are
// reserved even when the feature is disabled, so a manifest that works on one
// host keeps working when the workload dir is enabled later.
func validateWorkloadMountConflict(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	reserved := []string{
		quadlet.WorkloadMountPath,
		quadlet.WorkloadSockMountPath,
		quadlet.WorkloadBinMountPath,
	}
	containers := append([]corev1.Container(nil), spec.Containers...)
	containers = append(containers, spec.InitContainers...)
	for _, c := range containers {
		for _, vm := range c.VolumeMounts {
			for _, path := range reserved {
				if vm.MountPath == path {
					return fmt.Errorf("%s: container %q: volumeMount %q is reserved for the ServiceAccount workload directory", kind, c.Name, vm.MountPath)
				}
			}
		}
	}
	return nil
}

// validatePodNetwork applies the Kubernetes podNetwork rules. Default behaves
// as today, Isolated renders Network=none and cannot use hostPort or httpGet
// probes or lifecycle handlers, any other value is rejected, and the field
// must be unset with hostNetwork.
func validatePodNetwork(fieldPath string, spec *corev1.PodSpec) error {
	if spec == nil || spec.PodNetwork == nil {
		return nil
	}
	value := *spec.PodNetwork
	if value != corev1.PodNetworkDefault && value != corev1.PodNetworkIsolated {
		return fmt.Errorf("%s.podNetwork: Unsupported value: %q: must be Default or Isolated", fieldPath, value)
	}
	if spec.HostNetwork {
		return fmt.Errorf("%s.podNetwork: Forbidden: podNetwork must be unset when hostNetwork is true", fieldPath)
	}
	if value != corev1.PodNetworkIsolated {
		return nil
	}
	containers := []struct {
		field string
		list  []corev1.Container
	}{
		{"containers", spec.Containers},
		{"initContainers", spec.InitContainers},
	}
	for _, group := range containers {
		for i := range group.list {
			c := &group.list[i]
			for j, port := range c.Ports {
				if port.HostPort != 0 {
					return fmt.Errorf("%s.%s[%d].ports[%d].hostPort: Forbidden: hostPort is not allowed when podNetwork is Isolated",
						fieldPath, group.field, i, j)
				}
			}
			probes := []struct {
				name  string
				probe *corev1.Probe
			}{
				{"livenessProbe", c.LivenessProbe},
				{"readinessProbe", c.ReadinessProbe},
				{"startupProbe", c.StartupProbe},
			}
			for _, item := range probes {
				if item.probe != nil && item.probe.HTTPGet != nil {
					return fmt.Errorf("%s.%s[%d].%s.httpGet: Forbidden: httpGet probes are not allowed when podNetwork is Isolated",
						fieldPath, group.field, i, item.name)
				}
			}
			if c.Lifecycle != nil {
				handlers := []struct {
					name    string
					handler *corev1.LifecycleHandler
				}{
					{"postStart", c.Lifecycle.PostStart},
					{"preStop", c.Lifecycle.PreStop},
				}
				for _, item := range handlers {
					if item.handler != nil && item.handler.HTTPGet != nil {
						return fmt.Errorf("%s.%s[%d].lifecycle.%s.httpGet: Forbidden: httpGet lifecycle handlers are not allowed when podNetwork is Isolated",
							fieldPath, group.field, i, item.name)
					}
				}
			}
		}
	}
	return nil
}

// podNetworkValue returns the effective pod network value; nil behaves as
// Default, as in Kubernetes.
func podNetworkValue(network *corev1.PodNetwork) corev1.PodNetwork {
	if network == nil {
		return corev1.PodNetworkDefault
	}
	return *network
}

// validatePodNetworkImmutable rejects a change to spec.podNetwork on an
// existing Pod. nil and Default are the same effective value.
func validatePodNetworkImmutable(old, next *corev1.PodNetwork) error {
	if podNetworkValue(old) != podNetworkValue(next) {
		return fmt.Errorf("spec.podNetwork: Invalid value: %q: field is immutable", podNetworkValue(next))
	}
	return nil
}

// validatePodEvictionResponders rejects the 1.38 evictionResponders field.
func validatePodEvictionResponders(fieldPath string, spec *corev1.PodSpec) error {
	if spec != nil && len(spec.EvictionResponders) > 0 {
		return fmt.Errorf("%s.evictionResponders: Unsupported value: evictionResponders is not supported by q8s", fieldPath)
	}
	return nil
}

// validatePodProbes rejects probe shapes q8s cannot translate, using the
// same rules as the quadlet generator (quadlet.ValidateProbes). Called by
// validatePodSpecShape, which the create/update/patch handlers for Pods,
// Deployments, Jobs and CronJobs all run, so an unsupported probe fails with
// 422 at the API instead of being accepted and then silently ignored when the
// unit is rendered.
func validatePodProbes(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	for i := range spec.Containers {
		c := spec.Containers[i]
		if err := quadlet.ValidateProbes(c); err != nil {
			return fmt.Errorf("%s: container %q: %w", kind, c.Name, err)
		}
	}
	for i := range spec.InitContainers {
		c := spec.InitContainers[i]
		if !quadlet.IsNativeSidecar(c) {
			// Kubernetes rejects probes on a plain init container: it runs
			// once to completion and there is nothing to probe afterwards.
			if c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil {
				return fmt.Errorf("%s: init container %q: probes are not supported on init containers", kind, c.Name)
			}
			continue
		}
		if err := quadlet.ValidateProbes(c); err != nil {
			return fmt.Errorf("%s: init container %q: %w", kind, c.Name, err)
		}
	}
	return nil
}

// validatePodLifecycle rejects lifecycle hooks q8s cannot translate, using the
// same rules as the generator (quadlet.ValidateLifecycle). tcpSocket is
// deprecated for hooks in Kubernetes and rejected here instead of being passed
// to podman. A plain init container may not carry a lifecycle at all; a native
// sidecar may.
func validatePodLifecycle(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	grace := quadlet.TerminationGracePeriodSeconds(spec)
	for i := range spec.Containers {
		c := spec.Containers[i]
		if err := quadlet.ValidateLifecycle(c, grace); err != nil {
			return fmt.Errorf("%s: container %q: %w", kind, c.Name, err)
		}
	}
	for i := range spec.InitContainers {
		c := spec.InitContainers[i]
		if !quadlet.IsNativeSidecar(c) {
			if c.Lifecycle != nil {
				return fmt.Errorf("%s: init container %q: lifecycle is not supported on init containers", kind, c.Name)
			}
			continue
		}
		if err := quadlet.ValidateLifecycle(c, grace); err != nil {
			return fmt.Errorf("%s: init container %q: %w", kind, c.Name, err)
		}
	}
	return nil
}

// validatePodSysctls rejects a sysctl q8s cannot render or that conflicts with
// the pod's host namespaces. It reuses quadlet.ValidateSysctls, the same rule
// every render path applies, so a bad sysctl gets 422 at the API instead of
// being stored and then failing to generate a unit. Namespaced sysctls outside
// the Kubernetes safe set pass here and are made administrator-only by
// quadlet.HostAccessReasons.
func validatePodSysctls(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	if err := quadlet.ValidateSysctls(*spec); err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	return nil
}

// validatePodExecStrings rejects a NUL byte in a container's free-form exec
// strings: command and args elements, literal env values and exec probe
// commands. It reuses quadlet.ValidateCommandArgsEnv, the same rule the
// generator applies, so a NUL fails with 422 at the API instead of being
// stored and then failing to render. Called by validatePodSpecShape, so every
// kind (Pod, Deployment, Job, CronJob) gets it on create, update and patch.
// Newlines and every other character are legal there and passed verbatim.
func validatePodExecStrings(kind string, spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	for _, c := range quadlet.AllContainers(spec) {
		if err := quadlet.ValidateCommandArgsEnv(c); err != nil {
			return fmt.Errorf("%s: container %q: %w", kind, c.Name, err)
		}
	}
	return nil
}

// validateUserNSSizeAnnotation rejects a malformed q8s.io/userns-size value.
// Pods, Deployments, Jobs and CronJobs all read it from their pod (template)
// metadata, so every create, update and patch path calls this before storing
// the object. The generator has its own fallback for objects that bypass the
// API (reconciliation, label imports).
func validateUserNSSizeAnnotation(kind string, annotations map[string]string) error {
	v, ok := annotations[quadlet.AnnotationUserNSSize]
	if !ok {
		return nil
	}
	if err := quadlet.ValidateUserNSSize(v); err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	return nil
}

// validateCronJobTimeZone rejects a malformed CronJob spec.timeZone. A nil
// pointer means the field is unset and keeps the controller's local zone, as
// Kubernetes does. The handler calls this on create, update and patch (and
// the apply middleware funnels into patch) so an invalid zone fails with 422
// before the object is stored. The generator validates the zone again for
// objects that bypass the API.
func validateCronJobTimeZone(timeZone *string) error {
	if timeZone == nil {
		return nil
	}
	if err := quadlet.ValidateCronTimeZone(*timeZone); err != nil {
		return fmt.Errorf("cronjob spec.timeZone: %w", err)
	}
	return nil
}

// validatePodAnnotations rejects q8s pod annotations that cannot be honored
// by the requested shape. replicas is 0 for a bare Pod. Probe handlers and
// the reserved ServiceAccount workload mount path are checked here too,
// because Pods and Deployments share this choke point and both are the same
// kind of unrepresentable spec.
func validatePodAnnotations(kind string, spec *corev1.PodSpec, labels, annotations map[string]string, replicas int32) error {
	if err := validateLabels("metadata.labels", labels); err != nil {
		return err
	}
	if err := validateUserNSSizeAnnotation(kind, annotations); err != nil {
		return err
	}
	if err := validatePodSpecShape(kind, spec, podSpecValidation{fieldPath: podTemplateSpecFieldPath(kind)}); err != nil {
		return err
	}
	podShape := quadlet.IsPodShape(spec)
	if _, ok := annotations[quadlet.AnnotationSocketActivation]; ok {
		pod := &corev1.Pod{}
		pod.Annotations = annotations
		if spec != nil {
			pod.Spec = *spec
		}
		if err := quadlet.ValidateSocketActivation(pod); err != nil {
			return fmt.Errorf("%s: %w", kind, err)
		}
		if podShape {
			return fmt.Errorf("%s: annotation %s is not supported on multi-container pods", kind, quadlet.AnnotationSocketActivation)
		}
		if replicas > 1 {
			return fmt.Errorf("%s: annotation %s requires replicas <= 1, got %d (two instances cannot own the same listen socket)", kind, quadlet.AnnotationSocketActivation, replicas)
		}
	}
	if v, ok := annotations[annAttachAllNetworks]; ok {
		attachAll, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s: annotation %s: value %q is invalid: must be a boolean", kind, annAttachAllNetworks, v)
		}
		if attachAll && podShape {
			return fmt.Errorf("%s: annotation %s is not supported on multi-container pods", kind, annAttachAllNetworks)
		}
		if attachAll && replicas > 1 {
			return fmt.Errorf("%s: annotation %s requires replicas <= 1, got %d (every instance would claim the same fixed address in each namespace network)", kind, annAttachAllNetworks, replicas)
		}
	}
	return nil
}

// objectIdentityMatchesURL makes the object from a request body name the same
// object as the URL: an empty namespace (and an empty name on a named URL) is
// filled in from the URL. On a create (no name in the URL) an empty name
// with metadata.generateName set gets a generated name. A differing namespace or name is refused with the
// Kubernetes messages, and the Status has already been written. Every
// namespaced create, update, patch and apply path uses this helper so
// authorization always sees the namespace the object will be stored in.
func (s *Server) objectIdentityMatchesURL(w http.ResponseWriter, obj metav1.Object, urlNS, urlName string) bool {
	if obj.GetNamespace() == "" {
		obj.SetNamespace(urlNS)
	} else if obj.GetNamespace() != urlNS {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest",
			"the namespace of the provided object does not match the namespace sent on the request")
		return false
	}
	if urlName == "" {
		if obj.GetName() == "" && obj.GetGenerateName() != "" {
			obj.SetName(generateObjectName(obj.GetGenerateName()))
		}
		return true
	}
	if obj.GetName() == "" {
		obj.SetName(urlName)
	} else if obj.GetName() != urlName {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest",
			"the name of the object (%s) does not match the name on the URL (%s)", obj.GetName(), urlName)
		return false
	}
	return true
}

// defaultHostNetworkHostPorts applies the Kubernetes default for pods on
// the host network: a port with no hostPort gets hostPort = containerPort.
// Every pod spec write passes validatePodSpecShape, which calls this first,
// so the stored object carries the defaulted value as in Kubernetes.
func defaultHostNetworkHostPorts(spec *corev1.PodSpec) {
	if spec == nil || !spec.HostNetwork {
		return
	}
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range containers {
			for j := range containers[i].Ports {
				if containers[i].Ports[j].HostPort == 0 {
					containers[i].Ports[j].HostPort = containers[i].Ports[j].ContainerPort
				}
			}
		}
	}
}

// validateHostNetworkHostPorts refuses a hostNetwork pod whose hostPort
// differs from its containerPort, with the Kubernetes message.
func validateHostNetworkHostPorts(fieldPath string, spec *corev1.PodSpec) error {
	if spec == nil || !spec.HostNetwork {
		return nil
	}
	for _, group := range []struct {
		field      string
		containers []corev1.Container
	}{{"initContainers", spec.InitContainers}, {"containers", spec.Containers}} {
		for i, c := range group.containers {
			for j, p := range c.Ports {
				if p.HostPort != p.ContainerPort {
					return fmt.Errorf("%s.%s[%d].ports[%d].hostPort: Invalid value: %d: must match `containerPort` when `hostNetwork` is true",
						fieldPath, group.field, i, j, p.HostPort)
				}
			}
		}
	}
	return nil
}

// generateObjectName turns metadata.generateName into a name the way the
// Kubernetes API server does: the prefix, cut to 58 characters, plus five
// random characters. The result still goes through validateName.
func generateObjectName(prefix string) string {
	const maxPrefix = 63 - 5
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	return prefix + utilrand.String(5)
}

// validatePatchedIdentity checks that a PATCH did not alter the object's
// namespace or name. Real k8s rejects metadata.name/namespace changes, and
// q8s's Store.Update* keys on the patched object's own identity, so a patch
// that changed them would either fail the lookup or silently re-key and
// overwrite another object. namespaced handlers use
// objectIdentityMatchesURL; this error-returning form stays for the
// cluster-scoped RBAC path.
func validatePatchedIdentity(kind, patchedNS, patchedName, urlNS, urlName string) error {
	if err := validateName("namespace", patchedNS); err != nil {
		return err
	}
	if err := validateName("name", patchedName); err != nil {
		return err
	}
	if patchedNS != urlNS {
		return fmt.Errorf("the namespace of the provided object does not match the namespace sent on the request")
	}
	if patchedName != urlName {
		return fmt.Errorf("the name of the object (%s) does not match the name on the URL (%s)", patchedName, urlName)
	}
	return nil
}
