package hostcheck

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/names"
	"q8s/internal/quadlet"
)

// ErrQuadletNotFound reports that no quadlet generator binary was found. The
// real QuadletDryRun implementation returns it, and the feature checks turn it
// into one informational check instead of one failure per feature.
var ErrQuadletNotFound = errors.New("quadlet generator not found")

const (
	featureNamespace = "q8s-doctor"
	featureImage     = "example.com/demo-app:latest"
	featureInitImage = "example.com/demo-init:latest"
)

// featureSample is one rendered q8s feature, held in memory until the doctor
// writes it to a private temp dir and asks the installed quadlet generator to
// convert it.
type featureSample struct {
	id    string
	title string
	build func() (map[string][]byte, error)
}

// featureSamples lists the features q8s renders on every podman version. The
// tests call the builders directly, and the doctor runs each one through the
// installed generator in its own temp dir, so the whole set shares one
// rendering path with the server.
func featureSamples(env Env) []featureSample {
	samples := []featureSample{
		{id: "feature-pod-init", title: "pod with init containers", build: featurePodInit},
		{id: "feature-pod-sidecar", title: "pod with a native sidecar", build: featurePodSidecar},
		{id: "feature-container", title: "single container", build: featureContainer},
		{id: "feature-probes", title: "container probes", build: featureProbes},
		{id: "feature-lifecycle", title: "container lifecycle hooks", build: featureLifecycle},
		{id: "feature-capabilities", title: "container capabilities", build: featureCapabilities},
		{id: "feature-security", title: "container security context", build: featureSecurity},
	}
	// UserNS=auto only exists when the host has the subordinate id range for
	// it. The sample is skipped silently otherwise, matching the userns check.
	if UserNSAvailable(env) {
		samples = append(samples, featureSample{id: "feature-userns", title: "pod user namespace", build: featureUserNS})
	}
	samples = append(samples,
		featureSample{id: "feature-sysctls", title: "pod sysctls", build: featureSysctls},
		featureSample{id: "feature-host-network", title: "host network pod", build: featureHostNetwork},
		featureSample{id: "feature-devices", title: "host and GPU devices", build: featureDevices},
		featureSample{id: "feature-volumes", title: "pod volumes", build: featureVolumes},
		featureSample{id: "feature-shm-ulimits", title: "shared memory size and ulimits", build: featureShmUlimits},
		featureSample{id: "feature-job", title: "job with an init container", build: featureJob},
		featureSample{id: "feature-network", title: "namespace network with DNS", build: featureNetwork},
	)
	return samples
}

// checkFeatures asks the installed quadlet generator to convert one sample per
// q8s feature. A failure is reported only for the feature whose temp dir the
// generator rejected, so the operator sees the exact broken key.
func checkFeatures(env Env) []Check {
	if env.QuadletDryRun == nil {
		return []Check{featureGeneratorInfo()}
	}

	samples := featureSamples(env)
	var checks []Check
	for _, sample := range samples {
		c, missing := runFeatureSample(env, sample)
		if missing {
			return []Check{featureGeneratorInfo()}
		}
		checks = append(checks, c)
	}
	if len(checks) == 0 {
		return []Check{featureGeneratorInfo()}
	}
	return checks
}

func featureGeneratorInfo() Check {
	return Check{
		ID:     "features",
		Title:  "quadlet feature support",
		Status: StatusInfo,
		Detail: "quadlet generator not found; skipped the per-feature checks",
		Loss:   "cannot verify that the installed podman accepts what q8s renders",
		Fix:    "install podman 5 or newer",
	}
}

func runFeatureSample(env Env, sample featureSample) (Check, bool) {
	c := Check{ID: sample.id, Title: sample.title}
	files, err := sample.build()
	if err != nil {
		c.Status = StatusFail
		c.Detail = err.Error()
		c.Loss = "the " + sample.title + " sample cannot be rendered"
		c.Fix = "report this to q8s with the podman version"
		return c, false
	}

	dir, err := os.MkdirTemp("", "q8s-doctor-"+strings.TrimPrefix(sample.id, "feature-")+"-")
	if err != nil {
		c.Status = StatusFail
		c.Detail = err.Error()
		c.Loss = "cannot write the sample units to a temp dir"
		c.Fix = "check that the temp directory is writable"
		return c, false
	}
	defer os.RemoveAll(dir)

	if err := writeFeatureFiles(dir, files); err != nil {
		c.Status = StatusFail
		c.Detail = err.Error()
		c.Loss = "cannot write the sample units to a temp dir"
		c.Fix = "check that the temp directory is writable"
		return c, false
	}

	out, runErr := env.QuadletDryRun(dir)
	if errors.Is(runErr, ErrQuadletNotFound) || errors.Is(runErr, os.ErrNotExist) {
		return Check{}, true
	}
	if detail, failed := featureGeneratorFailure(out, runErr); failed {
		c.Status = StatusFail
		c.Detail = detail
		c.Loss = "pods using " + sample.title + " get no generated service and never start"
		c.Fix = "upgrade podman, or report this to q8s with the podman version"
		return c, false
	}

	c.Status = StatusOK
	c.Detail = "installed quadlet accepts the sample units"
	return c, false
}

func writeFeatureFiles(dir string, files map[string][]byte) error {
	for name, content := range files {
		path := filepath.Join(dir, name)
		if filepath.Dir(path) != dir {
			return fmt.Errorf("sample file %q is not directly below the temp dir", name)
		}
		if err := os.WriteFile(path, content, 0644); err != nil {
			return err
		}
	}
	return nil
}

// featureGeneratorFailure extracts the generator's own error line(s). Quadlet
// prints accepted units to stdout and names a rejected file in a line of the
// form `converting "x.pod": unsupported key ...`, so the rest of a service
// dump must not end up in the report.
func featureGeneratorFailure(out string, runErr error) (string, bool) {
	var lines []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !isGeneratorErrorLine(line) {
			continue
		}
		if !seen[line] {
			seen[line] = true
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		return strings.Join(lines, "\n"), true
	}
	if runErr != nil {
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			return trimmed, true
		}
		return runErr.Error(), true
	}
	return "", false
}

func isGeneratorErrorLine(line string) bool {
	if strings.Contains(line, "unsupported key") {
		return true
	}
	idx := strings.Index(line, `converting "`)
	if idx < 0 {
		return false
	}
	rest := line[idx+len(`converting "`):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return false
	}
	after := strings.TrimSpace(rest[end+1:])
	if strings.HasPrefix(after, ":") {
		return strings.TrimSpace(strings.TrimPrefix(after, ":")) != ""
	}
	after = strings.ToLower(after)
	for _, marker := range []string{"error", "unsupported", "invalid", "failed", "cannot"} {
		if strings.Contains(after, marker) {
			return true
		}
	}
	return false
}

func featurePod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: featureNamespace,
			Labels:    map[string]string{"app.kubernetes.io/name": "demo-app"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: featureImage,
			}},
		},
	}
}

func featureAppContainer(name string) corev1.Container {
	return corev1.Container{Name: name, Image: featureImage}
}

func featureUnits(pod *corev1.Pod) (map[string][]byte, error) {
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		return nil, err
	}
	return addFeatureNetworks(files)
}

func featureContainerUnits(pod *corev1.Pod) (map[string][]byte, error) {
	content, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		return nil, err
	}
	return addFeatureNetworks(map[string][]byte{
		names.Host(names.KindPodContainerFile, pod.Namespace, pod.Name, ""): content,
	})
}

func featurePodInit() (map[string][]byte, error) {
	pod := featurePod("pod-init")
	pod.Spec.InitContainers = []corev1.Container{{
		Name:    "prepare",
		Image:   featureInitImage,
		Command: []string{"/bin/sh", "-c"},
		Args:    []string{"echo preparing"},
	}}
	pod.Spec.Containers = []corev1.Container{
		featureAppContainer("app"),
		featureAppContainer("metrics"),
	}
	return featureUnits(pod)
}

func featurePodSidecar() (map[string][]byte, error) {
	pod := featurePod("pod-sidecar")
	always := corev1.ContainerRestartPolicyAlways
	pod.Spec.InitContainers = []corev1.Container{{
		Name:          "log-shipper",
		Image:         featureInitImage,
		RestartPolicy: &always,
		Command:       []string{"/bin/sh", "-c"},
		Args:          []string{"tail -f /dev/null"},
	}}
	return featureUnits(pod)
}

func featureContainer() (map[string][]byte, error) {
	pod := featurePod("container")
	c := &pod.Spec.Containers[0]
	c.ImagePullPolicy = corev1.PullAlways
	c.Command = []string{"/bin/sh", "-c"}
	c.Args = []string{"exec /usr/local/bin/demo-app --listen=:8080"}
	c.Env = []corev1.EnvVar{
		{Name: "DEMO_MODE", Value: "production"},
		{Name: "DEMO_PORT", Value: "8080"},
	}
	c.Ports = []corev1.ContainerPort{{
		Name:          "http",
		ContainerPort: 8080,
		HostPort:      8080,
		Protocol:      corev1.ProtocolTCP,
	}}
	c.Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}
	// The sample always carries the limit keys, even on a host where the
	// controllers are not delegated: the installed generator has to accept
	// what q8s renders for them.
	restore := quadlet.SetCgroupOverride(true, true)
	defer restore()
	return featureContainerUnits(pod)
}

func featureProbes() (map[string][]byte, error) {
	pod := featurePod("probes")
	c := &pod.Spec.Containers[0]
	c.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}
	c.LivenessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
			Command: []string{"/bin/sh", "-c", "test -f /tmp/ready"},
		}},
		PeriodSeconds:    5,
		TimeoutSeconds:   2,
		FailureThreshold: 3,
	}
	c.ReadinessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/readyz",
			Port: intstr.FromInt32(8080),
		}},
		PeriodSeconds: 5,
	}
	c.StartupProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/healthz",
			Port: intstr.FromInt32(8080),
		}},
		PeriodSeconds:    2,
		FailureThreshold: 30,
	}
	return featureContainerUnits(pod)
}

func featureLifecycle() (map[string][]byte, error) {
	pod := featurePod("lifecycle")
	c := &pod.Spec.Containers[0]
	c.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}
	c.Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{
			Command: []string{"/bin/sh", "-c", "sleep 2"},
		}},
		PostStart: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/started",
			Port: intstr.FromInt32(8080),
		}},
	}
	previous := quadlet.HookBinary()
	if err := quadlet.SetHookBinary("/usr/libexec/q8s"); err != nil {
		return nil, err
	}
	defer quadlet.SetHookBinary(previous)
	return featureContainerUnits(pod)
}

func featureCapabilities() (map[string][]byte, error) {
	pod := featurePod("capabilities")
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{
			Add:  []corev1.Capability{"NET_BIND_SERVICE"},
			Drop: []corev1.Capability{"ALL"},
		},
	}
	return featureContainerUnits(pod)
}

func featureSecurity() (map[string][]byte, error) {
	pod := featurePod("security")
	privileged := true
	runAsUser := int64(1000)
	runAsGroup := int64(1000)
	fsGroup := int64(2000)
	readOnlyRoot := true
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		FSGroup:            &fsGroup,
		SupplementalGroups: []int64{3000},
	}
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		Privileged: &privileged,
		RunAsUser:  &runAsUser,
		RunAsGroup: &runAsGroup,
		// q8s renders privileged, runAsUser, runAsGroup and the pod's
		// fsGroup/supplementalGroups. The other fields stay in the object so
		// a future renderer that translates them is covered by this sample
		// automatically.
		ReadOnlyRootFilesystem: &readOnlyRoot,
	}
	return featureContainerUnits(pod)
}

func featureUserNS() (map[string][]byte, error) {
	pod := featurePod("userns")
	restore := quadlet.SetUserNS(true)
	defer restore()
	return featureContainerUnits(pod)
}

func featureSysctls() (map[string][]byte, error) {
	pod := featurePod("sysctls")
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		Sysctls: []corev1.Sysctl{{
			Name:  "net.ipv4.ping_group_range",
			Value: "0 2147483647",
		}},
	}
	return featureContainerUnits(pod)
}

func featureHostNetwork() (map[string][]byte, error) {
	pod := featurePod("host-network")
	pod.Spec.HostNetwork = true
	pod.Spec.Containers = []corev1.Container{
		featureAppContainer("app"),
		featureAppContainer("metrics"),
	}
	return featureUnits(pod)
}

func featureDevices() (map[string][]byte, error) {
	pod := featurePod("devices")
	one := resource.MustParse("1")
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("example.com/null"): one,
		quadlet.GPULimitResource:                one,
		quadlet.AMDGPULimitResource:             one,
	}
	devices := map[string]string{"example.com/null": "/dev/null"}
	content, err := quadlet.ContainerWithDevices(pod.Name, pod, "", nil, nil, "", nil, devices)
	if err != nil {
		return nil, err
	}
	return addFeatureNetworks(map[string][]byte{
		names.Host(names.KindPodContainerFile, pod.Namespace, pod.Name, ""): content,
	})
}

func featureVolumes() (map[string][]byte, error) {
	pod := featurePod("volumes")
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
		{Name: "data", MountPath: "/data"},
		{Name: "data", MountPath: "/data/archive", SubPath: "archive"},
		{Name: "config", MountPath: "/etc/demo", ReadOnly: true},
		{Name: "secret", MountPath: "/etc/demo-secret", ReadOnly: true},
		{Name: "cache", MountPath: "/cache", SubPath: "work"},
	}
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-config"}}}},
		{Name: "secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "demo-secret"}}},
		{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: featureNamespace},
	}
	pvcMap := map[string]*corev1.PersistentVolumeClaim{"data": claim}
	content, err := quadlet.Container(pod.Name, pod, "/run/q8s-doctor/configmaps", nil, pvcMap, "", nil)
	if err != nil {
		return nil, err
	}
	volume, err := quadlet.Volume(claim)
	if err != nil {
		return nil, err
	}
	if volume == nil {
		return nil, fmt.Errorf("PVC sample rendered no .volume file")
	}
	files := map[string][]byte{
		names.Host(names.KindPodContainerFile, pod.Namespace, pod.Name, ""): content,
		quadlet.PVCVolumeFileBase(claim) + ".volume":                        volume,
	}
	return addFeatureNetworks(files)
}

func featureShmUlimits() (map[string][]byte, error) {
	pod := featurePod("shm-ulimits")
	pod.Annotations = map[string]string{
		quadlet.AnnotationUlimits: "memlock=-1:-1,nofile=65536",
	}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "shm", MountPath: "/dev/shm"}}
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "shm",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium:    corev1.StorageMediumMemory,
			SizeLimit: quantityPtr("64Mi"),
		}},
	}}
	return featureContainerUnits(pod)
}

func featureJob() (map[string][]byte, error) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: featureNamespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{
					Name:    "prepare",
					Image:   featureInitImage,
					Command: []string{"/bin/sh", "-c"},
					Args:    []string{"echo preparing"},
				}},
				Containers: []corev1.Container{featureAppContainer("app")},
			},
		}},
	}
	files, err := quadlet.JobUnits(job.Name, job, "", nil, "")
	if err != nil {
		return nil, err
	}
	return addFeatureNetworks(files)
}

func featureNetwork() (map[string][]byte, error) {
	content, err := quadlet.NetworkWithDNS(featureNamespace, []string{quadlet.RootlessDNSForward})
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		names.Host(names.KindNetwork, featureNamespace, "") + ".network": content,
	}, nil
}

// addFeatureNetworks makes every Network=x.network line of a sample resolve by
// rendering the referenced namespace network into the same temp dir. The
// generator reads only that dir, so a dangling reference would fail the
// feature for the wrong reason.
func addFeatureNetworks(files map[string][]byte) (map[string][]byte, error) {
	for _, ref := range featureReferences(files, ".network") {
		if _, ok := files[ref]; ok {
			continue
		}
		namespace := strings.TrimSuffix(strings.TrimPrefix(ref, "q8s-"), ".network")
		if namespace == ref || namespace == "" {
			return nil, fmt.Errorf("sample references unrenderable network %q", ref)
		}
		content, err := quadlet.NetworkWithDNS(namespace, nil)
		if err != nil {
			return nil, err
		}
		files[ref] = content
	}
	return files, featureReferencesOK(files)
}

// featureReferences returns the unit files a sample's Network=, Volume= and
// Pod= lines name, sorted and without duplicates.
func featureReferences(files map[string][]byte, suffix string) []string {
	seen := make(map[string]bool)
	var refs []string
	for _, content := range files {
		for _, line := range strings.Split(string(content), "\n") {
			ref := featureReference(line, suffix)
			if ref == "" || seen[ref] {
				continue
			}
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	sort.Strings(refs)
	return refs
}

func featureReference(line, suffix string) string {
	line = strings.TrimSpace(line)
	var value string
	for _, key := range []string{"Network=", "Volume=", "Pod="} {
		if strings.HasPrefix(line, key) {
			value = strings.TrimPrefix(line, key)
			break
		}
	}
	if value == "" {
		return ""
	}
	if i := strings.IndexAny(value, ":,"); i >= 0 {
		value = value[:i]
	}
	if !strings.HasSuffix(value, suffix) {
		return ""
	}
	return value
}

func featureReferencesOK(files map[string][]byte) error {
	for _, suffix := range []string{".network", ".volume", ".pod"} {
		for _, ref := range featureReferences(files, suffix) {
			if _, ok := files[ref]; !ok {
				return fmt.Errorf("sample references %q but the temp dir has no such file", ref)
			}
		}
	}
	return nil
}

func quantityPtr(value string) *resource.Quantity {
	q := resource.MustParse(value)
	return &q
}
