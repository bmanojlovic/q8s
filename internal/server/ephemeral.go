package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"q8s/internal/names"
	q8spodman "q8s/internal/podman"
	"q8s/internal/quadlet"
	"q8s/internal/store"
)

// ephemeralContainerLabel marks the Podman container started for an ephemeral
// container. It is the same key internal/podman uses to skip these containers
// when it groups pod containers.
const ephemeralContainerLabel = q8spodman.EphemeralContainerLabel

// ephemeralRunOptions is everything ephemeralPodmanRunArgs needs. It is a
// plain value so the argv builder is a pure function and can be tested without
// podman.
type ephemeralRunOptions struct {
	// PodmanName is the --name of the new container.
	PodmanName string
	Container  corev1.EphemeralContainer
	// Labels are the exact key/value pairs copied onto the container.
	Labels map[string]string
	// PodShape selects the Podman pod form: the container joins the pod by
	// --pod, which supplies net, ipc, uts and the user namespace.
	PodShape bool
	// PodmanPodName is the Podman pod name for the PodShape form.
	PodmanPodName string
	// TargetContainer is the Podman name of the target container. A
	// single-container pod's net, ipc and uts namespaces are joined through
	// container:<name>.
	TargetContainer string
	// JoinPID adds the target's pid namespace. It is set when the request
	// named targetContainerName, as in Kubernetes.
	JoinPID bool
	// UseUserNS adds the target's user namespace. It is set only for
	// a single-container pod rendered with UserNS=auto: a rootless q8s or a
	// pod without a user namespace must not pass this flag.
	UseUserNS bool
	// SELinuxOptions is the effective SELinux context (pod-level merged with
	// the ephemeral container's own options). It is passed as podman
	// --security-opt label=... flags.
	SELinuxOptions *corev1.SELinuxOptions
	// Identity is the effective uid, gid and fsGroup/supplementalGroups of the
	// ephemeral container, inherited from the pod just like an app container.
	Identity quadlet.ContainerIdentity
}

// ephemeralJoin is the podman namespace option that joins the target.
//
// container:<name> makes the debug container a Podman dependent of the target,
// and Podman refuses to remove a container that has dependents. When the
// target's main process ends, everything in its pid namespace is killed, so
// the debug container exits; the sync loop records the exit and removes it,
// well within the unit's RestartSec, so the target's restart is not blocked.
// Joining by /proc/<pid>/ns path avoids the dependency, but a rootless debug
// container joined that way does not see the target's processes, which is
// what --target is for.
func ephemeralJoin(target string) string {
	return "container:" + target
}

// expandEphemeralContainer applies Kubernetes $(NAME) expansion to the
// ephemeral container's env values in order and to command and args using the
// final environment. Ephemeral containers run as a podman argv, so secret
// values can be expanded directly here without a unit file.
func expandEphemeralContainer(c corev1.EphemeralContainer) corev1.EphemeralContainer {
	out := c
	values := make(map[string]string, len(c.Env))
	out.Env = make([]corev1.EnvVar, len(c.Env))
	for i, ev := range c.Env {
		value := quadlet.Expand(ev.Value, quadlet.MappingForEnv(values))
		env := ev
		env.Value = value
		out.Env[i] = env
		values[ev.Name] = value
	}
	mapping := quadlet.MappingForEnv(values)
	if c.Command != nil {
		out.Command = make([]string, len(c.Command))
		for i, part := range c.Command {
			out.Command[i] = quadlet.Expand(part, mapping)
		}
	}
	if c.Args != nil {
		out.Args = make([]string, len(c.Args))
		for i, part := range c.Args {
			out.Args[i] = quadlet.Expand(part, mapping)
		}
	}
	return out
}

// ephemeralPodmanRunArgs builds the podman argv for one ephemeral container.
// The order is fixed so the result is directly testable. An ephemeral
// container is never restarted. It has no --rm: the sync loop records its
// exit and then removes it (see ephemeralJoin). podman run -d --rm started by
// the API server intermittently failed to save the new container's state.
func ephemeralPodmanRunArgs(o ephemeralRunOptions) []string {
	container := expandEphemeralContainer(o.Container)
	// --replace: the entry was just validated as new for this pod, so a
	// container that already has this name is a leftover (for example of a
	// deleted pod with the same name) and must not block the start.
	args := []string{"run", "-d", "--replace", "--name", o.PodmanName, "--log-driver", "journald"}
	if container.Stdin {
		args = append(args, "-i")
	}
	if container.TTY {
		args = append(args, "-t")
	}
	if sc := container.SecurityContext; sc != nil && sc.Capabilities != nil {
		for _, capability := range sc.Capabilities.Add {
			if isSysPtrace(capability) {
				args = append(args, "--cap-add", "SYS_PTRACE")
				break
			}
		}
	}
	if selinux := o.SELinuxOptions; selinux != nil {
		if selinux.Type != "" {
			args = append(args, "--security-opt", "label=type:"+selinux.Type)
		}
		if selinux.Level != "" {
			args = append(args, "--security-opt", "label=level:"+selinux.Level)
		}
		if selinux.User != "" {
			args = append(args, "--security-opt", "label=user:"+selinux.User)
		}
		if selinux.Role != "" {
			args = append(args, "--security-opt", "label=role:"+selinux.Role)
		}
	}
	if len(container.Command) > 0 {
		// command replaces the image ENTRYPOINT, matching the quadlet
		// Entrypoint= rendering. A JSON array keeps a multi-element command
		// as one argv for podman.
		if encoded, err := json.Marshal(container.Command); err == nil {
			args = append(args, "--entrypoint", string(encoded))
		}
	}
	if container.WorkingDir != "" {
		args = append(args, "--workdir", container.WorkingDir)
	}
	if o.Identity.RunAsUser != nil {
		user := strconv.FormatInt(*o.Identity.RunAsUser, 10)
		if o.Identity.RunAsGroup != nil {
			user += ":" + strconv.FormatInt(*o.Identity.RunAsGroup, 10)
		}
		args = append(args, "--user", user)
	}
	for _, gid := range o.Identity.GroupAdds {
		args = append(args, "--group-add", strconv.FormatInt(gid, 10))
	}
	for _, env := range container.Env {
		args = append(args, "--env", env.Name+"="+env.Value)
	}
	keys := make([]string, 0, len(o.Labels))
	for k := range o.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--label", k+"="+o.Labels[k])
	}
	if o.PodShape {
		args = append(args, "--pod", o.PodmanPodName)
	} else {
		args = append(args,
			"--network", ephemeralJoin(o.TargetContainer),
			"--ipc", ephemeralJoin(o.TargetContainer),
			"--uts", ephemeralJoin(o.TargetContainer))
	}
	if o.JoinPID {
		args = append(args, "--pid", ephemeralJoin(o.TargetContainer))
	}
	if o.UseUserNS {
		args = append(args, "--userns", ephemeralJoin(o.TargetContainer))
	}
	args = append(args, container.Image)
	args = append(args, container.Args...)
	return args
}

// isSysPtrace reports whether a capability names SYS_PTRACE, with or without
// the CAP_ prefix.
func isSysPtrace(capability corev1.Capability) bool {
	return capability == "SYS_PTRACE" || capability == "CAP_SYS_PTRACE"
}

// ephemeralSELinuxOptions merges the pod-level SELinux options with the
// ephemeral container's own options, with the same rule the quadlet renderer
// uses for the pod's other containers.
func ephemeralSELinuxOptions(spec corev1.PodSpec, c corev1.EphemeralContainer) *corev1.SELinuxOptions {
	var podOpts, containerOpts *corev1.SELinuxOptions
	if spec.SecurityContext != nil {
		podOpts = spec.SecurityContext.SELinuxOptions
	}
	if c.SecurityContext != nil {
		containerOpts = c.SecurityContext.SELinuxOptions
	}
	return quadlet.MergeSELinuxOptions(podOpts, containerOpts)
}

// ephemeralContainerName is the Podman name of one ephemeral container of a
// pod. The fixed "__debug_" segment keeps it apart from every pod container
// and Podman pod member name.
func ephemeralContainerName(pod *corev1.Pod, container string) string {
	return names.Host(names.KindPodEphemeralContainer, pod.Namespace, pod.Name, container)
}

// ephemeralContainerLabels returns the labels the debug container carries:
// the same pod identity labels a pod container gets, the pod's own labels,
// and the ephemeral container marker. Identity labels are written first and
// cannot be overridden by a pod label.
func ephemeralContainerLabels(pod *corev1.Pod, container string) map[string]string {
	labels := map[string]string{
		"io.kubernetes.pod.name":       pod.Name,
		"io.kubernetes.pod.namespace":  pod.Namespace,
		"io.kubernetes.container.name": container,
		ephemeralContainerLabel:        container,
		"app.kubernetes.io/managed-by": "q8s",
	}
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" {
			labels["io.kubernetes.pod.deployment"] = or.Name
			break
		}
	}
	for k, v := range pod.Labels {
		if _, reserved := labels[k]; reserved {
			continue
		}
		labels[k] = v
	}
	return labels
}

// ephemeralTargetContainer is the Podman container name whose namespaces a
// debug container joins. Without targetContainerName it is the pod's first app
// container, matching the kubectl default-container behaviour.
func ephemeralTargetContainer(pod *corev1.Pod, target string) string {
	if len(pod.Spec.Containers) == 0 {
		return ""
	}
	if target == "" {
		target = pod.Spec.Containers[0].Name
	}
	if quadlet.IsPodShape(&pod.Spec) {
		return names.Host(names.KindPodContainer, pod.Namespace, pod.Name, target)
	}
	// A single-container pod keeps the historic pod-only container name.
	return names.Host(names.KindPodContainer, pod.Namespace, pod.Name, "")
}

// ephemeralTargetPID reads the target container's host PID. A stopped
// container reports 0, which is what makes "target is not running" a 422
// before anything is stored.
func (s *Server) ephemeralTargetPID(ctx context.Context, pod *corev1.Pod, target string) (int, error) {
	container := ephemeralTargetContainer(pod, target)
	if container == "" {
		return 0, fmt.Errorf("pod %q has no container to join", pod.Name)
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := podmanCommand(inspectCtx, "inspect", "--format", "{{.State.Pid}}", container)
	if err != nil {
		return 0, fmt.Errorf("container %q is not running: %v", container, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("container %q is not running", container)
	}
	return pid, nil
}

// validateEphemeralContainersUpdate applies the Kubernetes update rule for
// spec.ephemeralContainers: the list may only grow, and an existing entry may
// neither be changed nor removed.
func validateEphemeralContainersUpdate(old, next []corev1.EphemeralContainer, spec *corev1.PodSpec) error {
	if len(next) < len(old) {
		return fmt.Errorf("spec.ephemeralContainers: Forbidden: existing ephemeral containers may not be removed")
	}
	for i := range old {
		if !equality.Semantic.DeepEqual(old[i], next[i]) {
			return fmt.Errorf("spec.ephemeralContainers[%d]: Forbidden: existing ephemeral containers may not be changed", i)
		}
	}
	for i := len(old); i < len(next); i++ {
		if err := validateNewEphemeralContainer(spec, next[:i], i, next[i]); err != nil {
			return err
		}
	}
	return nil
}

// validateNewEphemeralContainer validates one entry added through the
// ephemeralcontainers subresource. The field rules mirror Kubernetes where
// they are observable here; values that reach the podman argv reuse the same
// validators the quadlet renderers use.
func validateNewEphemeralContainer(spec *corev1.PodSpec, previous []corev1.EphemeralContainer, index int, c corev1.EphemeralContainer) error {
	field := fmt.Sprintf("spec.ephemeralContainers[%d]", index)

	if err := validateName(field+".name", c.Name); err != nil {
		return err
	}
	seen := make(map[string]bool, len(spec.Containers)+len(spec.InitContainers)+len(previous))
	for _, existing := range spec.Containers {
		seen[existing.Name] = true
	}
	for _, existing := range spec.InitContainers {
		seen[existing.Name] = true
	}
	for _, existing := range previous {
		seen[existing.Name] = true
	}
	if seen[c.Name] {
		return fmt.Errorf("%s.name: Duplicate value: %q: container name must be unique within a pod", field, c.Name)
	}

	if c.TargetContainerName != "" {
		targetOK := false
		for _, existing := range spec.Containers {
			if existing.Name == c.TargetContainerName {
				targetOK = true
				break
			}
		}
		if !targetOK {
			return fmt.Errorf("%s.targetContainerName: Not found: %q: targetContainerName must name a container in spec.containers", field, c.TargetContainerName)
		}
	}

	for _, forbidden := range []struct {
		name string
		set  bool
	}{
		{"ports", len(c.Ports) > 0},
		{"livenessProbe", c.LivenessProbe != nil},
		{"readinessProbe", c.ReadinessProbe != nil},
		{"startupProbe", c.StartupProbe != nil},
		{"lifecycle", c.Lifecycle != nil},
		{"resources", !reflect.DeepEqual(c.Resources, corev1.ResourceRequirements{})},
		{"resizePolicy", len(c.ResizePolicy) > 0},
		// RestartPolicyRules is the newer per-container restart rules field.
		// It is rejected for the same reason as restartPolicy.
		{"restartPolicy", c.RestartPolicy != nil || len(c.RestartPolicyRules) > 0},
	} {
		if forbidden.set {
			return fmt.Errorf("%s.%s: Forbidden: %s may not be set for ephemeral containers", field, forbidden.name, forbidden.name)
		}
	}
	for _, unsupported := range []struct {
		name string
		set  bool
	}{
		{"volumeMounts", len(c.VolumeMounts) > 0},
		{"volumeDevices", len(c.VolumeDevices) > 0},
		{"envFrom", len(c.EnvFrom) > 0},
	} {
		if unsupported.set {
			return fmt.Errorf("%s.%s: Forbidden: %s is not supported by q8s", field, unsupported.name, unsupported.name)
		}
	}
	for i, env := range c.Env {
		if env.ValueFrom != nil {
			return fmt.Errorf("%s.env[%d].valueFrom: Forbidden: env valueFrom is not supported by q8s", field, i)
		}
		if err := quadlet.ValidateEnvName(env.Name); err != nil {
			return fmt.Errorf("%s.env[%d]: %v", field, i, err)
		}
	}
	if c.HostCgroupNamespace != nil && *c.HostCgroupNamespace &&
		spec.HostUsers != nil && !*spec.HostUsers {
		return fmt.Errorf("%s.hostCgroupNamespace: Forbidden: must not be true when spec.hostUsers is false", field)
	}
	if c.HostCgroupNamespace != nil {
		return fmt.Errorf("%s.hostCgroupNamespace: Unsupported value: hostCgroupNamespace is not allowed for ephemeral containers", field)
	}
	if err := validateContainerRunAs("spec.securityContext", field, spec.SecurityContext, c.SecurityContext); err != nil {
		return err
	}
	if c.SecurityContext != nil {
		if c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			return fmt.Errorf("%s.securityContext.privileged: Forbidden: privileged is not supported by q8s for ephemeral containers", field)
		}
		if c.SecurityContext.CgroupOptions != nil {
			return fmt.Errorf("%s.securityContext.cgroupOptions: Unsupported value: cgroupOptions is not supported by q8s", field)
		}
		if err := quadlet.ValidateSeccompProfile(field+".securityContext.seccompProfile", c.SecurityContext.SeccompProfile); err != nil {
			return err
		}
		// kubectl debug's default "general" profile adds SYS_PTRACE so the
		// debugger can inspect the target's processes. That one is allowed;
		// any other added capability is refused.
		if caps := c.SecurityContext.Capabilities; caps != nil {
			for _, capability := range caps.Add {
				if !isSysPtrace(capability) {
					return fmt.Errorf("%s.securityContext.capabilities.add: Forbidden: only SYS_PTRACE may be added to an ephemeral container in q8s", field)
				}
			}
		}
		if c.SecurityContext.AllowPrivilegeEscalation != nil && *c.SecurityContext.AllowPrivilegeEscalation {
			return fmt.Errorf("%s.securityContext.allowPrivilegeEscalation: Forbidden: allowPrivilegeEscalation is not supported by q8s for ephemeral containers", field)
		}
		if err := quadlet.ValidateSELinuxOptions(field+".securityContext.seLinuxOptions", c.SecurityContext.SELinuxOptions); err != nil {
			return err
		}
	}
	if err := quadlet.ValidateImage(c.Image); err != nil {
		return fmt.Errorf("%s.image: %v", field, err)
	}
	if err := quadlet.ValidateCommandArgsEnv(corev1.Container{Command: c.Command, Args: c.Args, Env: c.Env}); err != nil {
		return fmt.Errorf("%s: %v", field, err)
	}
	if c.WorkingDir != "" {
		if err := quadlet.ValidateWorkingDir(c.WorkingDir); err != nil {
			return fmt.Errorf("%s.workingDir: %v", field, err)
		}
	}
	return nil
}

// ephemeralContainerExists reports whether container is one of pod's
// ephemeral containers.
func ephemeralContainerExists(pod *corev1.Pod, container string) bool {
	for _, c := range pod.Spec.EphemeralContainers {
		if c.Name == container {
			return true
		}
	}
	return false
}

// handlePodEphemeralContainers serves pods/<name>/ephemeralcontainers. The
// request and response body is the whole Pod, as in Kubernetes 1.23 and later.
func (s *Server) handlePodEphemeralContainers(w http.ResponseWriter, r *http.Request, ns, name string) {
	// A Job or CronJob run pod is derived from the journal and has no stored
	// object to patch. It answers 405 like its other writes.
	if s.rejectCronRunPodWrite(w, r, ns, name) {
		return
	}
	if s.rejectJobPodWrite(w, r, ns, name) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		pod, err := s.config.Store.GetPod(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if isTableRequest(r) {
			encodeTable(w, podsToTable([]*corev1.Pod{pod}, s.rv()))
			return
		}
		encode(w, pod, http.StatusOK)
	case http.MethodPatch, http.MethodPut:
		dry, ok := s.dryRunWrite(w, r)
		if !ok {
			return
		}
		release, ok := s.beginNamespacedWrite(w, ns, false)
		if !ok {
			return
		}
		defer release()
		unlock := s.lockObject("Pod", ns, name)
		defer unlock()

		stored, err := s.config.Store.GetPod(ns, name)
		if err != nil {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", err.Error())
			return
		}
		if s.rejectServiceAccountEscalation(w, r, "pods", ns, name, &stored.Spec, "add ephemeral containers to a pod that runs as ServiceAccount") {
			return
		}

		var requested []corev1.EphemeralContainer
		if r.Method == http.MethodPatch {
			requested, err = s.patchedEphemeralContainers(w, r, stored)
			if err != nil {
				return
			}
		} else {
			body, ok := s.readBody(w, r)
			if !ok {
				return
			}
			var pod corev1.Pod
			if !s.decodeChecked(w, r, body, &pod) {
				return
			}
			pod.APIVersion = "v1"
			pod.Kind = "Pod"
			if !s.objectIdentityMatchesURL(w, &pod, ns, name) {
				return
			}
			requested = pod.Spec.EphemeralContainers
		}

		if err := validateEphemeralContainersUpdate(stored.Spec.EphemeralContainers, requested, &stored.Spec); err != nil {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
			return
		}

		updated := stored.DeepCopy()
		updated.Spec.EphemeralContainers = requested
		if dry {
			s.dryRunUpdated(updated, stored)
			encode(w, updated, http.StatusOK)
			return
		}
		if len(requested) == len(stored.Spec.EphemeralContainers) {
			// The list is unchanged. Kubernetes still accepts the update.
			saved, err := s.config.Store.UpdatePod(updated)
			if err != nil {
				s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
				return
			}
			encode(w, saved, http.StatusOK)
			return
		}

		// Resolve every new target before storing anything: a stopped pod or
		// target is a 422 and leaves the store untouched.
		newEntries := requested[len(stored.Spec.EphemeralContainers):]
		targetPIDs := make([]int, len(newEntries))
		for i, c := range newEntries {
			pid, err := s.ephemeralTargetPID(r.Context(), updated, c.TargetContainerName)
			if err != nil {
				s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
				return
			}
			targetPIDs[i] = pid
		}

		saved, err := s.config.Store.UpdatePod(updated)
		if err != nil {
			s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
			return
		}
		started := make([]string, 0, len(newEntries))
		states := make(map[string]store.ContainerSyncState, len(newEntries))
		for i, c := range newEntries {
			if err := s.startEphemeralContainer(saved, c, targetPIDs[i]); err != nil {
				s.rollbackEphemeralContainers(w, saved, stored.Spec.EphemeralContainers, started, err)
				return
			}
			started = append(started, ephemeralContainerName(saved, c.Name))
			states[c.Name] = store.ContainerSyncState{
				Phase:     corev1.PodRunning,
				StartedAt: time.Now(),
				Seen:      true,
			}
		}
		// Set the status immediately so kubectl's watch sees the running
		// container without waiting for the next sync tick.
		s.config.Store.UpdatePodEphemeralContainerStatuses(saved.Namespace, saved.Name, states)
		reply, err := s.config.Store.GetPod(saved.Namespace, saved.Name)
		if err != nil {
			reply = saved
		}
		encode(w, reply, http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// patchedEphemeralContainers applies a merge, strategic merge or JSON patch to
// the stored Pod and returns the resulting spec.ephemeralContainers. Only that
// field is used; every other change in the patch is ignored, as in Kubernetes.
func (s *Server) patchedEphemeralContainers(w http.ResponseWriter, r *http.Request, stored *corev1.Pod) ([]corev1.EphemeralContainer, error) {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil, fmt.Errorf("read body")
	}
	existing, _ := json.Marshal(stored)
	var base map[string]interface{}
	if err := json.Unmarshal(existing, &base); err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
		return nil, err
	}
	if isJSONPatch(r) {
		var ops []map[string]interface{}
		if err := json.Unmarshal(body, &ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, err
		}
		if err := applyJSONPatch(base, ops); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, err
		}
	} else {
		var overlay map[string]interface{}
		if err := json.Unmarshal(body, &overlay); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return nil, err
		}
		applyPatchOverlay(r, base, overlay)
	}
	merged, _ := json.Marshal(base)
	var patched corev1.Pod
	if !s.decodeChecked(w, r, merged, &patched) {
		return nil, fmt.Errorf("decode checked failed")
	}
	return patched.Spec.EphemeralContainers, nil
}

// startEphemeralContainer runs one debug container with podman run -d, never
// through a quadlet unit and never with --rm. A failure is returned so the
// handler can roll the spec back.
func (s *Server) startEphemeralContainer(pod *corev1.Pod, c corev1.EphemeralContainer, targetPID int) error {
	identity, err := quadlet.ResolveContainerIdentity(&pod.Spec, c.SecurityContext)
	if err != nil {
		return err
	}
	opts := ephemeralRunOptions{
		PodmanName:      ephemeralContainerName(pod, c.Name),
		Container:       c,
		Labels:          ephemeralContainerLabels(pod, c.Name),
		PodShape:        quadlet.IsPodShape(&pod.Spec),
		TargetContainer: ephemeralTargetContainer(pod, c.TargetContainerName),
		JoinPID:         c.TargetContainerName != "",
		UseUserNS:       !quadlet.IsPodShape(&pod.Spec) && quadlet.PodUsesUserNS(pod.Spec),
		SELinuxOptions:  ephemeralSELinuxOptions(pod.Spec, c),
		Identity:        identity,
	}
	if opts.PodShape {
		opts.PodmanPodName = names.Host(names.KindPod, pod.Namespace, pod.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := podmanCommand(ctx, ephemeralPodmanRunArgs(opts)...); err != nil {
		return err
	}
	return nil
}

// rollbackEphemeralContainers restores the stored ephemeral container list and
// removes any debug container that was already started, so a failed start does
// not leave a half-applied update behind.
func (s *Server) rollbackEphemeralContainers(w http.ResponseWriter, pod *corev1.Pod, old []corev1.EphemeralContainer, started []string, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, name := range started {
		_, _ = podmanCommand(ctx, "rm", "-f", name)
	}
	reverted := pod.DeepCopy()
	reverted.Spec.EphemeralContainers = append([]corev1.EphemeralContainer(nil), old...)
	if _, err := s.config.Store.UpdatePod(reverted); err != nil {
		fmt.Printf("rollback ephemeral containers of %s/%s: %v\n", pod.Namespace, pod.Name, err)
	}
	s.respondStatus(w, http.StatusInternalServerError, "InternalError", "starting ephemeral container: %v", cause)
}

// ephemeralRemoveArgs is the pure argv for removing every ephemeral container
// of one pod by label. It never names another container: the pod namespace,
// pod name and the ephemeral label all have to match.
func ephemeralRemoveArgs(ns, podName string) []string {
	return []string{"rm", "-f",
		"--filter", "label=io.kubernetes.pod.namespace=" + ns,
		"--filter", "label=io.kubernetes.pod.name=" + podName,
		"--filter", "label=" + ephemeralContainerLabel,
	}
}

// ephemeralNamespaceRemoveArgs is ephemeralRemoveArgs for every ephemeral
// container in a namespace.
func ephemeralNamespaceRemoveArgs(ns string) []string {
	return []string{"rm", "-f",
		"--filter", "label=io.kubernetes.pod.namespace=" + ns,
		"--filter", "label=" + ephemeralContainerLabel,
	}
}

// removeEphemeralContainers removes a pod's debug containers. It is best
// effort: the pod is already going away, and a leftover is reported by
// q8s doctor.
func (s *Server) removeEphemeralContainers(ns, podName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := podmanCommand(ctx, ephemeralRemoveArgs(ns, podName)...); err != nil {
		fmt.Printf("remove ephemeral containers of %s/%s: %v\n", ns, podName, err)
	}
}

// removeNamespaceEphemeralContainers removes every debug container in a
// namespace, including replicas that have no stored pod left.
func (s *Server) removeNamespaceEphemeralContainers(ns string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := podmanCommand(ctx, ephemeralNamespaceRemoveArgs(ns)...); err != nil {
		fmt.Printf("remove ephemeral containers of namespace %s: %v\n", ns, err)
	}
}
