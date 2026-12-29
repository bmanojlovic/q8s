package quadlet

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/cronruns"
	"q8s/internal/names"
)

const (
	// ManagedByLabel is the exact line q8s writes into the main section of
	// every unit it generates. The server uses it to recognise its own files
	// (and only those) when cleaning up stale units after a redeploy.
	ManagedByLabel = "Label=" + managedByLabelKey + "=q8s"

	// managedByLabelKey is the key of ManagedByLabel.
	managedByLabelKey = "app.kubernetes.io/managed-by"

	// TemplateHashLabel is the key of the label carrying a hash of the
	// rendered unit content. A repeated deploy of an unchanged spec can then
	// leave the file and its service alone.
	TemplateHashLabel = "q8s.io/template-hash"

	// ClaimNamespaceLabel, ClaimNameLabel and ClaimUIDLabel are the labels a
	// new PVC .volume file puts on its Podman volume. They let the read-only
	// PersistentVolume view and static binding identify retained volumes
	// without parsing the volume name.
	ClaimNamespaceLabel = "q8s.io/claim-namespace"
	ClaimNameLabel      = "q8s.io/claim-name"
	ClaimUIDLabel       = "q8s.io/claim-uid"
)

// withTemplateHashForAliases appends the template-hash label to the main
// section of a rendered unit. The hash is computed over the content before the
// label is added and without the pod's own user labels and annotations, so
// rendering the same input twice always produces the same hash, and a
// metadata-only pod label or annotation change leaves every non-user line (this
// label included) untouched. A template change still changes the hash, because
// it changes a rendered line that is not user metadata.
//
// AddHost= lines are left out of the hash because q8s's own Service aliases
// change when a Service is created or deleted; the pod's explicit
// spec.hostAliases are folded back in so a template hostAliases change still
// changes the hash. Stop timeout lines are left out too so an upgrade that
// only adds them does not rewrite the hash of a default-grace unit; a grace
// period other than the default is folded back in so a template change still
// changes the hash.
// Only .container and .pod content is passed here: a .timer has no Label key.
func withTemplateHashForAliases(content []byte, userAliases []corev1.HostAlias, grace ...int64) []byte {
	hashContent := stripStopTimeoutLines(stripAddHostLines(StripUserMetadata(content)))
	if fingerprint := hostAliasesFingerprint(userAliases); fingerprint != "" {
		hashContent = append(hashContent, []byte("\n\x00user-host-aliases\x00\n"+fingerprint)...)
	}
	gracePeriod := DefaultTerminationGracePeriodSeconds
	if len(grace) > 0 {
		gracePeriod = grace[0]
	}
	if gracePeriod != DefaultTerminationGracePeriodSeconds {
		hashContent = append(hashContent, []byte(fmt.Sprintf("\n\x00termination-grace-period\x00\n%d", gracePeriod))...)
	}
	sum := sha256.Sum256(hashContent)
	label := fmt.Sprintf("Label=%s=%x\n", TemplateHashLabel, sum[:6])
	s := string(content)
	if strings.HasPrefix(s, "[Pod]\n") {
		label = "PodmanArgs=--label=" + strings.TrimPrefix(label, "Label=")
	}
	if i := strings.Index(s, "\n\n["); i >= 0 {
		return []byte(s[:i+1] + label + s[i+1:])
	}
	return []byte(s + label)
}

// podLabelArgPrefix starts a pod label written through PodmanArgs (see
// writePodLabelArgs).
const podLabelArgPrefix = "PodmanArgs=--label="

// LabelLine returns a quadlet line in its Label= form: a pod label written as
// PodmanArgs=--label=k=v reads as Label=k=v, so ownership and template-hash
// checks match .pod files of either format. Other lines are returned as is.
func LabelLine(line string) string {
	if rest, ok := strings.CutPrefix(line, podLabelArgPrefix); ok {
		return "Label=" + rest
	}
	return line
}

// writeImageAndPull emits the Image= line plus a Pull= line derived from the
// container's imagePullPolicy, translating Kubernetes pull semantics to
// podman quadlet's Pull= key. Before this, q8s emitted no Pull= at all, so
// the unit inherited quadlet's implicit "missing" — indistinguishable from
// what we now emit for an unset policy, but the explicit line means a user
// who sets imagePullPolicy: Always actually gets Pull=always and their image
// refreshes on restart/rollout (the tic-864b bug: it was being dropped
// entirely). We honor whatever imagePullPolicy the user set and impose no
// default of our own beyond the neutral "missing". Callers have already
// validated the image string. See tic-864b.
func writeImageAndPull(b *strings.Builder, c corev1.Container) {
	b.WriteString(fmt.Sprintf("Image=%s\n", c.Image))
	b.WriteString(fmt.Sprintf("Pull=%s\n", pullPolicyToQuadlet(c.ImagePullPolicy)))
}

// pullPolicyToQuadlet maps a Kubernetes imagePullPolicy to a podman quadlet
// Pull= value. An explicit policy is honored verbatim; an unset policy maps
// to missing (pull only if the image isn't present locally) — the same
// neutral default podman quadlet uses, so q8s imposes nothing beyond what the
// user asked for. To get an image refresh on every restart, set
// imagePullPolicy: Always explicitly.
func pullPolicyToQuadlet(policy corev1.PullPolicy) string {
	switch policy {
	case corev1.PullNever:
		return "never"
	case corev1.PullAlways:
		return "always"
	case corev1.PullIfNotPresent:
		return "missing"
	default: // unset
		return "missing"
	}
}

// writeResourceLimits translates a Pod's resource limits into podman run
// flags via PodmanArgs=. All three (memory, swap, cpu) go through PodmanArgs
// rather than the native quadlet Memory= key: older podman quadlet
// generators (e.g. 5.4.2) reject the native Memory= key outright
// ("unsupported key Memory") and then emit NO unit at all, silently
// stranding the pod — whereas PodmanArgs is opaque passthrough every version
// accepts (it's already how --cpus is emitted). Same runtime effect as
// Memory= (both become `podman run --memory <bytes>`), but portable across
// podman versions. See tic-ecac.
//
// Limits are only emitted when the corresponding cgroup controller is
// delegated to the current process; on a rootless host where it isn't,
// setting the limit would make runc fail at container create, so it's
// silently skipped. resource.Quantity fields are validated by k8s's own
// JSON decoding before reaching here.
func writeResourceLimits(b *strings.Builder, limits corev1.ResourceList) {
	if mem, ok := limits[corev1.ResourceMemory]; ok && !mem.IsZero() && cgroupMemoryAvailable() {
		// --memory sets the limit; --memory-swap=-1 disables the swap
		// limit so runc doesn't try to write memory.swap.max, which
		// doesn't exist on cgroup v2 hosts without the swap controller.
		b.WriteString(fmt.Sprintf("PodmanArgs=--memory=%d --memory-swap=-1\n", mem.Value()))
	}
	if cpu, ok := limits[corev1.ResourceCPU]; ok && !cpu.IsZero() && cgroupCPUAvailable() {
		cores := float64(cpu.MilliValue()) / 1000.0
		b.WriteString(fmt.Sprintf("PodmanArgs=--cpus=%s\n", strconv.FormatFloat(cores, 'f', -1, 64)))
	}
}

// containerPrivileged reports whether the container asks for a privileged
// container. A nil securityContext or a nil privileged field means false.
func containerPrivileged(c corev1.Container) bool {
	return c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged
}

// writePodRunFlags translates the container and pod settings that have no
// native quadlet key onto podman run flags through PodmanArgs=. The pod's host
// namespaces are set per container (podman accepts --pid=host and --ipc=host
// on a container inside a pod), and stdin/tty are per container. Quadlet runs
// `podman run -d`, so conmon owns the pty and keeps stdin open, which is what
// the attach subresource connects to.
func writePodRunFlags(b *strings.Builder, spec corev1.PodSpec, c corev1.Container) {
	if containerPrivileged(c) {
		b.WriteString("PodmanArgs=--privileged\n")
	}
	if spec.HostPID {
		b.WriteString("PodmanArgs=--pid=host\n")
	}
	if spec.HostIPC {
		b.WriteString("PodmanArgs=--ipc=host\n")
	}
	if c.HostCgroupNamespace != nil {
		if *c.HostCgroupNamespace {
			b.WriteString("PodmanArgs=--cgroupns=host\n")
		} else {
			b.WriteString("PodmanArgs=--cgroupns=private\n")
		}
	}
	if c.Stdin {
		b.WriteString("PodmanArgs=--interactive\n")
	}
	if c.TTY {
		b.WriteString("PodmanArgs=--tty\n")
	}
}

// GPULimitResource is the extended resource name Kubernetes uses to request
// an NVIDIA GPU. q8s does not allocate individual devices: any request of at
// least one maps to the CDI device name nvidia.com/gpu=all, which podman
// resolves to every GPU CDI exposes on the host.
const GPULimitResource corev1.ResourceName = "nvidia.com/gpu"

// AMDGPULimitResource is the extended resource name the AMD GPU device plugin
// registers. As with nvidia.com/gpu, q8s does not allocate individual
// devices: any request of at least one passes /dev/kfd and every /dev/dri
// node, which is what ROCm needs. A workload picks a GPU itself through
// ROCR_VISIBLE_DEVICES or HIP_VISIBLE_DEVICES.
const AMDGPULimitResource corev1.ResourceName = "amd.com/gpu"

// IsGPUResource reports whether name is one of the GPU resources q8s maps to
// all host GPUs of that vendor rather than to a configured host device.
func IsGPUResource(name corev1.ResourceName) bool {
	return name == GPULimitResource || name == AMDGPULimitResource
}

// writeGPUDevice emits AddDevice= when the container requests a GPU. A zero
// or negative request emits nothing (Kubernetes only admits whole GPUs, but
// a malformed spec should not accidentally expose the host devices).
func writeGPUDevice(b *strings.Builder, limits corev1.ResourceList) {
	if gpu, ok := limits[GPULimitResource]; ok && gpu.CmpInt64(1) >= 0 {
		b.WriteString("AddDevice=nvidia.com/gpu=all\n")
	}
	if gpu, ok := limits[AMDGPULimitResource]; ok && gpu.CmpInt64(1) >= 0 {
		b.WriteString("AddDevice=/dev/kfd\nAddDevice=/dev/dri\n")
	}
}

// writeUlimits translates the q8s.io/ulimits annotation into one Ulimit=
// line per comma separated item. Podman has no single key for setting
// memlock and stacking in a GPU LLM server usually needs the same limit on
// every replica, so the pod (or pod template) carries the list and each
// generated unit repeats it. Every item is validated first: an item with a
// newline would otherwise open a second quadlet line.
func writeUlimits(b *strings.Builder, annotations map[string]string) error {
	raw, ok := annotations[AnnotationUlimits]
	if !ok || raw == "" {
		return nil
	}
	for _, item := range strings.Split(raw, ",") {
		if err := validateUlimitItem(item); err != nil {
			return err
		}
		b.WriteString(fmt.Sprintf("Ulimit=%s\n", item))
	}
	return nil
}

// writeEmptyDirShm translates the Kubernetes idiom for a larger /dev/shm:
// an emptyDir with medium: Memory mounted at /dev/shm. Podman always mounts
// its own /dev/shm, so the size has to go through ShmSize= instead of a
// Volume= line (a bind mount there would be rejected or shadow the tmpfs).
// Returns true when the volume was handled, including the no-sizeLimit case
// where the right translation is to emit nothing at all. Other emptyDir
// volumes return false and keep the existing named-volume line.
func writeEmptyDirShm(b *strings.Builder, vol corev1.Volume, mountPath string) bool {
	if !isEmptyDirShm(vol, mountPath) {
		return false
	}
	if vol.EmptyDir.SizeLimit != nil && vol.EmptyDir.SizeLimit.Sign() > 0 {
		b.WriteString(fmt.Sprintf("ShmSize=%d\n", vol.EmptyDir.SizeLimit.Value()))
	}
	return true
}

// isEmptyDirShm reports whether the volume is a memory-backed emptyDir
// mounted at /dev/shm, the Kubernetes idiom for a larger shared-memory
// mount. Callers decide whether the size goes on the container or the pod.
func isEmptyDirShm(vol corev1.Volume, mountPath string) bool {
	return vol.EmptyDir != nil && vol.EmptyDir.Medium == corev1.StorageMediumMemory && mountPath == "/dev/shm"
}

// ValidateEmptyDirModes checks the 1.38 emptyDir.mode field on every volume of
// a pod spec. The mode must fit the permission bits (0 to 01777), and the
// memory-backed /dev/shm idiom cannot honor it because it is rendered as
// ShmSize= instead of a volume mount. The API calls this through
// validateVolumes, and the renderers call it again for stored objects.
func ValidateEmptyDirModes(spec *corev1.PodSpec) error {
	if spec == nil {
		return nil
	}
	for i := range spec.Volumes {
		vol := &spec.Volumes[i]
		if vol.EmptyDir == nil || vol.EmptyDir.Mode == nil {
			continue
		}
		mode := *vol.EmptyDir.Mode
		if mode < 0 || mode > 01777 {
			return fmt.Errorf("spec.volumes[%d].emptyDir.mode: Invalid value: %d: must be between 0 and 01777", i, mode)
		}
		for _, c := range AllContainers(spec) {
			for _, vm := range c.VolumeMounts {
				if vm.Name == vol.Name && isEmptyDirShm(*vol, vm.MountPath) {
					return fmt.Errorf("spec.volumes[%d].emptyDir.mode: Unsupported value: %d: mode is not supported for a memory-backed emptyDir mounted at /dev/shm", i, mode)
				}
			}
		}
	}
	return nil
}

// cgroupMemoryAvailable reports whether the cgroup v2 memory controller is
// delegated to the current process. On rootless systems this is often just
// "pids" unless the sysadmin enables memory delegation.
func cgroupMemoryAvailable() bool {
	cgroupOnce.Do(detectCgroupControllers)
	return cgroupHasMemory
}

// cgroupCPUAvailable reports whether the cgroup v2 cpu controller is delegated.
func cgroupCPUAvailable() bool {
	cgroupOnce.Do(detectCgroupControllers)
	return cgroupHasCPU
}

// cgroupControllersDetected is the combined set of detected cgroup controllers,
// exposed for testing. Tests can override cgroupHasMemory/cgroupHasCPU via
// SetCgroupOverride.
var (
	cgroupOnce      sync.Once
	cgroupHasMemory bool
	cgroupHasCPU    bool
)

// userNSEnabled is the package-level switch for rootful UserNS=auto. It is
// off by default so rootless mode, tests and any rendering done before serve
// has probed the host keep producing exactly what q8s produced before user
// namespaces existed.
var userNSEnabled bool

// SetUserNS turns rootful user namespaces on for every unit rendered
// afterwards. Off by default (rootless, and tests). Returns a restore func for
// tests, matching SetCgroupOverride.
func SetUserNS(enabled bool) func() {
	orig := userNSEnabled
	userNSEnabled = enabled
	return func() {
		userNSEnabled = orig
	}
}

// podUsesUserNS reports whether this pod gets UserNS=auto. A user namespace
// combined with a host namespace (network, PID or IPC) gains no isolation:
// the workloads can already see or signal host processes, and hostNetwork
// pods additionally cannot bind host ports below 1024. A privileged container
// needs the host user namespace for the same reason: full capabilities in a
// user namespace still cannot reach host resources, and nsenter into host
// PID 1 needs the host user namespace. Any privileged container, including an
// init container, therefore keeps the whole pod in the host user namespace.
// hostUsers: true is the Kubernetes opt-out (pod.spec.hostUsers, KEP-127).
func podUsesUserNS(spec corev1.PodSpec) bool {
	if !userNSEnabled {
		return false
	}
	// Every host access reason (a privileged container or a host namespace)
	// means the pod keeps the host user namespace.
	if len(HostAccessReasons(spec, nil)) > 0 {
		return false
	}
	return true
}

// PodUsesUserNS reports whether a pod renders with UserNS=auto. Ephemeral
// containers use it to decide whether they must join the target's user
// namespace by path: a rootless q8s or a pod without a user namespace must
// not, because joining your own user namespace by path fails with EINVAL.
func PodUsesUserNS(spec corev1.PodSpec) bool { return podUsesUserNS(spec) }

// writeUserNS emits the UserNS= line for a pod that owns its user namespace.
// The size is part of the line because podman's auto sizing reads the image's
// /etc/passwd and /etc/group, so a small image (for example python:alpine)
// would otherwise get only 1024 ids and a chown to a higher uid would fail.
// The annotation override is re-validated here: the generator also runs on
// pods imported from container labels and startup reconciliation, which never
// pass through the API validation. An invalid value falls back to the default
// rather than reaching the unit file.
func writeUserNS(b *strings.Builder, annotations map[string]string) {
	b.WriteString(fmt.Sprintf("UserNS=auto:size=%d\n", userNSSize(annotations)))
}

// userNSSize returns the validated size override, or the default when the
// annotation is absent or invalid.
func userNSSize(annotations map[string]string) int {
	raw, ok := annotations[AnnotationUserNSSize]
	if !ok || raw == "" {
		return UserNSSizeDefault
	}
	n, err := parseUserNSSize(raw)
	if err != nil {
		return UserNSSizeDefault
	}
	return n
}

// SetCgroupOverride forces the memory/cpu controller flags for testing.
// It returns a function that restores the original values.
func SetCgroupOverride(memory, cpu bool) func() {
	cgroupOnce.Do(func() {}) // ensure detectCgroupControllers won't run
	origMem, origCPU := cgroupHasMemory, cgroupHasCPU
	cgroupHasMemory = memory
	cgroupHasCPU = cpu
	return func() {
		cgroupHasMemory = origMem
		cgroupHasCPU = origCPU
	}
}

func detectCgroupControllers() {
	// Default to available — safe for root and cgroup v1 systems where the
	// detection below doesn't apply.
	cgroupHasMemory = true
	cgroupHasCPU = true

	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return
	}
	// cgroup v2 unified: line starts with "0::/"
	var cgroupPath string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::/") {
			cgroupPath = strings.TrimPrefix(line, "0::")
			break
		}
	}
	if cgroupPath == "" {
		return // cgroup v1 or unparseable — assume available
	}

	// Walk up from the process cgroup to find the nearest controllers file
	// that reflects what our user session can delegate. The process's own
	// cgroup.controllers shows what it inherited; the parent's
	// cgroup.subtree_control shows what new children can use.
	controllers, err := os.ReadFile("/sys/fs/cgroup" + cgroupPath + "/cgroup.controllers")
	if err != nil {
		return
	}

	fields := strings.Fields(string(controllers))
	cgroupHasMemory = false
	cgroupHasCPU = false
	for _, f := range fields {
		switch f {
		case "memory":
			cgroupHasMemory = true
		case "cpu":
			cgroupHasCPU = true
		}
	}
}

// Container generates a .container quadlet file content from a Pod.
// configDir is the base directory where ConfigMap files are written (may be
// empty). serviceAliases are the names of any Services whose selector
// matches this pod's labels — the caller resolves that match (it requires
// looking across Store objects, which this package has no access to), and
// each one becomes a Podman network alias so aardvark-dns resolves the
// Service name straight to this container.
// pvcMap maps PVC claim names to their full objects so that volume mounts
// can inspect storageClassName and annotations. A nil map is safe and falls
// back to the default (named volume with :z).
//
// This is the single-container shape q8s has always produced. A pod with
// more than one container is rendered by PodUnits instead, which keeps the
// same per-container rendering but moves the pod-level settings into a .pod.
// The optional workload mount is only rendered when its Enabled flag is set
// and its Dir is non-empty; callers that omit it keep the historic output.
func Container(name string, pod *corev1.Pod, configDir string, serviceAliases []string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, networks []NetworkAttachment, workload ...WorkloadMount) ([]byte, error) {
	return ContainerWithDevices(name, pod, configDir, serviceAliases, pvcMap, envFile, networks, nil, workload...)
}

// ContainerWithDevices is Container with the configured host device map. The
// map comes from the server configuration; this package never reads it.
func ContainerWithDevices(name string, pod *corev1.Pod, configDir string, serviceAliases []string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, networks []NetworkAttachment, devices map[string]string, workload ...WorkloadMount) ([]byte, error) {
	// Name/namespace are validated here even though the API boundary
	// already checks them: the Podman-label import path (reconcilePodmanPods)
	// constructs pods from container labels, which nothing else vets, and a
	// newline or "../" in them would inject unit-file lines or traverse the
	// output filename. validateRefName is the same RFC-1123 shape every
	// other reference in this file goes through.
	if err := validateRefName("pod name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("pod namespace", pod.Namespace); err != nil {
		return nil, err
	}
	if len(pod.Spec.Containers) == 0 {
		return nil, fmt.Errorf("pod has no containers")
	}
	wm := workloadMountArg(workload)
	content, err := renderContainer(containerRender{
		pod:            pod,
		container:      pod.Spec.Containers[0],
		containerName:  podContainerName(pod.Namespace, name, ""),
		podName:        name,
		configDir:      configDir,
		serviceAliases: serviceAliases,
		networks:       networks,
		pvcMap:         pvcMap,
		envFile:        envFile,
		standalone:     true,
		workload:       wm,
		devices:        devices,
		argPlan:        planFor(wm.SecretArgs, false, pod.Spec.Containers[0].Name),
		argsEnvFile:    secretArgsFile(wm.SecretArgs),
	})
	if err != nil {
		return nil, err
	}
	return withTemplateHashForAliases(content, pod.Spec.HostAliases, TerminationGracePeriodSeconds(&pod.Spec)), nil
}

// JobContainer generates a .container quadlet for a Job's pod template.
// The unit runs once (no Restart) and exits with the container's exit code.
func JobContainer(name string, job *batchv1.Job, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, workload ...WorkloadMount) ([]byte, error) {
	return JobContainerWithDevices(name, job, configDir, pvcMap, envFile, nil, workload...)
}

// JobContainerWithDevices is JobContainer with the configured host device map.
func JobContainerWithDevices(name string, job *batchv1.Job, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, devices map[string]string, workload ...WorkloadMount) ([]byte, error) {
	spec := job.Spec.Template.Spec
	ns := job.Namespace
	if err := ValidateEmptyDirModes(&spec); err != nil {
		return nil, err
	}
	userNS := podUsesUserNS(spec)
	workloadMount := workloadMountArg(workload)
	var volumeSubPaths []namedVolumeSubPath

	if err := validateRefName("job name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("job namespace", ns); err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString("[Container]\n")

	if len(spec.Containers) == 0 {
		return nil, fmt.Errorf("job has no containers")
	}
	if err := validateImage(spec.Containers[0].Image); err != nil {
		return nil, err
	}
	writeImageAndPull(&b, spec.Containers[0])
	b.WriteString(fmt.Sprintf("ContainerName=%s\n", cronruns.JobContainerName(ns, name)))
	if userNS {
		writeUserNS(&b, job.Spec.Template.Annotations)
	}

	if err := writeCommandAndArgs(&b, spec.Containers[0], planFor(workloadMount.SecretArgs, false, spec.Containers[0].Name)); err != nil {
		return nil, err
	}

	if spec.Containers[0].WorkingDir != "" {
		if err := validatePath("workingDir", spec.Containers[0].WorkingDir); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("WorkingDir=%s\n", spec.Containers[0].WorkingDir))
	}

	if err := writeContainerSecurityIdentity(&b, spec, spec.Containers[0].SecurityContext); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}

	writeResourceLimits(&b, spec.Containers[0].Resources.Limits)
	writePodRunFlags(&b, spec, spec.Containers[0])
	writeContainerStopTimeout(&b, TerminationGracePeriodSeconds(&spec))
	if err := writeCapabilities(&b, spec.Containers[0]); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeSELinuxOptions(&b, spec, spec.Containers[0]); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeContainerSysctls(&b, spec); err != nil {
		return nil, err
	}

	if envFile != "" {
		if err := validatePath("envFile", envFile); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("EnvironmentFile=%s\n", envFile))
	}

	for _, env := range spec.Containers[0].Env {
		if err := validateEnvName(env.Name); err != nil {
			return nil, err
		}
		line, err := envLine(env.Name, env.Value)
		if err != nil {
			return nil, err
		}
		b.WriteString(line)
	}

	if err := writeWorkloadMount(&b, workloadMount, spec.Containers[0], userNS); err != nil {
		return nil, err
	}
	if err := writeUserHostAliases(&b, spec.HostAliases); err != nil {
		return nil, err
	}
	if err := writeHostAliases(&b, workloadMount.HostAliases); err != nil {
		return nil, err
	}

	for _, vol := range spec.Volumes {
		for _, c := range spec.Containers {
			for _, vm := range c.VolumeMounts {
				if vm.Name != vol.Name {
					continue
				}
				if err := validatePath("mountPath", vm.MountPath); err != nil {
					return nil, err
				}
				subPath, err := volumeMountSubPath(vol, vm)
				if err != nil {
					return nil, err
				}
				if writeEmptyDirShm(&b, vol, vm.MountPath) {
					continue
				}
				readOnly := volumeMountReadOnly(vm, vol)
				switch {
				case vol.PersistentVolumeClaim != nil:
					if err := validateRefName("persistentVolumeClaim.claimName", vol.PersistentVolumeClaim.ClaimName); err != nil {
						return nil, err
					}
					if pvc, ok := pvcMap[vol.PersistentVolumeClaim.ClaimName]; ok {
						line, err := pvcVolumeDirective(ns, pvc, vm.MountPath, subPath, readOnly, userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						if mount, ok := pvcNamedVolumeSubPath(pvc, subPath); ok {
							volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, mount)
						}
					} else if subPath != "" {
						volumeName := names.EffectivePVCVolumeName(ns, vol.PersistentVolumeClaim.ClaimName, "", false)
						line, err := namedVolumeMountDirective(volumeName, vm.MountPath, subPath, readOnly, "z", userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volumeName, volumeBase: volumeName, subPath: subPath})
					} else {
						b.WriteString(fmt.Sprintf("Volume=%s.volume:%s%s\n", names.EffectivePVCFileBase(ns, vol.PersistentVolumeClaim.ClaimName, "", false), vm.MountPath, volumeOptions(readOnly, "z", userNS, vm.BindMountOptions)))
					}
				case vol.ConfigMap != nil:
					if err := validateObjectRefName("configMap.name", vol.ConfigMap.Name); err != nil {
						return nil, err
					}
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, JobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.Secret != nil:
					if err := validateObjectRefName("secret.secretName", vol.Secret.SecretName); err != nil {
						return nil, err
					}
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, JobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.Projected != nil, vol.DownwardAPI != nil:
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, JobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.HostPath != nil:
					line, err := hostPathVolumeDirective(vol, vm.MountPath, subPath, readOnly, vm.BindMountOptions)
					if err != nil {
						return nil, err
					}
					b.WriteString(line)
				default:
					if err := validateRefName("volume.name", vol.Name); err != nil {
						return nil, err
					}
					volumeName := EmptyDirVolumeName(ns, name, vol.Name)
					if subPath != "" {
						line, err := namedVolumeMountDirective(volumeName, vm.MountPath, subPath, readOnly, "", userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volumeName, subPath: subPath})
						break
					}
					b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", volumeName, vm.MountPath, volumeOptions(readOnly, "", userNS, vm.BindMountOptions)))
				}
			}
		}
	}

	if spec.HostNetwork {
		b.WriteString("Network=host\n")
	} else if PodNetworkIsolated(&spec) {
		b.WriteString("Network=none\n")
	} else if err := writeNetworks(&b, ns, jobNetworkAttachments(job)); err != nil {
		return nil, err
	}

	b.WriteString(fmt.Sprintf("Label=io.kubernetes.job.name=%s\n", job.Name))
	b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.namespace=%s\n", ns))
	b.WriteString(ManagedByLabel + "\n")

	if err := writeDeviceResources(&b, spec.Containers[0].Resources, devices); err != nil {
		return nil, err
	}
	if err := writeUlimits(&b, job.Spec.Template.Annotations); err != nil {
		return nil, err
	}
	if err := ValidateLifecycle(spec.Containers[0], TerminationGracePeriodSeconds(&spec)); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeHealthCheck(&b, spec.Containers[0]); err != nil {
		return nil, err
	}

	b.WriteString("\n[Unit]\n")
	b.WriteString(fmt.Sprintf("Description=Job %s/%s\n", ns, name))
	// Order after q8s-api (see the Container generator) so a reboot doesn't
	// race the --env-file target q8s re-renders before READY. tic-1507.
	b.WriteString("Wants=q8s-api.service\n")
	b.WriteString("After=q8s-api.service\n")
	writeNamedVolumeSubPathDeps(&b, volumeSubPaths)

	// Jobs don't restart; Type=oneshot is handled by the container exiting cleanly.
	b.WriteString("\n[Service]\n")
	if err := writeServiceArgEnvFile(&b, workloadMount.SecretArgs, planFor(workloadMount.SecretArgs, false, spec.Containers[0].Name)); err != nil {
		return nil, err
	}
	b.WriteString("Restart=no\n")
	// Keep the finished unit loaded as "active (exited)" with its exit
	// timestamp. Otherwise systemd unloads a successful unit nobody references
	// right away, often before q8s reads it, and its result is lost (a failed
	// unit stays loaded anyway). The unit goes away when the Job is deleted.
	b.WriteString("RemainAfterExit=yes\n")
	writeHookLines(&b)
	writeLifecycleHookLines(&b, spec.Containers[0], TerminationGracePeriodSeconds(&spec))
	writeServiceStopTimeout(&b, TerminationGracePeriodSeconds(&spec))

	// No [Install] — the job is started on demand, not by a target.

	return withTemplateHashForAliases([]byte(b.String()), job.Spec.Template.Spec.HostAliases, TerminationGracePeriodSeconds(&job.Spec.Template.Spec)), nil
}

// JobUnits renders every quadlet file of a Job. A Job without init containers
// keeps the historic single .container from JobContainer byte for byte. With
// init containers it renders as a Podman pod: a .pod, one .container per init
// container, and the app container under exactly the file, service and
// ContainerName it has today, so the timer, run history and logs keep working.
func JobUnits(name string, job *batchv1.Job, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, workload ...WorkloadMount) (map[string][]byte, error) {
	return JobUnitsWithDevices(name, job, configDir, pvcMap, envFile, nil, workload...)
}

// JobUnitsWithDevices is JobUnits with the configured host device map.
func JobUnitsWithDevices(name string, job *batchv1.Job, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, devices map[string]string, workload ...WorkloadMount) (map[string][]byte, error) {
	spec := job.Spec.Template.Spec
	if !IsPodShape(&spec) {
		content, err := JobContainerWithDevices(name, job, configDir, pvcMap, envFile, devices, workload...)
		if err != nil {
			return nil, err
		}
		return map[string][]byte{
			names.Host(names.KindJobFile, job.Namespace, name): content,
		}, nil
	}
	if err := validateRefName("job name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("job namespace", job.Namespace); err != nil {
		return nil, err
	}
	if len(spec.Containers) == 0 {
		return nil, fmt.Errorf("job has no containers")
	}
	if len(spec.Containers) > 1 {
		return nil, fmt.Errorf("job %s/%s has %d containers: only one app container is supported", job.Namespace, name, len(spec.Containers))
	}
	ns := job.Namespace
	podName := name + "__jobpod"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   ns,
			Labels:      job.Spec.Template.Labels,
			Annotations: job.Spec.Template.Annotations,
		},
		Spec: spec,
	}
	podBase := names.Host(names.KindJobPod, ns, name)
	podFile := names.Host(names.KindJobPodFile, ns, name)
	podService := names.Host(names.KindJobPodUnit, ns, name)
	base := containerRender{
		pod:            pod,
		podName:        podName,
		configDir:      configDir,
		networks:       jobNetworkAttachments(job),
		pvcMap:         pvcMap,
		envFile:        envFile,
		standalone:     false,
		workload:       workloadMountArg(workload),
		devices:        devices,
		identity:       &workloadIdentity{kind: "job", name: job.Name, podBase: podBase},
		description:    fmt.Sprintf("Job %s/%s", ns, name),
		volumeWorkload: JobEnvBaseName(name),
		volumeOwner:    name,
	}
	return renderPodFiles(podName, pod, base, podUnitLayout{
		podFile:         podFile,
		podService:      podService,
		validatePodName: false,
		initContainerName: func(c corev1.Container) string {
			return names.Host(names.KindJobPodContainer, ns, name, c.Name)
		},
		initContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindJobPodContainerFile, ns, name, c.Name)
		},
		initContainerService: func(c corev1.Container) string {
			return names.Host(names.KindJobPodContainerService, ns, name, c.Name)
		},
		appContainerName: func(c corev1.Container) string {
			return cronruns.JobContainerName(ns, name)
		},
		appContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindJobFile, ns, name)
		},
		appContainerService: func(c corev1.Container) string {
			return cronruns.JobUnitName(ns, name)
		},
		adjustInit: func(r *containerRender, _ corev1.Container) {
			r.stopPodOnFailure = podService
			// A Job stop may SIGKILL a sidecar that ignores SIGTERM. Its exit
			// status must not count once the app container has finished.
			r.sidecarSuccessExitStatus = true
			// Not installed: an [Install] on a member would start it at
			// boot, pull in the pod (BindsTo) and, through the pod's Wants=
			// on every member, run the Job again.
			r.noInstall = true
		},
		adjustApp: func(r *containerRender, _ corev1.Container) {
			r.jobApp = true
			r.stopPodUnit = podService
			r.noInstall = true
		},
	})
}

// CronJobUnits is JobUnits for a CronJob's pod template. The timer and the app
// unit keep their names, so CronTimer and the run history do not change.
func CronJobUnits(name string, cj *batchv1.CronJob, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, workload ...WorkloadMount) (map[string][]byte, error) {
	return CronJobUnitsWithDevices(name, cj, configDir, pvcMap, envFile, nil, workload...)
}

// CronJobUnitsWithDevices is CronJobUnits with the configured host device map.
func CronJobUnitsWithDevices(name string, cj *batchv1.CronJob, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, devices map[string]string, workload ...WorkloadMount) (map[string][]byte, error) {
	spec := cj.Spec.JobTemplate.Spec.Template.Spec
	if !IsPodShape(&spec) {
		content, err := CronContainerWithDevices(name, cj, configDir, pvcMap, envFile, devices, workload...)
		if err != nil {
			return nil, err
		}
		return map[string][]byte{
			names.Host(names.KindCronJobFile, cj.Namespace, name): content,
		}, nil
	}
	if err := validateRefName("cronjob name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("cronjob namespace", cj.Namespace); err != nil {
		return nil, err
	}
	if len(spec.Containers) == 0 {
		return nil, fmt.Errorf("cronjob has no containers")
	}
	if len(spec.Containers) > 1 {
		return nil, fmt.Errorf("cronjob %s/%s has %d containers: only one app container is supported", cj.Namespace, name, len(spec.Containers))
	}
	ns := cj.Namespace
	podName := name + "__cronpod"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   ns,
			Labels:      cj.Spec.JobTemplate.Spec.Template.Labels,
			Annotations: cj.Spec.JobTemplate.Spec.Template.Annotations,
		},
		Spec: spec,
	}
	podBase := names.Host(names.KindCronJobPod, ns, name)
	podFile := names.Host(names.KindCronJobPodFile, ns, name)
	podService := names.Host(names.KindCronJobPodUnit, ns, name)
	base := containerRender{
		pod:            pod,
		podName:        podName,
		configDir:      configDir,
		pvcMap:         pvcMap,
		envFile:        envFile,
		standalone:     false,
		workload:       workloadMountArg(workload),
		devices:        devices,
		identity:       &workloadIdentity{kind: "cronjob", name: cj.Name, podBase: podBase},
		description:    fmt.Sprintf("CronJob %s/%s", ns, name),
		volumeWorkload: CronJobEnvBaseName(name),
		volumeOwner:    name,
	}
	return renderPodFiles(podName, pod, base, podUnitLayout{
		podFile:         podFile,
		podService:      podService,
		validatePodName: false,
		initContainerName: func(c corev1.Container) string {
			return names.Host(names.KindCronJobPodContainer, ns, name, c.Name)
		},
		initContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindCronJobPodContainerFile, ns, name, c.Name)
		},
		initContainerService: func(c corev1.Container) string {
			return names.Host(names.KindCronJobPodContainerService, ns, name, c.Name)
		},
		appContainerName: func(c corev1.Container) string {
			return cronruns.ContainerName(ns, name)
		},
		appContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindCronJobFile, ns, name)
		},
		appContainerService: func(c corev1.Container) string {
			return cronruns.UnitName(ns, name)
		},
		adjustInit: func(r *containerRender, _ corev1.Container) {
			r.stopPodOnFailure = podService
			// A Job stop may SIGKILL a sidecar that ignores SIGTERM. Its exit
			// status must not count once the app container has finished.
			r.sidecarSuccessExitStatus = true
			// Not installed: an [Install] on a member would start it at
			// boot, pull in the pod (BindsTo) and, through the pod's Wants=
			// on every member, run the Job again.
			r.noInstall = true
		},
		adjustApp: func(r *containerRender, _ corev1.Container) {
			r.jobApp = true
			r.stopPodUnit = podService
			r.noInstall = true
		},
	})
}

// CronContainer generates the .container quadlet for a CronJob's pod template.
// It is triggered by the paired .timer unit, not installed directly.
func CronContainer(name string, cj *batchv1.CronJob, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, workload ...WorkloadMount) ([]byte, error) {
	return CronContainerWithDevices(name, cj, configDir, pvcMap, envFile, nil, workload...)
}

// CronContainerWithDevices is CronContainer with the configured host device map.
func CronContainerWithDevices(name string, cj *batchv1.CronJob, configDir string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, devices map[string]string, workload ...WorkloadMount) ([]byte, error) {
	spec := cj.Spec.JobTemplate.Spec.Template.Spec
	ns := cj.Namespace
	if err := ValidateEmptyDirModes(&spec); err != nil {
		return nil, err
	}
	userNS := podUsesUserNS(spec)
	workloadMount := workloadMountArg(workload)
	var volumeSubPaths []namedVolumeSubPath

	if err := validateRefName("cronjob name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("cronjob namespace", ns); err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString("[Container]\n")

	if len(spec.Containers) == 0 {
		return nil, fmt.Errorf("cronjob has no containers")
	}
	if err := validateImage(spec.Containers[0].Image); err != nil {
		return nil, err
	}
	writeImageAndPull(&b, spec.Containers[0])
	b.WriteString(fmt.Sprintf("ContainerName=%s\n", cronruns.ContainerName(ns, name)))
	if userNS {
		writeUserNS(&b, cj.Spec.JobTemplate.Spec.Template.Annotations)
	}

	if err := writeCommandAndArgs(&b, spec.Containers[0], planFor(workloadMount.SecretArgs, false, spec.Containers[0].Name)); err != nil {
		return nil, err
	}

	if spec.Containers[0].WorkingDir != "" {
		if err := validatePath("workingDir", spec.Containers[0].WorkingDir); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("WorkingDir=%s\n", spec.Containers[0].WorkingDir))
	}

	if err := writeContainerSecurityIdentity(&b, spec, spec.Containers[0].SecurityContext); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}

	writeResourceLimits(&b, spec.Containers[0].Resources.Limits)
	writePodRunFlags(&b, spec, spec.Containers[0])
	writeContainerStopTimeout(&b, TerminationGracePeriodSeconds(&spec))
	if err := writeCapabilities(&b, spec.Containers[0]); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeSELinuxOptions(&b, spec, spec.Containers[0]); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeContainerSysctls(&b, spec); err != nil {
		return nil, err
	}

	if envFile != "" {
		if err := validatePath("envFile", envFile); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("EnvironmentFile=%s\n", envFile))
	}

	for _, env := range spec.Containers[0].Env {
		if err := validateEnvName(env.Name); err != nil {
			return nil, err
		}
		line, err := envLine(env.Name, env.Value)
		if err != nil {
			return nil, err
		}
		b.WriteString(line)
	}

	if err := writeWorkloadMount(&b, workloadMount, spec.Containers[0], userNS); err != nil {
		return nil, err
	}
	if err := writeUserHostAliases(&b, spec.HostAliases); err != nil {
		return nil, err
	}
	if err := writeHostAliases(&b, workloadMount.HostAliases); err != nil {
		return nil, err
	}

	for _, vol := range spec.Volumes {
		for _, c := range spec.Containers {
			for _, vm := range c.VolumeMounts {
				if vm.Name != vol.Name {
					continue
				}
				if err := validatePath("mountPath", vm.MountPath); err != nil {
					return nil, err
				}
				subPath, err := volumeMountSubPath(vol, vm)
				if err != nil {
					return nil, err
				}
				if writeEmptyDirShm(&b, vol, vm.MountPath) {
					continue
				}
				readOnly := volumeMountReadOnly(vm, vol)
				switch {
				case vol.PersistentVolumeClaim != nil:
					if err := validateRefName("persistentVolumeClaim.claimName", vol.PersistentVolumeClaim.ClaimName); err != nil {
						return nil, err
					}
					if pvc, ok := pvcMap[vol.PersistentVolumeClaim.ClaimName]; ok {
						line, err := pvcVolumeDirective(ns, pvc, vm.MountPath, subPath, readOnly, userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						if mount, ok := pvcNamedVolumeSubPath(pvc, subPath); ok {
							volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, mount)
						}
					} else if subPath != "" {
						volumeName := names.EffectivePVCVolumeName(ns, vol.PersistentVolumeClaim.ClaimName, "", false)
						line, err := namedVolumeMountDirective(volumeName, vm.MountPath, subPath, readOnly, "z", userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volumeName, volumeBase: volumeName, subPath: subPath})
					} else {
						b.WriteString(fmt.Sprintf("Volume=%s.volume:%s%s\n", names.EffectivePVCFileBase(ns, vol.PersistentVolumeClaim.ClaimName, "", false), vm.MountPath, volumeOptions(readOnly, "z", userNS, vm.BindMountOptions)))
					}
				case vol.ConfigMap != nil:
					if err := validateObjectRefName("configMap.name", vol.ConfigMap.Name); err != nil {
						return nil, err
					}
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, CronJobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.Secret != nil:
					if err := validateObjectRefName("secret.secretName", vol.Secret.SecretName); err != nil {
						return nil, err
					}
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, CronJobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.Projected != nil, vol.DownwardAPI != nil:
					if err := validateProjectedVolumeName(&vol, &spec); err != nil {
						return nil, err
					}
					writeVolumeSourceLine(&b, configDir, ns, CronJobEnvBaseName(name), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &spec)
				case vol.HostPath != nil:
					line, err := hostPathVolumeDirective(vol, vm.MountPath, subPath, readOnly, vm.BindMountOptions)
					if err != nil {
						return nil, err
					}
					b.WriteString(line)
				default:
					if err := validateRefName("volume.name", vol.Name); err != nil {
						return nil, err
					}
					volumeName := EmptyDirVolumeName(ns, name, vol.Name)
					if subPath != "" {
						line, err := namedVolumeMountDirective(volumeName, vm.MountPath, subPath, readOnly, "", userNS, vm.BindMountOptions)
						if err != nil {
							return nil, err
						}
						b.WriteString(line)
						volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volumeName, subPath: subPath})
						break
					}
					b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", volumeName, vm.MountPath, volumeOptions(readOnly, "", userNS, vm.BindMountOptions)))
				}
			}
		}
	}

	if spec.HostNetwork {
		b.WriteString("Network=host\n")
	} else if PodNetworkIsolated(&spec) {
		b.WriteString("Network=none\n")
	} else {
		b.WriteString(fmt.Sprintf("Network=q8s-%s.network\n", ns))
	}

	b.WriteString(fmt.Sprintf("Label=io.kubernetes.cronjob.name=%s\n", cj.Name))
	b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.namespace=%s\n", ns))
	b.WriteString(ManagedByLabel + "\n")

	if err := writeDeviceResources(&b, spec.Containers[0].Resources, devices); err != nil {
		return nil, err
	}
	if err := writeUlimits(&b, cj.Spec.JobTemplate.Spec.Template.Annotations); err != nil {
		return nil, err
	}
	if err := ValidateLifecycle(spec.Containers[0], TerminationGracePeriodSeconds(&spec)); err != nil {
		return nil, fmt.Errorf("container %q: %w", spec.Containers[0].Name, err)
	}
	if err := writeHealthCheck(&b, spec.Containers[0]); err != nil {
		return nil, err
	}

	b.WriteString("\n[Unit]\n")
	b.WriteString(fmt.Sprintf("Description=CronJob %s/%s\n", ns, name))
	// Order after q8s-api (see the Container generator) so a reboot doesn't
	// race the --env-file target q8s re-renders before READY. tic-1507.
	b.WriteString("Wants=q8s-api.service\n")
	b.WriteString("After=q8s-api.service\n")
	writeNamedVolumeSubPathDeps(&b, volumeSubPaths)

	b.WriteString("\n[Service]\n")
	if err := writeServiceArgEnvFile(&b, workloadMount.SecretArgs, planFor(workloadMount.SecretArgs, false, spec.Containers[0].Name)); err != nil {
		return nil, err
	}
	b.WriteString("Restart=no\n")
	writeHookLines(&b)
	writeLifecycleHookLines(&b, spec.Containers[0], TerminationGracePeriodSeconds(&spec))
	writeServiceStopTimeout(&b, TerminationGracePeriodSeconds(&spec))

	// No [Install] — activated by the timer.

	return withTemplateHashForAliases([]byte(b.String()), cj.Spec.JobTemplate.Spec.Template.Spec.HostAliases, TerminationGracePeriodSeconds(&cj.Spec.JobTemplate.Spec.Template.Spec)), nil
}

// CronTimer generates the .timer quadlet for a CronJob.
// The timer unit name must match the container unit name so systemd links them.
func CronTimer(name string, cj *batchv1.CronJob) ([]byte, error) {
	if err := validateCronSchedule(cj.Spec.Schedule); err != nil {
		return nil, err
	}

	// Validate again here: CronTimer also renders objects loaded from disk,
	// which never went through the API. An invalid zone is dropped rather
	// than written into the unit file, so the timer falls back to the host
	// zone. An empty zone means unset, like a nil pointer.
	timeZone := ""
	if cj.Spec.TimeZone != nil {
		if err := ValidateCronTimeZone(*cj.Spec.TimeZone); err == nil {
			timeZone = *cj.Spec.TimeZone
		}
	}

	var b strings.Builder

	b.WriteString("# app.kubernetes.io/managed-by=q8s\n")
	b.WriteString("[Unit]\n")
	b.WriteString(fmt.Sprintf("Description=Timer for CronJob %s/%s\n", cj.Namespace, name))

	zoneSuffix := ""
	if timeZone != "" {
		zoneSuffix = " " + timeZone
	}

	b.WriteString("\n[Timer]\n")
	for _, cal := range cronToCalendars(cj.Spec.Schedule) {
		b.WriteString(fmt.Sprintf("OnCalendar=%s%s\n", cal, zoneSuffix))
	}
	b.WriteString("Persistent=true\n")

	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=timers.target\n")

	return []byte(b.String()), nil
}

// cronToCalendars converts a 5-field cron expression into one or two systemd
// calendar expressions for OnCalendar=.
//
// The mapping is not a field-by-field rename; three systemd/cron differences
// matter:
//
//   - Bases: minute/hour are 0-based in both, but systemd months and days
//     start at 1. A blanket */N → 0/N rewrite (as an earlier version did)
//     produces *-0/2-* for "every other month", which systemd rejects. Time
//     fields keep the step shorthand (0/5); date fields are expanded into
//     explicit comma lists, which every systemd version parses.
//   - Day-of-week numbering: cron uses 0=Sunday…6=Saturday (7 also Sunday);
//     systemd uses 1=Monday…7=Sunday. Values are remapped, and when every
//     day is selected the DOW prefix is omitted.
//   - Combination semantics: cron ORs day-of-month with day-of-week when
//     both are restricted ("0 0 1 * 1" = the 1st of the month *or* every
//     Monday), while a single OnCalendar ANDs them. Two expressions cover
//     it: systemd timers fire on any of their OnCalendar= lines, and a
//     timer with both lines is exactly the union cron computes.
func cronToCalendars(cron string) []string {
	fields := strings.Fields(cron)
	if len(fields) != 5 {
		return []string{cron}
	}
	minute, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]

	// Time fields: keep cron step syntax, rebased to 0 ("0/5" = start at 0,
	// every 5 — the documented systemd shorthand for time components).
	step0 := func(f string) string {
		if f == "*" || f == "*/1" {
			return "*"
		}
		if strings.HasPrefix(f, "*/") {
			return "0/" + f[2:]
		}
		return f
	}
	timeSpec := fmt.Sprintf("%s:%s:00", step0(hour), step0(minute))

	// Date fields: expand to explicit lists (unambiguous on every systemd;
	// no per-field step-base to get wrong).
	list := func(f string, min, max int) string {
		if f == "*" {
			return "*"
		}
		vals, err := expandCronField(f, min, max)
		if err != nil {
			return f // unreachable: validateCronSchedule rejects it first
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = strconv.Itoa(v)
		}
		return strings.Join(parts, ",")
	}
	dateSpec := fmt.Sprintf("*-%s-%s", list(month, 1, 12), list(dom, 1, 31))

	// Day-of-week: expand, remap cron Sunday (0) to systemd 7, drop the
	// prefix when all seven days are selected.
	dowSpec := ""
	if days, err := expandCronField(dow, 0, 7); err == nil {
		set := make(map[int]bool, len(days))
		for _, d := range days {
			if d == 0 {
				d = 7
			}
			set[d] = true
		}
		if len(set) < 7 {
			parts := make([]string, 0, len(set))
			for d := 1; d <= 7; d++ {
				if set[d] {
					parts = append(parts, strconv.Itoa(d))
				}
			}
			dowSpec = strings.Join(parts, ",")
		}
	}

	switch {
	case dowSpec == "":
		// No (or every) day-of-week: date alone.
		return []string{dateSpec + " " + timeSpec}
	case dom != "*" && dow != "*":
		// Cron ORs the two restricted day fields; two OnCalendar lines
		// produce the same union in systemd.
		return []string{
			dowSpec + " *-*-* " + timeSpec,
			dateSpec + " " + timeSpec,
		}
	default:
		return []string{dowSpec + " " + dateSpec + " " + timeSpec}
	}
}

// Storage class constants recognised by q8s.
const (
	// StorageClassStandard creates a podman named volume with shared
	// SELinux relabelling (:z). This is the default when no storageClassName
	// is set. As in Kubernetes, several pods on the node may mount the same
	// claim; a private label (:Z) would let each new pod relabel the volume
	// to its own MCS pair and lock the others out.
	StorageClassStandard = "standard"

	// StorageClassShared is kept for existing claims; it renders the same
	// shared relabelling (:z) as StorageClassStandard.
	StorageClassShared = "standard-shared"

	// StorageClassHostPath bind-mounts a host directory into the container.
	// The host path is read from the annotation AnnotationHostPath on the PVC.
	StorageClassHostPath = "hostpath"

	// AnnotationHostPath is the PVC annotation key that supplies the host
	// directory for the "hostpath" storage class.
	AnnotationHostPath = "q8s.io/host-path"

	// AnnotationSELinuxLabel selects how a hostpath PVC is relabelled:
	// "private" (the default, :Z) or "shared" (:z). A hostpath directory
	// is potentially used by other containers or services on the host, so
	// making :Z the default would relabel it for one pod and lock every
	// other user out.
	AnnotationSELinuxLabel = "q8s.io/selinux-label"

	// AnnotationUlimits carries a comma separated list of podman Ulimit=
	// items on a pod or pod template, for example
	// "memlock=-1:-1,nofile=65536".
	AnnotationUlimits = "q8s.io/ulimits"

	// AnnotationUserNSSize overrides the number of ids podman allocates for
	// the pod's user namespace (UserNS=auto:size=N). A pod or pod template
	// carries it; the value must be a decimal integer between UserNSSizeMin
	// and UserNSSizeMax.
	AnnotationUserNSSize = "q8s.io/userns-size"
)

// pvcStorageClass returns the effective storage class for a PVC, defaulting
// to "standard" when the field is nil or empty.
func pvcStorageClass(pvc *corev1.PersistentVolumeClaim) string {
	if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
		return *pvc.Spec.StorageClassName
	}
	return StorageClassStandard
}

// PVCVolumeName is the Podman named volume a new PVC gets without a UID. It
// remains for the pre-UID plain form; new claims use
// PVCVolumeNameWithUID. A claim created before the new format keeps
// spec.volumeName; renderers must use effectivePVCVolumeName for an existing
// object instead of this helper.
func PVCVolumeName(ns, name string) string {
	return names.Host(names.KindPVCVolume, ns, name)
}

// PVCVolumeNameWithUID is the Podman named volume a new PVC gets. The claim
// UID prefix keeps a recreated claim with the same name from reusing a
// retained volume.
func PVCVolumeNameWithUID(ns, name, uid string) string {
	return names.PVCVolumeNameWithUID(ns, name, uid)
}

// LegacyPVCVolumeName is the pre-upgrade Podman volume name of a claim. It is
// only needed by the delete and migration paths, which must find old volumes
// and files as well as new ones.
func LegacyPVCVolumeName(ns, name string) string {
	return names.LegacyHost(names.KindPVCVolume, ns, name)
}

// effectivePVCVolumeName returns the Podman volume name a stored claim must
// keep. spec.volumeName is the authority: a legacy claim keeps <ns>-<claim>
// forever, and a new claim keeps the name it was created with. An unbound
// claim without a value is new; startup repair is what adopts an on-disk
// legacy .volume file for an old claim.
func effectivePVCVolumeName(pvc *corev1.PersistentVolumeClaim) string {
	return names.EffectivePVCVolumeNameWithUID(pvc.Namespace, pvc.Name, string(pvc.UID), pvc.Spec.VolumeName, false)
}

// EffectivePVCVolumeName returns the Podman volume name of a stored claim,
// matching the renderer's Volume= source. The pre-start hook uses it to find
// the volume directory that receives fsGroup ownership.
func EffectivePVCVolumeName(pvc *corev1.PersistentVolumeClaim) string {
	return effectivePVCVolumeName(pvc)
}

// effectivePVCFileBase is the basename of the claim's .volume file. It matches
// the effective Podman volume name, so VolumeName= and the filename cannot
// disagree.
func effectivePVCFileBase(pvc *corev1.PersistentVolumeClaim) string {
	return names.EffectivePVCFileBaseWithUID(pvc.Namespace, pvc.Name, string(pvc.UID), pvc.Spec.VolumeName, false)
}

// PVCVolumeFileBase is effectivePVCFileBase for callers outside this package:
// the delete path, doctor and uninstall all have to name the file a claim
// actually uses.
func PVCVolumeFileBase(pvc *corev1.PersistentVolumeClaim) string {
	return effectivePVCFileBase(pvc)
}

// LegacyPVCFileBase is the pre-upgrade .volume file basename of a claim.
func LegacyPVCFileBase(ns, name string) string {
	return names.LegacyHost(names.KindPVCFile, ns, name)
}

// EmptyDirVolumeName is the Podman named volume backing an emptyDir (or any
// other non-PVC volume source q8s cannot render as a bind mount). The
// underscore separator cannot appear in a Kubernetes namespace, owner or
// volume name, so this name can never equal another namespace's emptyDir or
// a PVC volume (PVCVolumeName joins with '_'). owner is the pod name for a
// bare pod, the Deployment, Job or CronJob name for a pod template, and
// DeploymentReplicaVolumeOwner(deployment, index) for one Deployment replica.
func EmptyDirVolumeName(ns, owner, name string) string {
	return names.Host(names.KindEmptyDirVolume, ns, owner, name)
}

// DeploymentReplicaVolumeOwner is the owner component of a Deployment
// replica's emptyDir volume name. Replicas must not share an emptyDir, so
// replica i uses "<deployment>_<i>" and every replica gets its own volume.
// The underscore cannot appear in a Kubernetes name, so this can never
// collide with a bare pod or workload owner component.
func DeploymentReplicaVolumeOwner(deployment string, index int32) string {
	return names.Host(names.KindDeploymentVolumeOwner, "", deployment, strconv.Itoa(int(index)))
}

// DeploymentReplica returns the Deployment name and replica index of a stored
// Deployment instance pod. materializeDeploymentInstance names instance i
// "<deployment>-<i>" and sets the Deployment OwnerReference, so the index is
// the validated decimal suffix after that prefix. A pod whose name does not
// have this shape reports false rather than guessing an index.
func DeploymentReplica(pod *corev1.Pod) (string, int32, bool) {
	for _, or := range pod.OwnerReferences {
		if or.Kind != "Deployment" || or.Name == "" {
			continue
		}
		if index, ok := deploymentReplicaIndex(pod.Name, or.Name); ok {
			return or.Name, index, true
		}
	}
	return "", 0, false
}

// deploymentReplicaIndex parses the instance index from a pod name of the
// form "<deployment>-<index>". Only a canonical non-negative decimal suffix
// is accepted, so an unrelated pod named "<deployment>-canary" or a moved
// index like "<deployment>-00" keeps the old per-workload owner instead of
// silently landing in another replica's volume name space.
func deploymentReplicaIndex(podName, deployment string) (int32, bool) {
	prefix := deployment + "-"
	if !strings.HasPrefix(podName, prefix) {
		return 0, false
	}
	suffix := podName[len(prefix):]
	if suffix == "" || (len(suffix) > 1 && suffix[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(suffix, 10, 32)
	if err != nil || n < 0 {
		return 0, false
	}
	return int32(n), true
}

// EmptyDirVolumeNames returns the Podman volume names of a pod's emptyDir
// sources (and any other non-PVC, non-ConfigMap, non-Secret source the
// generator renders as a named volume). Delete uses it to remove exactly the
// volumes of the owner that is going away, and `q8s doctor` uses it to build
// the set of volumes still in use. The names are sorted and unique.
func EmptyDirVolumeNames(pod *corev1.Pod) []string {
	return EmptyDirVolumeNamesForSpec(pod.Namespace, emptyDirVolumeOwner(pod), &pod.Spec)
}

// EmptyDirVolumeNamesForSpec is EmptyDirVolumeNames for a stored pod
// template, with owner being the Deployment, Job or CronJob name.
func EmptyDirVolumeNamesForSpec(ns, owner string, spec *corev1.PodSpec) []string {
	bases := EmptyDirVolumeBases(spec)
	names := make([]string, 0, len(bases))
	for _, base := range bases {
		names = append(names, EmptyDirVolumeName(ns, owner, base))
	}
	return names
}

// EmptyDirVolumeNamesForDeploymentReplica is EmptyDirVolumeNamesForSpec for
// one replica index of a Deployment template.
func EmptyDirVolumeNamesForDeploymentReplica(ns, deployment string, index int32, spec *corev1.PodSpec) []string {
	return EmptyDirVolumeNamesForSpec(ns, DeploymentReplicaVolumeOwner(deployment, index), spec)
}

// EmptyDirVolumeBases returns the plain volume names (metadata.name, not the
// Podman volume name) of the pod spec's emptyDir-backed sources. A hostPath
// volume is a host bind mount, not a Podman volume, so it is not included. It
// is the set q8s used as Podman volume names before v0.11.1, so `q8s doctor`
// can recognise those legacy volumes. The names are sorted and unique.
func EmptyDirVolumeBases(spec *corev1.PodSpec) []string {
	seen := make(map[string]bool)
	names := make([]string, 0, len(spec.Volumes))
	for _, vol := range spec.Volumes {
		if vol.PersistentVolumeClaim != nil || vol.ConfigMap != nil || vol.Secret != nil || vol.HostPath != nil {
			continue
		}
		if seen[vol.Name] {
			continue
		}
		seen[vol.Name] = true
		names = append(names, vol.Name)
	}
	sort.Strings(names)
	return names
}

// emptyDirVolumeOwner returns the owner component of the emptyDir volume
// name: a Deployment replica gets "<deployment>_<index>", a Job or CronJob
// keeps its workload name (runs share their volume), and a bare pod uses its
// own name.
// EmptyDirVolumeOwner returns the owner component of a pod's emptyDir volume
// names, matching the renderer. The pre-start hook uses it to resolve the
// volume it must apply fsGroup to.
func EmptyDirVolumeOwner(pod *corev1.Pod) string { return emptyDirVolumeOwner(pod) }

func emptyDirVolumeOwner(pod *corev1.Pod) string {
	for _, or := range pod.OwnerReferences {
		switch or.Kind {
		case "Deployment":
			if or.Name == "" {
				continue
			}
			if index, ok := deploymentReplicaIndex(pod.Name, or.Name); ok {
				return DeploymentReplicaVolumeOwner(or.Name, index)
			}
			return or.Name
		case "Job", "CronJob":
			if or.Name != "" {
				return or.Name
			}
		}
	}
	return pod.Name
}

// Volume generates a .volume quadlet file content.
// For hostpath PVCs no .volume file is needed — the caller should skip
// writing when nil bytes are returned with no error.
func Volume(pvc *corev1.PersistentVolumeClaim) ([]byte, error) {
	if pvcStorageClass(pvc) == StorageClassHostPath {
		return nil, nil
	}

	var b strings.Builder

	// Since podman 6 the generated volume service has RemainAfterExit=no, so
	// it runs again for every start of a unit that requires it: once for the
	// app container's start job and once more for each init container's
	// ExecStartPost. A pod restarted a few times in a row (a restore, a
	// rollout) then hits systemd's default start limit of 5 starts in 10s,
	// the volume start fails with start-limit-hit and the app container's
	// start job fails with result 'dependency'. Nothing retries that job.
	// "podman volume create --ignore" is idempotent, so the limit protects
	// nothing here.
	b.WriteString("[Unit]\n")
	b.WriteString("StartLimitIntervalSec=0\n\n")
	b.WriteString("[Volume]\n")
	b.WriteString(fmt.Sprintf("VolumeName=%s\n", effectivePVCVolumeName(pvc)))
	b.WriteString(ManagedByLabel + "\n")
	b.WriteString("Label=" + ClaimNamespaceLabel + "=" + pvc.Namespace + "\n")
	b.WriteString("Label=" + ClaimNameLabel + "=" + pvc.Name + "\n")
	b.WriteString("Label=" + ClaimUIDLabel + "=" + string(pvc.UID) + "\n")

	return []byte(b.String()), nil
}

// pvcSELinuxRelabel returns the SELinux relabel suffix for a hostpath PVC.
// A missing annotation keeps the historical private label (:Z); "shared"
// selects :z so a directory can be mounted by several containers without one
// pod taking ownership of the host labels. Anything else is rejected rather
// than interpolated, because this value becomes part of a quadlet line.
func pvcSELinuxRelabel(pvc *corev1.PersistentVolumeClaim) (string, error) {
	mode, ok := pvc.Annotations[AnnotationSELinuxLabel]
	if !ok {
		return "Z", nil
	}
	switch mode {
	case "private":
		return "Z", nil
	case "shared":
		return "z", nil
	default:
		return "", fmt.Errorf("PVC %s/%s has invalid %s annotation %q (must be private or shared)",
			pvc.Namespace, pvc.Name, AnnotationSELinuxLabel, mode)
	}
}

// volumeMountSubPath validates a volumeMount's subPath at render time and
// returns it. The API applies the same rules through ValidateSubPath; this is
// the guard for stored objects that predate the check or bypassed admission.
// It also refuses subPathExpr, which q8s does not implement, and a subPath on
// the memory-backed emptyDir at /dev/shm, where q8s renders ShmSize= instead of
// a volume mount.
func volumeMountSubPath(vol corev1.Volume, vm corev1.VolumeMount) (string, error) {
	if err := ValidateBindMountOptions(fmt.Sprintf("volumeMount %q bindMountOptions", vm.Name), vm.BindMountOptions); err != nil {
		return "", err
	}
	if vm.SubPathExpr != "" {
		return "", fmt.Errorf("volumeMount %q: subPathExpr %q is not supported", vm.Name, vm.SubPathExpr)
	}
	if vm.SubPath == "" {
		return "", nil
	}
	if err := ValidateSubPath(vm.SubPath); err != nil {
		return "", fmt.Errorf("volumeMount %q: subPath %q %v", vm.Name, vm.SubPath, err)
	}
	if isEmptyDirShm(vol, vm.MountPath) {
		return "", fmt.Errorf("volumeMount %q: subPath cannot be used with a memory-backed emptyDir mounted at /dev/shm", vm.Name)
	}
	return vm.SubPath, nil
}

// namedVolumeSubPath records one subPath mount of a named Podman volume in
// a container unit. volumeBase is the basename of the PVC's .volume file, so
// the unit can depend on the volume service quadlet derives from it; it is
// empty for an emptyDir, which has no .volume unit.
type namedVolumeSubPath struct {
	volumeName string
	volumeBase string
	subPath    string
}

// addNamedVolumeSubPath appends a mount unless the same volume and subPath is
// already present, so a volume mounted twice with the same subPath emits one
// dependency and needs one directory creation.
func addNamedVolumeSubPath(mounts []namedVolumeSubPath, mount namedVolumeSubPath) []namedVolumeSubPath {
	for _, existing := range mounts {
		if existing.volumeName == mount.volumeName && existing.subPath == mount.subPath {
			return mounts
		}
	}
	return append(mounts, mount)
}

// pvcNamedVolumeSubPath reports the named-volume subPath mount a PVC produces
// when it is not a hostpath claim. A hostpath PVC is a bind mount and needs no
// volume service or directory creation, so it reports false.
func pvcNamedVolumeSubPath(pvc *corev1.PersistentVolumeClaim, subPath string) (namedVolumeSubPath, bool) {
	if subPath == "" || pvcStorageClass(pvc) == StorageClassHostPath {
		return namedVolumeSubPath{}, false
	}
	return namedVolumeSubPath{
		volumeName: effectivePVCVolumeName(pvc),
		volumeBase: effectivePVCFileBase(pvc),
		subPath:    subPath,
	}, true
}

// writeNamedVolumeSubPathDeps makes a container unit wait for the quadlet
// volume services its named-volume subPath mounts live in. A Mount= line
// names the volume, not the .volume unit, so unlike Volume=<base>.volume it
// does not give quadlet the chance to add these itself.
func writeNamedVolumeSubPathDeps(b *strings.Builder, mounts []namedVolumeSubPath) {
	bases := make([]string, 0, len(mounts))
	seen := make(map[string]bool, len(mounts))
	for _, mount := range mounts {
		if mount.volumeBase == "" || seen[mount.volumeBase] {
			continue
		}
		seen[mount.volumeBase] = true
		bases = append(bases, mount.volumeBase)
	}
	sort.Strings(bases)
	for _, base := range bases {
		service := base + "-volume.service"
		b.WriteString(fmt.Sprintf("Requires=%s\n", service))
		b.WriteString(fmt.Sprintf("After=%s\n", service))
	}
}

// namedVolumeMountDirective returns the Mount= line for a named Podman volume
// with a subPath. Quadlet's Volume= syntax cannot express a subpath for a named
// volume, but podman 5 (the minimum q8s requires) supports subpath= for
// --mount type=volume, and quadlet passes Mount= through to that flag. The
// source is the exact VolumeName= of the volume, not its .volume file base, so
// the name cannot disagree with what the volume service creates; the caller
// adds the Requires=/After= dependency on that service separately. Options
// are comma separated, matching the --mount syntax, in the same order as the
// Volume= options: read-only, SELinux relabel, idmap.
func namedVolumeMountDirective(volumeName, mountPath, subPath string, readOnly bool, relabel string, userNS bool, bindOptions []string) (string, error) {
	if err := validateNamedVolumeName(volumeName); err != nil {
		return "", err
	}
	if err := ValidateNamedVolumeSubPath(subPath); err != nil {
		return "", fmt.Errorf("subPath %q %v", subPath, err)
	}
	if err := ValidateBindMountOptions("mount bindMountOptions", bindOptions); err != nil {
		return "", err
	}
	opts := ""
	if readOnly {
		opts += ",ro"
	}
	if relabel != "" {
		opts += "," + relabel
	}
	if userNS {
		opts += ",idmap"
	}
	for _, option := range bindOptions {
		opts += "," + option
	}
	return fmt.Sprintf("Mount=type=volume,source=%s,destination=%s,subpath=%s%s\n", volumeName, mountPath, subPath, opts), nil
}

// volumeMountReadOnly reports whether a mount must be read-only. Kubernetes
// forces read-only when either the volume mount or the PVC volume source asks
// for it.
func volumeMountReadOnly(vm corev1.VolumeMount, vol corev1.Volume) bool {
	if vm.ReadOnly {
		return true
	}
	return vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ReadOnly
}

// mountOptions returns the colon-prefixed mount option suffix for a Volume=
// line. readOnly adds the podman ro option; relabel is the SELinux suffix
// (Z or z) or empty when the directive carries no SELinux relabel.
// bindOptions are the validated bindMountOptions of the volumeMount, appended
// after the standard options. The empty result keeps directives that had no
// options byte-identical.
func mountOptions(readOnly bool, relabel string, bindOptions []string) string {
	opts := make([]string, 0, 2+len(bindOptions))
	if readOnly {
		opts = append(opts, "ro")
	}
	if relabel != "" {
		opts = append(opts, relabel)
	}
	opts = append(opts, bindOptions...)
	if len(opts) == 0 {
		return ""
	}
	return ":" + strings.Join(opts, ",")
}

// volumeOptions is mountOptions plus idmap when the unit runs in its own
// user namespace. The namespace shifts the container's uids on the host, so
// without an idmapped mount existing data (owned by host uid 0 or 2000) would
// show up as unmapped and unreadable. idmap keeps the host owners visible as
// the same numbers and avoids a chown of every volume. bindOptions follow the
// idmap option.
func volumeOptions(readOnly bool, relabel string, userNS bool, bindOptions []string) string {
	opts := make([]string, 0, 3+len(bindOptions))
	if readOnly {
		opts = append(opts, "ro")
	}
	if relabel != "" {
		opts = append(opts, relabel)
	}
	if userNS {
		opts = append(opts, "idmap")
	}
	opts = append(opts, bindOptions...)
	if len(opts) == 0 {
		return ""
	}
	return ":" + strings.Join(opts, ",")
}

// hostPathVolumeDirective returns the Volume= value for a hostPath volume
// mount. It is a plain host bind mount and never carries an SELinux relabel
// option: relabelling / or a system directory would break host services. A
// hostPath volume is host access, so the pod keeps the host user namespace and
// the mount never needs idmap either. The hostPath type is intent only and is
// not part of the line. A subPath is appended to the host path, so the line
// still names one host source and keeps exactly the same options.
func hostPathVolumeDirective(vol corev1.Volume, mountPath, subPath string, readOnly bool, bindOptions []string) (string, error) {
	if vol.HostPath == nil {
		return "", fmt.Errorf("volume %q has no hostPath source", vol.Name)
	}
	if err := ValidateHostPath(vol.HostPath.Path); err != nil {
		return "", err
	}
	if err := ValidateBindMountOptions("mount bindMountOptions", bindOptions); err != nil {
		return "", err
	}
	source := volumeSourcePath(vol.HostPath.Path, subPath)
	if subPath != "" {
		if err := ValidateHostPath(source); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Volume=%s:%s%s\n", source, mountPath, mountOptions(readOnly, "", bindOptions)), nil
}

// pvcVolumeDirective returns the Volume= value for a PVC-backed volume mount.
// It inspects the PVC's storageClassName and annotations to decide between a
// named-volume reference (always :z) and a hostpath bind mount, and adds
// the ro option when readOnly is set. A subPath on the hostpath class is
// appended to the annotated host directory; a subPath on a named volume uses
// Mount=, because Podman's Volume= syntax has no subpath option.
func pvcVolumeDirective(ns string, pvc *corev1.PersistentVolumeClaim, mountPath, subPath string, readOnly, userNS bool, bindOptions []string) (string, error) {
	if err := ValidateBindMountOptions("mount bindMountOptions", bindOptions); err != nil {
		return "", err
	}
	class := pvcStorageClass(pvc)
	switch class {
	case StorageClassStandard:
		if subPath != "" {
			return namedVolumeMountDirective(effectivePVCVolumeName(pvc), mountPath, subPath, readOnly, "z", userNS, bindOptions)
		}
		return fmt.Sprintf("Volume=%s.volume:%s%s\n", effectivePVCFileBase(pvc), mountPath, volumeOptions(readOnly, "z", userNS, bindOptions)), nil
	case StorageClassShared:
		if subPath != "" {
			return namedVolumeMountDirective(effectivePVCVolumeName(pvc), mountPath, subPath, readOnly, "z", userNS, bindOptions)
		}
		return fmt.Sprintf("Volume=%s.volume:%s%s\n", effectivePVCFileBase(pvc), mountPath, volumeOptions(readOnly, "z", userNS, bindOptions)), nil
	case StorageClassHostPath:
		hostPath, ok := pvc.Annotations[AnnotationHostPath]
		if !ok || hostPath == "" {
			return "", fmt.Errorf("PVC %s/%s uses storageClass %q but is missing annotation %s",
				ns, pvc.Name, StorageClassHostPath, AnnotationHostPath)
		}
		if err := validatePath("host-path annotation", hostPath); err != nil {
			return "", err
		}
		source := volumeSourcePath(hostPath, subPath)
		if subPath != "" {
			if err := ValidateHostPath(source); err != nil {
				return "", err
			}
		}
		relabel, err := pvcSELinuxRelabel(pvc)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Volume=%s:%s%s\n", source, mountPath, volumeOptions(readOnly, relabel, userNS, bindOptions)), nil
	default:
		// Unknown class - fall back to named volume without SELinux option
		// for forward compatibility.
		if subPath != "" {
			return namedVolumeMountDirective(effectivePVCVolumeName(pvc), mountPath, subPath, readOnly, "", userNS, bindOptions)
		}
		return fmt.Sprintf("Volume=%s.volume:%s%s\n", effectivePVCFileBase(pvc), mountPath, volumeOptions(readOnly, "", userNS, bindOptions)), nil
	}
}

// RootlessDNSForward is the address pasta forwards DNS to the host resolver
// on. It is podman's default pasta --dns-forward address. A rootless
// namespace network uses it as its DNS server because aardvark-dns runs
// outside podman's rootless-netns mount namespace: a host resolver on
// 127.0.0.1 or 127.0.0.53 would otherwise be the network namespace's own
// loopback and every external lookup would time out.
const RootlessDNSForward = "169.254.1.1"

// Network generates a .network quadlet file content.
// The Podman network is named "q8s-{name}" to avoid conflicts with reserved names like "default".
func Network(name string) ([]byte, error) {
	return NetworkWithDNS(name, nil)
}

// NetworkWithDNS renders a .network quadlet with the given DNS servers on the
// generated network. An empty list writes nothing beyond what Network has
// always written. Every server must be an IP literal: a hostname or a line
// break would either not reach netavark or open a second quadlet key.
func NetworkWithDNS(name string, dns []string) ([]byte, error) {
	for _, server := range dns {
		if net.ParseIP(server) == nil {
			return nil, fmt.Errorf("network %s: DNS server %q is not an IP address", name, server)
		}
	}

	var b strings.Builder

	b.WriteString("[Network]\n")
	b.WriteString(fmt.Sprintf("NetworkName=%s\n", names.Host(names.KindNetwork, name, "")))
	b.WriteString(ManagedByLabel + "\n")
	for _, server := range dns {
		b.WriteString(fmt.Sprintf("DNS=%s\n", server))
	}

	return []byte(b.String()), nil
}

// writeCommandAndArgs renders the Kubernetes command/args pair as the
// quadlet keys that model it. command replaces the image ENTRYPOINT, so it is
// written as Entrypoint= in quadlet's JSON array form (which keeps spaces and
// quotes inside one argument), and args replaces the image CMD, so it is
// written as Exec=. When only args are set the image ENTRYPOINT stays and the
// output is byte-identical to what q8s rendered before command was honored
// separately. Containers that set neither keep emitting nothing, as before.
//
// command and args are passed to the container verbatim, newlines included: a
// multi-line sh -c script is a normal manifest. Only NUL is rejected, because
// no argv string can carry it.
func writeCommandAndArgs(b *strings.Builder, c corev1.Container, plan *ContainerArgPlan) error {
	command := c.Command
	args := c.Args
	if plan != nil && plan.UsesSecret {
		if plan.SplitCommand {
			return writePlannedCommandAndArgs(b, plan)
		}
		// The command itself has no Secret-derived reference; keep the normal
		// JSON Entrypoint form for it and only render args from the plan.
		if len(command) > 0 {
			envValues := make(map[string]string, len(c.Env))
			for _, ev := range c.Env {
				envValues[ev.Name] = ev.Value
			}
			mapping := MappingForEnv(envValues)
			expanded := make([]string, len(command))
			for i, part := range command {
				expanded[i] = Expand(part, mapping)
			}
			for _, part := range expanded {
				if err := noNULBytes("command", part); err != nil {
					return err
				}
			}
			entrypoint, err := jsonArgv("command", expanded)
			if err != nil {
				return err
			}
			b.WriteString(fmt.Sprintf("Entrypoint=%s\n", escapeUnitSpecifiers(entrypoint)))
		}
		return writePlannedExec(b, plan.Exec)
	}
	if len(command) > 0 || len(args) > 0 {
		envValues := make(map[string]string, len(c.Env))
		for _, ev := range c.Env {
			envValues[ev.Name] = ev.Value
		}
		mapping := MappingForEnv(envValues)
		if len(command) > 0 {
			expanded := make([]string, len(command))
			for i, part := range command {
				expanded[i] = Expand(part, mapping)
			}
			command = expanded
		}
		if len(args) > 0 {
			expanded := make([]string, len(args))
			for i, part := range args {
				expanded[i] = Expand(part, mapping)
			}
			args = expanded
		}
	}
	for _, part := range command {
		if err := noNULBytes("command", part); err != nil {
			return err
		}
	}
	for _, part := range args {
		if err := noNULBytes("args", part); err != nil {
			return err
		}
	}

	if len(command) > 0 {
		entrypoint, err := jsonArgv("command", command)
		if err != nil {
			return err
		}
		b.WriteString(fmt.Sprintf("Entrypoint=%s\n", escapeUnitSpecifiers(entrypoint)))
		if len(args) > 0 {
			b.WriteString(fmt.Sprintf("Exec=%s\n", shellJoin(args)))
			return nil
		}
		// Kubernetes runs command alone here, without the image CMD. podman
		// clears the image CMD when the entrypoint is overridden (checked:
		// --entrypoint '["echo","x"]' on alpine prints only x), so no Exec=
		// line is needed.
		return nil
	}

	if len(args) > 0 {
		b.WriteString(fmt.Sprintf("Exec=%s\n", shellJoin(args)))
	}
	return nil
}

// writePlannedCommandAndArgs renders the split Entrypoint=/Exec= form used
// when command or args reference a Secret-derived variable. The values stay in
// the 0600 .args.env file referenced from [Service]; Exec= only carries
// systemd ${Q8S_ARG_n} references for them.
func writePlannedCommandAndArgs(b *strings.Builder, plan *ContainerArgPlan) error {
	if plan.HasEntrypoint {
		if !plainEntrypointAllowed(plan.Entrypoint) {
			return fmt.Errorf("command[0]: Unsupported value: the executable cannot be represented as a plain Entrypoint when the command references a Secret-derived variable on q8s")
		}
		b.WriteString(fmt.Sprintf("Entrypoint=%s\n", escapeUnitSpecifiers(plan.Entrypoint)))
	}
	return writePlannedExec(b, plan.Exec)
}

func writePlannedExec(b *strings.Builder, exec []ArgWord) error {
	if len(exec) == 0 {
		return nil
	}
	words := make([]string, len(exec))
	for i, word := range exec {
		rendered, err := renderArgWord(word)
		if err != nil {
			return err
		}
		words[i] = rendered
	}
	b.WriteString("Exec=" + strings.Join(words, " ") + "\n")
	return nil
}

// renderArgWord renders one Exec= word made of literal text and synthetic
// variable references. Literal text keeps the normal shellJoin quoting and
// systemd escaping, while a ${Q8S_ARG_n} reference stays unescaped so systemd
// expands it (inside double quotes too) to the exact value from .args.env.
func renderArgWord(word ArgWord) (string, error) {
	needsQuoting := false
	for _, part := range word.Parts {
		if part.Var != "" {
			continue
		}
		if err := noNULBytes("args", part.Text); err != nil {
			return "", err
		}
		if execPartNeedsQuoting(part.Text) {
			needsQuoting = true
		}
	}
	var out strings.Builder
	if needsQuoting {
		out.WriteByte('"')
	}
	for _, part := range word.Parts {
		if part.Var != "" {
			out.WriteString("${")
			out.WriteString(part.Var)
			out.WriteByte('}')
			continue
		}
		if needsQuoting {
			out.WriteString(escapeQuotedWord(part.Text, true))
		} else {
			out.WriteString(part.Text)
		}
	}
	if needsQuoting {
		out.WriteByte('"')
	}
	return out.String(), nil
}

// jsonArgv encodes args as a JSON array without HTML escaping, which keeps
// "&&" and friends readable in the generated unit. The result is still valid
// JSON that quadlet or podman decodes back into the exact argv. encoding/json
// escapes control characters, backslashes and quotes, so the encoded value
// stays on one unit line: a newline in an argument survives as the two-byte
// JSON escape \n. NUL is the one byte callers reject beforehand, since no
// argv string can carry it.
func jsonArgv(kind string, args []string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		return "", fmt.Errorf("cannot encode %s: %w", kind, err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// escapeUnitSpecifiers doubles the characters systemd would otherwise expand
// in the ExecStart quadlet generates from the JSON Entrypoint= value: '$'
// starts a variable reference and '%' a specifier. Doubling makes systemd
// leave them as one literal character. Exec= goes through shellJoin, which
// does the same for the quoted words it writes, and healthCmdLine does it for
// the JSON health commands.
func escapeUnitSpecifiers(value string) string {
	value = strings.ReplaceAll(value, "$", "$$")
	return strings.ReplaceAll(value, "%", "%%")
}

// shellJoin joins command parts for use in Exec= directives.
//
// Each part is one ExecStart word. A part with nothing systemd interprets is
// written as-is, byte-identically to what q8s emitted before, so existing
// units keep their template hash. A part containing whitespace, a control
// character, a quote, a backslash, '$', '%', a backtick or '!' is written as
// one double-quoted word. quadlet C-unescapes such a word and re-escapes it
// for ExecStart, so escapeQuotedWord writes the C escapes and doubles '$' and
// '%'; systemd then sees the original bytes as one argument.
func shellJoin(parts []string) string {
	var out strings.Builder
	for i, p := range parts {
		if i > 0 {
			out.WriteByte(' ')
		}
		if !execPartNeedsQuoting(p) {
			out.WriteString(p)
			continue
		}
		out.WriteByte('"')
		out.WriteString(escapeQuotedWord(p, true))
		out.WriteByte('"')
	}
	return out.String()
}

// execPartNeedsQuoting reports whether one Exec= part has to be written as a
// double-quoted word. Whitespace would split it into several arguments, a
// control character would end the unit line, and the remaining characters are
// the ones systemd (or quadlet's Exec= parser) treats specially.
func execPartNeedsQuoting(part string) bool {
	return strings.IndexFunc(part, func(r rune) bool {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
		return strings.ContainsRune("\"'\\$%`!", r)
	}) >= 0
}

// escapeQuotedWord escapes value for one double-quoted unit-file word. Quadlet
// reads a double-quoted Exec= word or Environment= value with C unescaping,
// then re-escapes it for ExecStart, so this is what keeps the value on one
// unit line and unchanged once systemd has parsed it:
//
//   - backslash and double quote are C-escaped (\\ and \");
//   - newline, carriage return and tab become \n, \r and \t and any other
//     control character becomes \xHH;
//   - with escapeSpecifiers, '$' and '%' are doubled so systemd expands
//     neither a variable nor a specifier (they collapse back to one character).
func escapeQuotedWord(value string, escapeSpecifiers bool) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case escapeSpecifiers && (r == '$' || r == '%'):
			b.WriteRune(r)
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			switch r {
			case '\n':
				b.WriteString(`\n`)
			case '\t':
				b.WriteString(`\t`)
			case '\r':
				b.WriteString(`\r`)
			default:
				fmt.Fprintf(&b, `\x%02x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
