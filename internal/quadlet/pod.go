package quadlet

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"q8s/internal/names"
)

// NetworkAttachment is one namespace network a pod joins; IP may be empty.
type NetworkAttachment struct {
	Namespace string
	IP        string
}

// AnnotationPodIP is the server-owned fixed address of a Job's run pod on the
// Job's namespace network. Jobs are rendered directly from their object, not
// from a stored Pod, so the address lives on the Job metadata. It is released
// with the Job. CronJob runs do not use it: a run's pod name is only known
// when the timer fires, so those runs keep a dynamic podman address.
const AnnotationPodIP = "q8s.io/pod-ip"

// jobNetworkAttachments is the namespace-network list of a Job's run pod. It
// is empty when the Job has no allocated address yet, which keeps the historic
// plain Network= line.
func jobNetworkAttachments(job *batchv1.Job) []NetworkAttachment {
	if job == nil {
		return nil
	}
	ip := job.Annotations[AnnotationPodIP]
	if ip == "" {
		return nil
	}
	return []NetworkAttachment{{Namespace: job.Namespace, IP: ip}}
}

// LastUsableIPv4 returns the highest host address of an IPv4 CIDR: the
// broadcast address minus one. Part B pins Traefik to this address on each
// namespace network so its IP is stable across restarts.
func LastUsableIPv4(cidr string) (string, error) {
	ip, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", fmt.Errorf("%q is not a valid CIDR: %w", cidr, err)
	}
	v4 := ip.To4()
	if v4 == nil {
		return "", fmt.Errorf("%q is not an IPv4 CIDR", cidr)
	}
	ones, bits := network.Mask.Size()
	if bits != 32 || ones > 30 {
		return "", fmt.Errorf("%q must be an IPv4 CIDR with a prefix of /30 or shorter", cidr)
	}
	base := network.IP.To4()
	last := make(net.IP, net.IPv4len)
	copy(last, base)
	for i := range last {
		last[i] |= ^network.Mask[i]
	}
	// broadcast - 1: skip the broadcast address itself.
	for i := len(last) - 1; i >= 0; i-- {
		if last[i] > 0 {
			last[i]--
			break
		}
		last[i] = 0xff
	}
	return last.String(), nil
}

// IsPodShape reports whether a pod spec renders as a Podman pod: more than
// one app container, or any init container. A pod with init containers always
// needs the .pod shape, even with a single app container, so the init units
// can order before the app container service.
func IsPodShape(spec *corev1.PodSpec) bool {
	if spec == nil {
		return false
	}
	return len(spec.Containers) > 1 || len(spec.InitContainers) > 0
}

// IsNativeSidecar reports whether an init container is a Kubernetes native
// sidecar. It is started in spec order like an init container, but a native
// sidecar keeps running for the pod's lifetime and is restarted when it
// exits.
func IsNativeSidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// PodNetworkIsolated reports whether the pod spec asks for an isolated
// network namespace with only loopback, rendered as podman Network=none.
func PodNetworkIsolated(spec *corev1.PodSpec) bool {
	return spec != nil && spec.PodNetwork != nil && *spec.PodNetwork == corev1.PodNetworkIsolated
}

// AllContainers returns the pod's init containers in spec order followed by
// its app containers.
func AllContainers(spec *corev1.PodSpec) []corev1.Container {
	if spec == nil {
		return nil
	}
	containers := make([]corev1.Container, 0, len(spec.InitContainers)+len(spec.Containers))
	containers = append(containers, spec.InitContainers...)
	return append(containers, spec.Containers...)
}

// containerRender carries everything needed to render one .container unit.
// The same helper serves both shapes: a standalone single-container pod
// (standalone=true, no Pod= reference, network and published ports on the
// container) and a member of a Podman pod (podUnit set, no network or port
// options, which Podman rejects on a container that joins a pod).
type containerRender struct {
	pod            *corev1.Pod
	container      corev1.Container
	containerName  string // ContainerName= value
	podUnit        string // Pod= value; empty for a standalone container
	containerLabel string // io.kubernetes.container.name value; empty when unset
	podName        string // name argument of Container/PodUnits, used for DNS aliases
	configDir      string
	serviceAliases []string
	networks       []NetworkAttachment
	pvcMap         map[string]*corev1.PersistentVolumeClaim
	envFile        string
	argPlan        *ContainerArgPlan
	argsEnvFile    string
	standalone     bool
	workload       WorkloadMount
	// devices is the server's configured host device map. It is passed in by
	// the caller; this package never reads the q8s configuration itself.
	devices map[string]string
	// oneshot marks a plain init container: the unit runs to completion and
	// the next init or app container starts from its active(RemainAfterExit)
	// state. nativeSidecar marks an init container with restartPolicy Always:
	// it renders like an app container and keeps running.
	oneshot       bool
	nativeSidecar bool
	// requires is the last plain init container service before this unit;
	// it must have completed before this unit starts. wants lists the native
	// sidecar services before this unit: they must have started, but their
	// restarts must not restart this unit, so they are Wants=, not Requires=.
	// startAfter lists the services a plain init container starts once it
	// has completed (see writeInitOrdering).
	requires   string
	wants      []string
	startAfter []string
	// identity selects the workload labels when this is a Job or CronJob pod
	// member instead of a Pod member. description overrides the [Unit]
	// Description line and volumeWorkload overrides the projected-volume
	// workload base (Job and CronJob env files have their own generated base).
	identity       *workloadIdentity
	description    string
	volumeWorkload string
	volumeOwner    string
	// jobApp marks the app container of a Job or CronJob pod: it runs once,
	// Restart=no, is not installed by default, and stopping it stops the whole
	// pod so the native sidecars go away and the next run starts init again.
	jobApp bool
	// sidecarSuccessExitStatus treats a native sidecar's kill signals as a
	// successful exit. It is set only for a Job or CronJob pod: Kubernetes
	// ignores a sidecar's exit status once the app containers finished, while
	// in a plain Pod a kill (OOM, for example) still counts as a failure.
	sidecarSuccessExitStatus bool
	stopPodUnit              string
	noInstall                bool
	// stopPodOnFailure, when set, makes a plain init container with
	// restartPolicy Never stop the pod after a failed run. The app unit's
	// ExecStopPost never runs when the app never started.
	stopPodOnFailure string
}

// workloadIdentity selects the workload labels a rendered unit carries. A
// Pod and Deployment use the pod identity labels; a Job or CronJob pod member
// keeps the io.kubernetes.job.name / io.kubernetes.cronjob.name label the
// single-container Job and CronJob units have always had, so a workload
// requesting a credential is still authorized as that Job or CronJob.
type workloadIdentity struct {
	kind string // "job" or "cronjob"
	name string
	// podBase is the host name of the Podman pod. It is a Job or CronJob
	// generated kind, so a long name truncates consistently with the .pod file
	// and the name the delete path removes.
	podBase string
}

// podUnitLayout names the files, services and containers of one Podman pod
// shape. PodUnits uses it for a Pod; JobUnits and CronJobUnits use it for the
// synthetic pod a Job or CronJob with init containers runs as. Keeping the
// loops in renderPodFiles means all three shapes share the same init ordering
// and start logic.
type podUnitLayout struct {
	podFile    string
	podService string
	// validatePodName is true for a real Pod. The synthetic Job/CronJob pod
	// name contains "__", which validateRefName rejects by design.
	validatePodName bool

	initContainerName    func(corev1.Container) string
	initContainerFile    func(corev1.Container) string
	initContainerService func(corev1.Container) string
	appContainerName     func(corev1.Container) string
	appContainerFile     func(corev1.Container) string
	appContainerService  func(corev1.Container) string

	adjustInit func(*containerRender, corev1.Container)
	adjustApp  func(*containerRender, corev1.Container)
}

// PodUnits renders the quadlet files for a Podman pod: one <ns>_<pod>.pod
// holding the pod-level settings and one <ns>_<pod>_<container>.container per
// spec container. A pod with any init container uses this shape too, even with
// a single app container, because the init units must order before the app
// container service. The returned map is keyed by filename (the caller writes
// each file into the quadlet dir). Pods without init containers and a single
// app container must keep using Container, whose output is byte-identical to
// q8s before pods existed.
func PodUnits(name string, pod *corev1.Pod, configDir string, serviceAliases []string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, networks []NetworkAttachment, workload ...WorkloadMount) (map[string][]byte, error) {
	return PodUnitsWithDevices(name, pod, configDir, serviceAliases, pvcMap, envFile, networks, nil, workload...)
}

// PodUnitsWithDevices is PodUnits with the configured host device map.
func PodUnitsWithDevices(name string, pod *corev1.Pod, configDir string, serviceAliases []string, pvcMap map[string]*corev1.PersistentVolumeClaim, envFile string, networks []NetworkAttachment, devices map[string]string, workload ...WorkloadMount) (map[string][]byte, error) {
	if err := validateRefName("pod name", name); err != nil {
		return nil, err
	}
	if err := validateRefName("pod namespace", pod.Namespace); err != nil {
		return nil, err
	}
	if len(pod.Spec.Containers) == 0 {
		return nil, fmt.Errorf("pod has no containers")
	}
	// FileDescriptorName is per unit, so one socket unit can only back one
	// container; a Podman pod has no single service to activate.
	if _, ok := pod.Annotations[AnnotationSocketActivation]; ok {
		return nil, fmt.Errorf("pod %s/%s: %s is not supported on multi-container pods", pod.Namespace, name, AnnotationSocketActivation)
	}

	base := containerRender{
		pod:            pod,
		podName:        name,
		configDir:      configDir,
		serviceAliases: serviceAliases,
		networks:       networks,
		pvcMap:         pvcMap,
		envFile:        envFile,
		standalone:     false,
		workload:       workloadMountArg(workload),
		devices:        devices,
	}
	return renderPodFiles(name, pod, base, podUnitLayout{
		podFile:         names.Host(names.KindPodFile, pod.Namespace, name),
		podService:      names.Host(names.KindPodUnit, pod.Namespace, name),
		validatePodName: true,
		initContainerName: func(c corev1.Container) string {
			return podContainerName(pod.Namespace, name, c.Name)
		},
		initContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindPodContainerFile, pod.Namespace, name, c.Name)
		},
		initContainerService: func(c corev1.Container) string {
			return names.Host(names.KindPodContainerService, pod.Namespace, name, c.Name)
		},
		appContainerName: func(c corev1.Container) string {
			return podContainerName(pod.Namespace, name, c.Name)
		},
		appContainerFile: func(c corev1.Container) string {
			return names.Host(names.KindPodContainerFile, pod.Namespace, name, c.Name)
		},
		appContainerService: func(c corev1.Container) string {
			return names.Host(names.KindPodContainerService, pod.Namespace, name, c.Name)
		},
	})
}

// renderPodFiles renders the .pod and every member unit of a Podman pod. The
// caller supplies the naming through layout and any per-container rendering
// differences through adjustInit/adjustApp.
func renderPodFiles(name string, pod *corev1.Pod, base containerRender, layout podUnitLayout) (map[string][]byte, error) {
	if err := validateRefName("pod namespace", pod.Namespace); err != nil {
		return nil, err
	}
	if layout.validatePodName {
		if err := validateRefName("pod name", name); err != nil {
			return nil, err
		}
	}
	if len(pod.Spec.Containers) == 0 {
		return nil, fmt.Errorf("pod has no containers")
	}

	podContent, err := renderPod(name, pod, base.serviceAliases, base.networks, base.identity, base.workload.HostAliases)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		layout.podFile: withTemplateHashForAliases(podContent, pod.Spec.HostAliases, TerminationGracePeriodSeconds(&pod.Spec)),
	}
	// Init containers render first, in spec order. Each plain init unit
	// Requires the one before it, and the app containers Require the last
	// init service, so systemd reproduces the one-at-a-time init sequence.
	lastInit := ""
	var sidecars []string
	var allServices []string
	for _, c := range pod.Spec.InitContainers {
		allServices = append(allServices, layout.initContainerService(c))
	}
	for _, c := range pod.Spec.Containers {
		allServices = append(allServices, layout.appContainerService(c))
	}
	for i, c := range pod.Spec.InitContainers {
		if err := validateRefName("container name", c.Name); err != nil {
			return nil, err
		}
		filename := layout.initContainerFile(c)
		if _, exists := files[filename]; exists {
			return nil, fmt.Errorf("pod %s/%s has duplicate container name %q", pod.Namespace, name, c.Name)
		}
		sidecar := IsNativeSidecar(c)
		r := base
		r.container = c
		r.argPlan = planFor(base.workload.SecretArgs, true, c.Name)
		r.argsEnvFile = secretArgsFile(base.workload.SecretArgs)
		r.containerName = layout.initContainerName(c)
		r.podUnit = layout.podFile
		r.containerLabel = c.Name
		r.oneshot = !sidecar
		r.nativeSidecar = sidecar
		r.requires = lastInit
		r.wants = append([]string(nil), sidecars...)
		r.startAfter = allServices[i+1:]
		if layout.adjustInit != nil {
			layout.adjustInit(&r, c)
		}
		content, err := renderContainer(r)
		if err != nil {
			return nil, err
		}
		files[filename] = withTemplateHashForAliases(content, pod.Spec.HostAliases, TerminationGracePeriodSeconds(&pod.Spec))
		if sidecar {
			sidecars = append(sidecars, layout.initContainerService(c))
		} else {
			lastInit = layout.initContainerService(c)
		}
	}

	for _, c := range pod.Spec.Containers {
		if err := validateRefName("container name", c.Name); err != nil {
			return nil, err
		}
		filename := layout.appContainerFile(c)
		if _, exists := files[filename]; exists {
			return nil, fmt.Errorf("pod %s/%s has duplicate container name %q", pod.Namespace, name, c.Name)
		}
		r := base
		r.container = c
		r.argPlan = planFor(base.workload.SecretArgs, false, c.Name)
		r.argsEnvFile = secretArgsFile(base.workload.SecretArgs)
		r.containerName = layout.appContainerName(c)
		r.podUnit = layout.podFile
		r.containerLabel = c.Name
		r.requires = lastInit
		r.wants = sidecars
		if layout.adjustApp != nil {
			layout.adjustApp(&r, c)
		}
		content, err := renderContainer(r)
		if err != nil {
			return nil, err
		}
		files[filename] = withTemplateHashForAliases(content, pod.Spec.HostAliases, TerminationGracePeriodSeconds(&pod.Spec))
	}
	return files, nil
}

// renderPod emits the [Pod] section. Only keys Podman accepts on a pod live
// here: network, host aliases, published ports, /dev/shm and labels are
// pod-level because all containers in the pod share them. hostAliases are the
// q8s-internal ClusterFirstWithHostNet Service names; spec.hostAliases are
// read directly from pod.
func renderPod(name string, pod *corev1.Pod, serviceAliases []string, networks []NetworkAttachment, identity *workloadIdentity, hostAliases []HostAlias) ([]byte, error) {
	if err := ValidateSysctls(pod.Spec); err != nil {
		return nil, err
	}
	if err := ValidateEmptyDirModes(&pod.Spec); err != nil {
		return nil, err
	}
	var b strings.Builder

	b.WriteString("[Pod]\n")
	podName := podBaseName(pod.Namespace, name)
	if identity != nil && identity.podBase != "" {
		podName = identity.podBase
	}
	b.WriteString(fmt.Sprintf("PodName=%s\n", podName))
	// Quadlet pods stop when their last container exits. An init container
	// is the only container of the pod until it finishes, so with the
	// default a failed init stopped the pod before systemd could retry it,
	// and a successful one could stop it before the app container started.
	// The quadlet ExitPolicy= key only exists since podman 5.5 and older
	// generators refuse the whole .pod file, so the flag goes through
	// PodmanArgs, which `podman pod create` has accepted since 4.2.
	if len(pod.Spec.InitContainers) > 0 {
		b.WriteString("PodmanArgs=--exit-policy=continue\n")
	}

	// The pod owns the user namespace, not its member containers: podman
	// rejects UserNS= on a container that joins a pod, and members inherit
	// the pod's namespace. Their Volume= lines still get idmap.
	if podUsesUserNS(pod.Spec) {
		writeUserNS(&b, pod.Annotations)
	}

	// Network: host networking when requested, otherwise the namespace
	// networks. NetworkAlias only makes sense on the namespace bridge, and
	// podman applies the aliases on every attached network.
	if pod.Spec.HostNetwork {
		b.WriteString("Network=host\n")
		b.WriteString(hostNetworkUTSArg)
	} else {
		if identity == nil {
			if h := podHostname(pod, name); h != "" {
				b.WriteString(fmt.Sprintf("PodmanArgs=--hostname=%s\n", h))
			}
		}
		if PodNetworkIsolated(&pod.Spec) {
			b.WriteString("Network=none\n")
		} else {
			if err := writeNetworks(&b, pod.Namespace, networks); err != nil {
				return nil, err
			}
			// A Job or CronJob pod has a synthetic pod name that is not a valid
			// DNS label; it needs no Service alias, so aliases stay Pod-only.
			if identity == nil {
				aliases, err := networkAliases(pod.Namespace, name, serviceAliases)
				if err != nil {
					return nil, err
				}
				for _, alias := range aliases {
					b.WriteString(fmt.Sprintf("NetworkAlias=%s\n", alias))
				}
			}
		}
	}

	// AddHost belongs on the .pod: podman accepts it there for every member
	// container. User spec.hostAliases go first and in spec order; the
	// q8s-internal Service names follow, so a duplicate hostname keeps both
	// lines and the user's line wins in /etc/hosts. Without user aliases the
	// internal ones stay on the containers, exactly as before, so an
	// existing hostNetwork pod re-renders byte-identically.
	if len(pod.Spec.HostAliases) > 0 {
		if err := writeUserHostAliases(&b, pod.Spec.HostAliases); err != nil {
			return nil, err
		}
		if err := writeHostAliases(&b, hostAliases); err != nil {
			return nil, err
		}
	}

	// Every container's hostPort is a pod-level publish. On the host
	// network the container already listens on the host port itself
	// (hostPort equals containerPort there), so nothing is published.
	if !pod.Spec.HostNetwork {
		for _, c := range AllContainers(&pod.Spec) {
			writePublishPorts(&b, c.Ports)
		}
	}

	// /dev/shm is shared by every container in a pod, so the emptyDir
	// memory size limit belongs on the pod.
	if size, ok := podShmSize(pod); ok {
		b.WriteString(fmt.Sprintf("ShmSize=%d\n", size))
	}

	// Sysctls belong to the network and IPC namespaces shared by every
	// container in the pod, so they are pod-level.
	if err := writePodSysctls(&b, pod.Spec); err != nil {
		return nil, err
	}

	var labels strings.Builder
	if err := writePodLabels(&labels, pod, "", identity); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
	}
	labels.WriteString(fmt.Sprintf("Label=q8s.io/containers=%s\n", strings.Join(names, ",")))
	writePodLabelArgs(&b, labels.String())

	// The pod service stops the pod as a whole, so its stop budget follows
	// the pod's grace period. Quadlet appends its generated ExecStop line
	// after this section; q8s leaves that line untouched.
	b.WriteString("\n[Service]\n")
	writeServiceStopTimeout(&b, TerminationGracePeriodSeconds(&pod.Spec))

	return []byte(b.String()), nil
}

// writePodLabelArgs writes each Label= line of labels as a PodmanArgs=--label
// line. The [Pod] group only has a Label= key since podman 5.5, and an older
// quadlet generator refuses the whole file, while `podman pod create --label`
// works on every supported version.
func writePodLabelArgs(b *strings.Builder, labels string) {
	for _, line := range strings.Split(strings.TrimSuffix(labels, "\n"), "\n") {
		value, ok := strings.CutPrefix(line, "Label=")
		if !ok {
			continue
		}
		b.WriteString("PodmanArgs=" + podmanArgsWord("--label="+value) + "\n")
	}
}

// networkAliases expands a pod's matching Service names into the DNS names
// k8s clients expect on the cluster network. The pod's own <pod>.<ns> name
// is always present, even with no Service, so Traefik can dial a backend as
// <pod>.<ns>:<containerPort> without a Service existing.
func networkAliases(ns, podName string, services []string) ([]string, error) {
	// Dotted aliases cannot go through validateRefName (it rejects '.'), so
	// each component is vetted before it is joined.
	if err := validateRefName("pod namespace", ns); err != nil {
		return nil, err
	}
	if err := validateRefName("pod name", podName); err != nil {
		return nil, err
	}
	set := map[string]bool{
		fmt.Sprintf("%s.%s", podName, ns): true,
	}
	for _, svc := range services {
		if err := validateRefName("service alias", svc); err != nil {
			return nil, err
		}
		set[svc] = true
		set[fmt.Sprintf("%s.%s", svc, ns)] = true
		set[fmt.Sprintf("%s.%s.svc.cluster.local", svc, ns)] = true
	}
	aliases := make([]string, 0, len(set))
	for alias := range set {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases, nil
}

// writeNetworks emits the Network= lines for a non-hostNetwork pod. An empty
// attachment list is today's single own-namespace network; otherwise the pod
// joins each listed network, sorted by namespace, with an optional fixed IPv4.
func writeNetworks(b *strings.Builder, ns string, networks []NetworkAttachment) error {
	if len(networks) == 0 {
		b.WriteString(fmt.Sprintf("Network=q8s-%s.network\n", ns))
		return nil
	}
	attachments := append([]NetworkAttachment(nil), networks...)
	sort.SliceStable(attachments, func(i, j int) bool {
		return attachments[i].Namespace < attachments[j].Namespace
	})
	var lines strings.Builder
	own := false
	for _, n := range attachments {
		if err := validateRefName("network namespace", n.Namespace); err != nil {
			return err
		}
		if n.Namespace == ns {
			own = true
		}
		if n.IP == "" {
			lines.WriteString(fmt.Sprintf("Network=q8s-%s.network\n", n.Namespace))
			continue
		}
		ip := net.ParseIP(n.IP)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("network %q: IP %q is not a valid IPv4 address", n.Namespace, n.IP)
		}
		lines.WriteString(fmt.Sprintf("Network=q8s-%s.network:ip=%s\n", n.Namespace, ip.To4().String()))
	}
	if !own {
		// A pod is always on its own namespace network, listed or not.
		b.WriteString(fmt.Sprintf("Network=q8s-%s.network\n", ns))
	}
	b.WriteString(lines.String())
	return nil
}

// renderContainer emits one .container unit. Its output for a
// single-container pod is byte-identical to the pre-pod Container function.
func renderContainer(r containerRender) ([]byte, error) {
	pod := r.pod
	c := r.container
	if err := ValidateEmptyDirModes(&pod.Spec); err != nil {
		return nil, err
	}

	var b strings.Builder

	b.WriteString("[Container]\n")

	if err := validateImage(c.Image); err != nil {
		return nil, err
	}
	writeImageAndPull(&b, c)

	b.WriteString(fmt.Sprintf("ContainerName=%s\n", r.containerName))
	if r.podUnit != "" {
		b.WriteString(fmt.Sprintf("Pod=%s\n", r.podUnit))
	} else if podUsesUserNS(pod.Spec) {
		writeUserNS(&b, pod.Annotations)
	}

	if err := writeCommandAndArgs(&b, c, r.argPlan); err != nil {
		return nil, err
	}

	if c.WorkingDir != "" {
		if err := validatePath("workingDir", c.WorkingDir); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("WorkingDir=%s\n", c.WorkingDir))
	}

	if err := writeContainerSecurityIdentity(&b, pod.Spec, c.SecurityContext); err != nil {
		return nil, fmt.Errorf("container %q: %w", c.Name, err)
	}

	// The standalone shape has no .pod unit, so the pod's sysctls belong to
	// its only container. The pod shape writes them once on the .pod.
	if r.standalone {
		if err := writeContainerSysctls(&b, pod.Spec); err != nil {
			return nil, err
		}
	}

	writeResourceLimits(&b, c.Resources.Limits)
	writePodRunFlags(&b, pod.Spec, c)
	if !r.oneshot {
		writeContainerStopTimeout(&b, TerminationGracePeriodSeconds(&pod.Spec))
	}
	if err := writeCapabilities(&b, c); err != nil {
		return nil, fmt.Errorf("container %q: %w", c.Name, err)
	}
	if err := writeSELinuxOptions(&b, pod.Spec, c); err != nil {
		return nil, fmt.Errorf("container %q: %w", c.Name, err)
	}
	if err := writeDeviceResources(&b, c.Resources, r.devices); err != nil {
		return nil, err
	}
	if err := writeUlimits(&b, pod.Annotations); err != nil {
		return nil, err
	}

	if r.envFile != "" {
		if err := validatePath("envFile", r.envFile); err != nil {
			return nil, err
		}
		b.WriteString(fmt.Sprintf("EnvironmentFile=%s\n", r.envFile))
	}

	for _, env := range c.Env {
		if err := validateEnvName(env.Name); err != nil {
			return nil, err
		}
		line, err := envLine(env.Name, env.Value)
		if err != nil {
			return nil, err
		}
		b.WriteString(line)
	}

	if err := writeWorkloadMount(&b, r.workload, c, podUsesUserNS(pod.Spec)); err != nil {
		return nil, err
	}
	if r.standalone {
		// The standalone .container carries both: user aliases first, then
		// q8s's internal ones, so a duplicate hostname keeps both lines and
		// the user's line wins in /etc/hosts.
		if err := writeUserHostAliases(&b, pod.Spec.HostAliases); err != nil {
			return nil, err
		}
		if err := writeHostAliases(&b, r.workload.HostAliases); err != nil {
			return nil, err
		}
	} else if len(pod.Spec.HostAliases) == 0 {
		// A pod-shaped workload writes its AddHost lines on the .pod. When
		// there are no user aliases, keep the historic per-container
		// placement of the internal ones so existing pods do not churn.
		if err := writeHostAliases(&b, r.workload.HostAliases); err != nil {
			return nil, err
		}
	}

	// Published ports and network are pod-level in the pod shape; the
	// standalone shape keeps them on the container as before.
	if r.standalone && !pod.Spec.HostNetwork {
		writePublishPorts(&b, c.Ports)
	}

	volumeSubPaths, err := writeContainerVolumes(&b, r)
	if err != nil {
		return nil, err
	}

	if r.standalone {
		if pod.Spec.HostNetwork {
			b.WriteString("Network=host\n")
			b.WriteString(hostNetworkUTSArg)
		} else {
			if h := podHostname(pod, r.podName); h != "" {
				b.WriteString(fmt.Sprintf("HostName=%s\n", h))
			}
			if PodNetworkIsolated(&pod.Spec) {
				b.WriteString("Network=none\n")
			} else {
				if err := writeNetworks(&b, pod.Namespace, r.networks); err != nil {
					return nil, err
				}
				aliases, err := networkAliases(pod.Namespace, r.podName, r.serviceAliases)
				if err != nil {
					return nil, err
				}
				for _, alias := range aliases {
					b.WriteString(fmt.Sprintf("NetworkAlias=%s\n", alias))
				}
			}
		}
	}

	if err := writePodLabels(&b, pod, r.containerLabel, r.identity); err != nil {
		return nil, err
	}

	if err := writeTemplateAnnotations(&b, pod); err != nil {
		return nil, err
	}

	if r.oneshot {
		// A plain init container runs once to completion; Kubernetes rejects
		// probes there, and a podman health check would need the container
		// to stay alive.
		if c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil {
			return nil, fmt.Errorf("container %q: probes are not supported on init containers", c.Name)
		}
		// Kubernetes does not allow lifecycle hooks on a plain init
		// container either. A native sidecar is rendered as an app
		// container above, so it gets them.
		if c.Lifecycle != nil {
			return nil, fmt.Errorf("container %q: lifecycle is not supported on init containers", c.Name)
		}
	} else {
		if err := ValidateLifecycle(c, TerminationGracePeriodSeconds(&pod.Spec)); err != nil {
			return nil, fmt.Errorf("container %q: %w", c.Name, err)
		}
		if err := writeHealthCheck(&b, c); err != nil {
			return nil, err
		}
	}

	b.WriteString("\n[Unit]\n")
	description := r.description
	if description == "" {
		description = fmt.Sprintf("Pod %s", pod.Name)
	}
	b.WriteString(fmt.Sprintf("Description=%s\n", description))
	// Order after q8s-api so a host reboot doesn't race the container's
	// ExecStart --env-file against q8s-api re-rendering it (q8s renders the
	// per-pod _env files before sd_notify READY). Wants, not Requires: a
	// standalone `q8s serve` with no installed q8s-api.service must still
	// work - a missing unit here is a harmless no-op. See tic-1507.
	b.WriteString("Wants=q8s-api.service\n")
	b.WriteString("After=q8s-api.service\n")

	writeInitOrdering(&b, r)
	writeNamedVolumeSubPathDeps(&b, volumeSubPaths)

	// Socket activation: the pod's .socket units hand it listening fds via
	// LISTEN_FDS. Podman only passes those through when the socket unit is
	// already active before the container service starts, hence Requires=
	// plus After= (and not just Wants=).
	if r.standalone {
		sockets, err := ParseSocketActivation(pod.Annotations)
		if err != nil {
			return nil, err
		}
		for _, s := range sockets {
			unit := names.Host(names.KindSocketFile, pod.Namespace, r.podName, s.Name)
			b.WriteString(fmt.Sprintf("Requires=%s\n", unit))
			b.WriteString(fmt.Sprintf("After=%s\n", unit))
		}
	}

	// Every policy maps to an explicit Restart= line. Emitting nothing for
	// Never (as older code did) is not neutral: quadlet/.container units
	// default to on-failure, so a "run once, never restart" pod restarted
	// on failure anyway. Defaulting empty to Always matches real k8s pod
	// defaulting - but that normalization happens at the API boundary
	// (handler POST/PATCH); the generator treats empty defensively the same
	// way.
	switch {
	case r.oneshot:
		// Oneshot is systemd's run-to-completion service type. Quadlet drops
		// the -d and --sdnotify flags for it by itself. RemainAfterExit keeps
		// the unit active so the next init or app service can order after it.
		b.WriteString("\n[Service]\n")
		if err := writeServiceArgEnvFile(&b, r.workload.SecretArgs, r.argPlan); err != nil {
			return nil, err
		}
		b.WriteString("Type=oneshot\n")
		b.WriteString("RemainAfterExit=yes\n")
		writeInitStartPost(&b, r.startAfter)
		if pod.Spec.RestartPolicy == corev1.RestartPolicyNever {
			b.WriteString("Restart=no\n")
			writeStopPodOnInitFailure(&b, r.stopPodOnFailure)
		} else {
			b.WriteString("Restart=on-failure\n")
		}
		b.WriteString("RestartSec=5\n")
	case r.nativeSidecar:
		// A native sidecar is an init container that keeps running: render it
		// like an app container with Restart=always, regardless of the pod's
		// restartPolicy.
		b.WriteString("StartLimitBurst=5\n")
		b.WriteString("StartLimitIntervalSec=60\n")
		b.WriteString("\n[Service]\n")
		if err := writeServiceArgEnvFile(&b, r.workload.SecretArgs, r.argPlan); err != nil {
			return nil, err
		}
		if r.sidecarSuccessExitStatus {
			b.WriteString("SuccessExitStatus=137 143\n")
		}
		b.WriteString("Restart=always\n")
		b.WriteString("RestartSec=5\n")
	case r.jobApp:
		// A Job or CronJob run ends when its app container exits; the init
		// units have already done their work and the native sidecars must not
		// keep the run alive. Stopping the app unit stops the pod, which takes
		// the sidecars down and leaves a clean pod for the next run.
		b.WriteString("\n[Service]\n")
		if err := writeServiceArgEnvFile(&b, r.workload.SecretArgs, r.argPlan); err != nil {
			return nil, err
		}
		b.WriteString("Restart=no\n")
		writeStopPod(&b, r.stopPodUnit)
	case pod.Spec.RestartPolicy == corev1.RestartPolicyNever:
		b.WriteString("\n[Service]\n")
		if err := writeServiceArgEnvFile(&b, r.workload.SecretArgs, r.argPlan); err != nil {
			return nil, err
		}
		b.WriteString("Restart=no\n")
	default: // Always, OnFailure, empty (API defaulting) - restart
		b.WriteString("StartLimitBurst=5\n")
		b.WriteString("StartLimitIntervalSec=60\n")
		b.WriteString("\n[Service]\n")
		if err := writeServiceArgEnvFile(&b, r.workload.SecretArgs, r.argPlan); err != nil {
			return nil, err
		}
		if pod.Spec.RestartPolicy == corev1.RestartPolicyAlways || pod.Spec.RestartPolicy == "" {
			// Always means restart regardless of exit code -- on-failure
			// would silently strand the pod as "Succeeded" on a clean
			// exit 0 (confirmed live 2026-08-29: a container that exited
			// 0 due to missing config never restarted, even though the
			// Deployment's replicas stayed at 1).
			b.WriteString("Restart=always\n")
		} else {
			b.WriteString("Restart=on-failure\n")
		}
		b.WriteString("RestartSec=5\n")
	}

	writeHookLines(&b)
	writeLifecycleHookLines(&b, c, TerminationGracePeriodSeconds(&pod.Spec))
	if !r.oneshot {
		writeServiceStopTimeout(&b, TerminationGracePeriodSeconds(&pod.Spec))
	}

	if !r.noInstall {
		b.WriteString("\n[Install]\n")
		b.WriteString("WantedBy=default.target\n")
	}

	return []byte(b.String()), nil
}

// writeStopPod makes a stopping unit stop its Podman pod. The same
// $${MANAGERPID:+--user} idiom and reason as writeInitStartPost: MANAGERPID is
// set only for a user manager, and $$ is systemd's escape for a literal $.
func writeStopPod(b *strings.Builder, podService string) {
	if podService == "" {
		return
	}
	b.WriteString(fmt.Sprintf("ExecStopPost=-/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} stop --no-block %s'\n", podService))
}

// writeStopPodOnInitFailure stops the pod when a plain init container failed
// under restartPolicy Never, so no native sidecar keeps running and the next
// run starts init from scratch. EXIT_STATUS is 0 after a successful oneshot
// run, so the successful path is a no-op.
func writeStopPodOnInitFailure(b *strings.Builder, podService string) {
	if podService == "" {
		return
	}
	b.WriteString(fmt.Sprintf("ExecStopPost=-/bin/sh -c 'test \"$${EXIT_STATUS}\" = 0 || exec systemctl $${MANAGERPID:+--user} stop --no-block %s'\n", podService))
}

// writePublishPorts emits PublishPort= for every explicitly declared
// hostPort. containerPort alone is informational (matches k8s semantics).
func writePublishPorts(b *strings.Builder, ports []corev1.ContainerPort) {
	for _, port := range ports {
		if port.HostPort == 0 {
			continue
		}
		proto := "tcp"
		if port.Protocol == corev1.ProtocolUDP {
			proto = "udp"
		}
		// An explicit HostIP binds the published port to one interface, so
		// a hand-published backend can stay on-host (for example loopback
		// only) and never be exposed on the LAN. Without HostIP the publish
		// binds all interfaces, matching k8s hostPort semantics.
		if port.HostIP != "" {
			b.WriteString(fmt.Sprintf("PublishPort=%s:%d:%d/%s\n", port.HostIP, port.HostPort, port.ContainerPort, proto))
		} else {
			b.WriteString(fmt.Sprintf("PublishPort=%d:%d/%s\n", port.HostPort, port.ContainerPort, proto))
		}
	}
}

// volumeWorkloadName is the generated workload base of projected Secret and
// ConfigMap directories. A Job/CronJob pod member keeps the Job/CronJob env
// base; a Pod member uses its pod name.
func (r containerRender) volumeWorkloadName() string {
	if r.volumeWorkload != "" {
		return r.volumeWorkload
	}
	return r.podName
}

// emptyDirOwner is the owner component of the emptyDir volume names. A Job or
// CronJob pod keeps the workload name (runs share the volume); a Pod uses its
// own name. The synthetic Job/CronJob pod carries an OwnerReference, so
// emptyDirVolumeOwner already returns the workload name.
func (r containerRender) emptyDirOwner() string {
	if r.volumeOwner != "" {
		return r.volumeOwner
	}
	return emptyDirVolumeOwner(r.pod)
}

// writeContainerVolumes emits the Volume= lines for the mounts of exactly
// this container. ConfigMap references resolve to their on-disk directory.
// A memory-backed emptyDir at /dev/shm is not a Volume= line: standalone it
// becomes ShmSize= on the container, and in a pod it is rendered once on the
// pod by renderPod.
func writeContainerVolumes(b *strings.Builder, r containerRender) ([]namedVolumeSubPath, error) {
	pod := r.pod
	var volumeSubPaths []namedVolumeSubPath
	// A member of a userns pod needs idmap just like a standalone unit: the
	// namespace is inherited from the pod, the volume options are not.
	userNS := podUsesUserNS(pod.Spec)
	for _, vol := range pod.Spec.Volumes {
		for _, vm := range r.container.VolumeMounts {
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
			if isEmptyDirShm(vol, vm.MountPath) {
				if r.standalone && vol.EmptyDir.SizeLimit != nil && vol.EmptyDir.SizeLimit.Sign() > 0 {
					b.WriteString(fmt.Sprintf("ShmSize=%d\n", vol.EmptyDir.SizeLimit.Value()))
				}
				continue
			}
			readOnly := volumeMountReadOnly(vm, vol)
			switch {
			case vol.PersistentVolumeClaim != nil:
				if err := validateRefName("persistentVolumeClaim.claimName", vol.PersistentVolumeClaim.ClaimName); err != nil {
					return nil, err
				}
				if pvc, ok := r.pvcMap[vol.PersistentVolumeClaim.ClaimName]; ok {
					line, err := pvcVolumeDirective(pod.Namespace, pvc, vm.MountPath, subPath, readOnly, userNS, vm.BindMountOptions)
					if err != nil {
						return nil, err
					}
					b.WriteString(line)
					if mount, ok := pvcNamedVolumeSubPath(pvc, subPath); ok {
						volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, mount)
					}
				} else if subPath != "" {
					// PVC not found in map - fall back to named volume with :z
					volumeName := names.EffectivePVCVolumeName(pod.Namespace, vol.PersistentVolumeClaim.ClaimName, "", false)
					line, err := namedVolumeMountDirective(volumeName, vm.MountPath, subPath, readOnly, "z", userNS, vm.BindMountOptions)
					if err != nil {
						return nil, err
					}
					b.WriteString(line)
					volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volumeName, volumeBase: volumeName, subPath: subPath})
				} else {
					// PVC not found in map - fall back to named volume with :z
					b.WriteString(fmt.Sprintf("Volume=%s.volume:%s%s\n", names.EffectivePVCFileBase(pod.Namespace, vol.PersistentVolumeClaim.ClaimName, "", false), vm.MountPath, volumeOptions(readOnly, "z", userNS, vm.BindMountOptions)))
				}
			case vol.ConfigMap != nil:
				if err := validateObjectRefName("configMap.name", vol.ConfigMap.Name); err != nil {
					return nil, err
				}
				if err := validateProjectedVolumeName(&vol, &pod.Spec); err != nil {
					return nil, err
				}
				writeVolumeSourceLine(b, r.configDir, pod.Namespace, r.volumeWorkloadName(), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &pod.Spec)
			case vol.Secret != nil:
				if err := validateObjectRefName("secret.secretName", vol.Secret.SecretName); err != nil {
					return nil, err
				}
				if err := validateProjectedVolumeName(&vol, &pod.Spec); err != nil {
					return nil, err
				}
				writeVolumeSourceLine(b, r.configDir, pod.Namespace, r.volumeWorkloadName(), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &pod.Spec)
			case vol.Projected != nil, vol.DownwardAPI != nil:
				if err := validateProjectedVolumeName(&vol, &pod.Spec); err != nil {
					return nil, err
				}
				writeVolumeSourceLine(b, r.configDir, pod.Namespace, r.volumeWorkloadName(), &vol, vm.MountPath, subPath, userNS, vm.BindMountOptions, &pod.Spec)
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
				// emptyDir and any other stored volume source q8s does
				// not render as a bind mount get a namespace-scoped,
				// workload-owned volume name. A bare vol.Name would be a
				// host-global volume shared with every other namespace.
				volName := EmptyDirVolumeName(pod.Namespace, r.emptyDirOwner(), vol.Name)
				if subPath != "" {
					line, err := namedVolumeMountDirective(volName, vm.MountPath, subPath, readOnly, "", userNS, vm.BindMountOptions)
					if err != nil {
						return nil, err
					}
					b.WriteString(line)
					volumeSubPaths = addNamedVolumeSubPath(volumeSubPaths, namedVolumeSubPath{volumeName: volName, subPath: subPath})
					break
				}
				b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", volName, vm.MountPath, volumeOptions(readOnly, "", userNS, vm.BindMountOptions)))
			}
		}
	}
	return volumeSubPaths, nil
}

// podShmSize returns the size limit of a memory-backed emptyDir mounted at
// /dev/shm by any container in the pod. Found reports the idiom even when no
// sizeLimit was set (in which case size is 0 and no ShmSize= line is
// emitted).
func podShmSize(pod *corev1.Pod) (size int64, found bool) {
	for _, vol := range pod.Spec.Volumes {
		if vol.EmptyDir == nil || vol.EmptyDir.Medium != corev1.StorageMediumMemory {
			continue
		}
		for _, c := range AllContainers(&pod.Spec) {
			for _, vm := range c.VolumeMounts {
				if vm.Name != vol.Name || vm.MountPath != "/dev/shm" {
					continue
				}
				if vol.EmptyDir.SizeLimit != nil && vol.EmptyDir.SizeLimit.Sign() > 0 {
					return vol.EmptyDir.SizeLimit.Value(), true
				}
				return 0, false
			}
		}
	}
	return 0, false
}

// writePodLabels emits the labels q8s has always put on a pod's container.
// containerName is empty for a standalone container and for the .pod itself;
// a pod member adds io.kubernetes.container.name so status sync and
// `podman ps --filter label=...` can identify it. A Job or CronJob pod member
// carries the Job/CronJob identity label instead of the synthetic pod name,
// which Kubernetes would not accept as an object name anyway.
func writePodLabels(b *strings.Builder, pod *corev1.Pod, containerName string, identity *workloadIdentity) error {
	if identity != nil {
		b.WriteString(fmt.Sprintf("Label=io.kubernetes.%s.name=%s\n", identity.kind, identity.name))
		b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.namespace=%s\n", pod.Namespace))
		if containerName != "" {
			b.WriteString(fmt.Sprintf("Label=io.kubernetes.container.name=%s\n", containerName))
		}
		b.WriteString(ManagedByLabel + "\n")
		return nil
	}
	b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.name=%s\n", pod.Name))
	b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.namespace=%s\n", pod.Namespace))
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" {
			b.WriteString(fmt.Sprintf("Label=io.kubernetes.pod.deployment=%s\n", or.Name))
		}
	}
	// Propagate the Pod's own labels onto the container so Service selector
	// matching can be done with a plain `podman ps --filter label=k=v` built
	// straight from Service.Spec.Selector, with no separate bookkeeping.
	// The identity labels stay first so an upgrade does not re-render (and
	// restart) every unit. A user label cannot override them: keys are
	// checked against the reserved list and values may not contain
	// whitespace or quotes (validateLabelPair), so each user label is exactly
	// one key=value item.
	// Sorted so an unchanged pod renders byte-identically every time (the
	// template hash depends on it).
	keys := make([]string, 0, len(pod.Labels))
	for k := range pod.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// app.kubernetes.io/managed-by is an ordinary pod label in
		// Kubernetes (kubectl debug node sets it to kubectl-debug), but on
		// the container q8s's own value marks the containers it owns. The
		// pod keeps the label; only the container copy is left out.
		if k == managedByLabelKey {
			continue
		}
		if err := validateLabelPair(k, pod.Labels[k]); err != nil {
			return err
		}
		b.WriteString(fmt.Sprintf("Label=%s=%s\n", k, pod.Labels[k]))
	}
	if containerName != "" {
		b.WriteString(fmt.Sprintf("Label=io.kubernetes.container.name=%s\n", containerName))
	}
	b.WriteString(ManagedByLabel + "\n")
	return nil
}

// lastAppliedConfigAnnotation is the kubectl bookkeeping annotation. It
// carries the whole applied manifest as JSON, which would bloat every unit
// and never says anything about the pod template being rolled.
const lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// writeTemplateAnnotations writes the Deployment pod-template annotations as
// Annotation= directives, so kubectl rollout restart
// (kubectl.kubernetes.io/restartedAt) and checksum/config bumps actually
// change the rendered unit and restart the pod. The values are written out
// verbatim (not hashed) because the quadlet files double as a recovery
// source. Only Deployment-owned pods get this: a plain pod's annotation does
// not restart it in Kubernetes either, and Jobs/CronJobs must keep their
// current output.
func writeTemplateAnnotations(b *strings.Builder, pod *corev1.Pod) error {
	deploymentOwned := false
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" {
			deploymentOwned = true
			break
		}
	}
	if !deploymentOwned || len(pod.Annotations) == 0 {
		return nil
	}

	// Sorted so an unchanged pod renders byte-identically every time (the
	// template hash depends on it).
	keys := make([]string, 0, len(pod.Annotations))
	for k := range pod.Annotations {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == lastAppliedConfigAnnotation {
			continue
		}
		if err := validateAnnotationKey(k); err != nil {
			return err
		}
		line, err := unitAssignmentLine("Annotation", k, pod.Annotations[k])
		if err != nil {
			return err
		}
		b.WriteString(line)
	}
	return nil
}

// writeInitOrdering emits the [Unit] lines that order a pod member after the
// init containers before it. Init containers run one at a time before the app
// containers:
//   - Requires= plus After= on the last plain init container, so this unit
//     does not start until it has completed, and not at all if it failed.
//   - Wants= plus After= on every native sidecar before it: this unit waits
//     until the sidecar has started. Requires= would be wrong here, because
//     systemd also restarts the dependents of a Requires= unit when that
//     unit restarts itself, and in Kubernetes a sidecar restart does not
//     restart the app containers.
func writeInitOrdering(b *strings.Builder, r containerRender) {
	if r.requires != "" {
		b.WriteString(fmt.Sprintf("Requires=%s\n", r.requires))
		b.WriteString(fmt.Sprintf("After=%s\n", r.requires))
	}
	for _, unit := range r.wants {
		b.WriteString(fmt.Sprintf("Wants=%s\n", unit))
		b.WriteString(fmt.Sprintf("After=%s\n", unit))
	}
}

// writeInitStartPost makes a completed plain init container start the pod
// members after it. When an init container fails, the start jobs of the
// units that Require it fail too and systemd does not queue them again after
// its Restart=on-failure retry succeeds, so without this the app containers
// would stay down although init finished. When the first attempt succeeds
// the start jobs are already queued and this is a no-op. MANAGERPID is set
// only for services of a user manager, which selects systemctl --user on a
// rootless host; $$ is systemd's escape for a literal $.
func writeInitStartPost(b *strings.Builder, services []string) {
	if len(services) == 0 {
		return
	}
	b.WriteString(fmt.Sprintf("ExecStartPost=/bin/sh -c 'exec systemctl $${MANAGERPID:+--user} start --no-block %s'\n", strings.Join(services, " ")))
}

// podHostLabelRE is a DNS-1123 label, the only shape a hostname line takes.
var podHostLabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// hostNetworkUTSArg shares the host's UTS namespace with a hostNetwork pod,
// as the kubelet does, so the pod's hostname is the node's. podman's
// Network=host alone keeps a private UTS namespace named after the container
// (ns_pod), which is not even a DNS name.
const hostNetworkUTSArg = "PodmanArgs=--uts=host\n"

// podHostname is the container hostname the kubelet gives a pod:
// spec.hostname, otherwise the pod name cut to 63 characters with trailing
// '-' and '.' removed. Empty when the result is not a DNS label (podman then
// keeps its default) or for a hostNetwork pod (the node's hostname).
func podHostname(pod *corev1.Pod, podName string) string {
	if pod.Spec.HostNetwork {
		return ""
	}
	h := pod.Spec.Hostname
	if h == "" {
		h = podName
		if len(h) > 63 {
			h = h[:63]
		}
		h = strings.TrimRight(h, "-.")
	}
	if !podHostLabelRE.MatchString(h) {
		return ""
	}
	return h
}
