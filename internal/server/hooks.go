package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/systemd"
)

// hookSocketName is the socket systemd activates as the hook listener and that
// `q8s serve` creates when it runs without socket activation.
const hookSocketName = "hook.sock"

// hookTimeout bounds one pre or post hook round trip. The helper waits at most
// this long for the server, and the server uses the same bound for a peer.
// Lifecycle hooks have their own bounds: postStart gets two minutes, preStop
// gets the pod's terminationGracePeriodSeconds.
const hookTimeout = 30 * time.Second

const (
	hookPhasePre       = "pre"
	hookPhasePost      = "post"
	hookPhasePreStop   = "prestop"
	hookPhasePostStart = "poststart"
)

// hookPostStartTimeout is Kubernetes' timeout for a postStart hook.
const hookPostStartTimeout = 2 * time.Minute

// hookDeadlineMargin is added to a phase's action timeout for the connection
// deadline, so the helper receives the FAIL answer before the server closes.
const hookDeadlineMargin = 15 * time.Second

// ErrHookUnreachable reports that q8s could not be reached through the hook
// socket at all. `q8s hook pre` treats it as a failure; `q8s hook post` only
// warns, because a unit that already started has nothing left to lose.
var ErrHookUnreachable = errors.New("q8s hook socket is unreachable")

// HookFailure is the FAIL answer of the hook server. Its Reason is the text the
// helper writes to stderr and the journal.
type HookFailure struct {
	Reason string
}

func (e *HookFailure) Error() string {
	if e.Reason == "" {
		return "hook failed"
	}
	return e.Reason
}

// HookCgroupResolver resolves the cgroup of the process that connected to the
// hook socket. It is injectable so the hook tests do not need /proc.
type HookCgroupResolver interface {
	CgroupForPID(pid int) (string, error)
}

// procCgroupResolver is the production resolver: the kernel's pid plus the
// process's cgroup membership.
type procCgroupResolver struct{}

func (procCgroupResolver) CgroupForPID(pid int) (string, error) {
	content, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", fmt.Errorf("read cgroup of pid %d: %w", pid, err)
	}
	return string(content), nil
}

func (s *Server) hookCgroupResolver() HookCgroupResolver {
	if s.config.HookPeers != nil {
		return s.config.HookPeers
	}
	return procCgroupResolver{}
}

// ServeHookSocket creates dir, removes a stale socket, listens on
// <dir>/hook.sock with mode 0600 and serves hook requests until ctx is done.
func (s *Server) ServeHookSocket(ctx context.Context, dir string) error {
	if dir == "" {
		return fmt.Errorf("hook socket directory is required")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create hook directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return fmt.Errorf("chmod hook directory %s: %w", dir, err)
	}
	socketPath := filepath.Join(dir, hookSocketName)
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale hook socket %s: %w", socketPath, err)
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen on hook socket %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		ln.Close()
		os.Remove(socketPath)
		return fmt.Errorf("chmod hook socket %s: %w", socketPath, err)
	}
	fmt.Printf("hook socket: listening on %s\n", socketPath)
	return s.serveHook(ctx, ln, socketPath, true)
}

// ServeHookListener serves a listener that systemd created and passed through
// socket activation. The socket file mode is set here as well, so the hook
// socket is never world-connectable even when the socket unit did not set a
// SocketMode= for it.
func (s *Server) ServeHookListener(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("hook listener is required")
	}
	addr, ok := ln.Addr().(*net.UnixAddr)
	if !ok {
		ln.Close()
		return fmt.Errorf("hook listener must be a unix socket, got %s", ln.Addr())
	}
	socketPath := addr.Name
	if err := os.Chmod(socketPath, 0600); err != nil {
		ln.Close()
		return fmt.Errorf("chmod hook socket %s: %w", socketPath, err)
	}
	fmt.Printf("hook socket: listening on %s (socket activation)\n", ln.Addr())
	return s.serveHook(ctx, ln, socketPath, false)
}

// serveHook accepts one connection at a time in its own goroutine. Closing the
// listener unblocks Accept when ctx is cancelled; remove is false for a
// socket systemd owns.
func (s *Server) serveHook(ctx context.Context, ln net.Listener, socketPath string, remove bool) error {
	done := make(chan struct{})
	defer close(done)
	defer func() {
		ln.Close()
		if remove && socketPath != "" {
			os.Remove(socketPath)
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			ln.Close()
		case <-done:
		}
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept on hook socket: %w", err)
		}
		go s.handleHookConn(conn)
	}
}

// handleHookConn serves one line request and closes the connection. The
// protocol is deliberately tiny: "HOOK pre\n" or "HOOK post\n" is answered with
// OK or FAIL <reason>. No argument from the manifest reaches this socket, and
// the caller is identified by SO_PEERCRED and its cgroup.
func (s *Server) handleHookConn(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(hookTimeout)); err != nil {
		return
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil && line == "" {
		return
	}
	phase, ok := parseHookRequest(line)
	if !ok {
		writeHookFailure(conn, "invalid hook request")
		return
	}
	pid, err := peerPID(conn)
	if err != nil {
		writeHookFailure(conn, err.Error())
		return
	}
	cgroup, err := s.hookCgroupResolver().CgroupForPID(pid)
	if err != nil {
		writeHookFailure(conn, fmt.Sprintf("identify caller: %v", err))
		return
	}
	unit, err := unitNameFromCgroup(cgroup)
	if err != nil {
		fmt.Printf("hook %s: refused pid %d: %v\n", phase, pid, err)
		writeHookFailure(conn, err.Error())
		return
	}
	target, err := s.hookTargetForUnit(unit)
	if err != nil {
		fmt.Printf("hook %s: refused unit %s: %v\n", phase, unit, err)
		writeHookFailure(conn, err.Error())
		return
	}
	if err := conn.SetDeadline(time.Now().Add(hookPhaseTimeout(phase, target) + hookDeadlineMargin)); err != nil {
		return
	}
	if err := s.runHookActions(phase, target); err != nil {
		reason := err.Error()
		if phase == hookPhasePreStop || phase == hookPhasePostStart {
			reason = shortHookReason(reason)
		}
		fmt.Printf("hook %s: %s/%s: %v\n", phase, target.Namespace, target.Name, err)
		writeHookFailure(conn, reason)
		return
	}
	fmt.Fprintf(conn, "OK\n")
}

// parseHookRequest accepts exactly the documented one-line request.
func parseHookRequest(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) != 2 || fields[0] != "HOOK" {
		return "", false
	}
	switch fields[1] {
	case hookPhasePre, hookPhasePost, hookPhasePreStop, hookPhasePostStart:
		return fields[1], true
	default:
		return "", false
	}
}

// writeHookFailure answers FAIL with a single line. The reason comes from
// errors q8s built itself, but the control characters are removed anyway so a
// failing podman command cannot inject a second protocol line.
func writeHookFailure(conn net.Conn, reason string) {
	reason = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == 0 {
			return ' '
		}
		return r
	}, reason))
	if reason == "" {
		reason = "hook failed"
	}
	fmt.Fprintf(conn, "FAIL %s\n", reason)
}

// unitNameFromCgroup returns the systemd unit that owns the process described
// by cgroup content. ExecStartPre and ExecStartPost run in the unit's own
// cgroup, so the last path element is the unit name. A libpod scope means the
// caller is inside a container and is always refused: a container must not be
// able to trigger host actions through this socket.
func unitNameFromCgroup(content string) (string, error) {
	lastElement := ""
	for _, line := range strings.Split(content, "\n") {
		path, ok := cgroupPathFromLine(line)
		if !ok {
			continue
		}
		trimmed := strings.Trim(path, "/")
		if trimmed == "" {
			continue
		}
		elements := strings.Split(trimmed, "/")
		for _, element := range elements {
			// Podman names its own scopes libpod-<id> and its payload
			// cgroups libpod-payload-<id>. A q8s unit name always starts
			// with its namespace and an underscore, so it can never look
			// like one of these.
			if strings.HasPrefix(element, "libpod-") {
				return "", fmt.Errorf("caller is a container process (libpod scope)")
			}
		}
		// A unit with Delegate=yes (podman's quadlet units) runs its
		// ExecStartPre/ExecStartPost processes in the "<unit>/.control"
		// sub-cgroup; the unit is the element above it.
		if len(elements) > 1 && elements[len(elements)-1] == ".control" {
			elements = elements[:len(elements)-1]
		}
		last := elements[len(elements)-1]
		if strings.HasSuffix(last, ".service") {
			if strings.ContainsAny(last, " \t") {
				return "", fmt.Errorf("caller cgroup names an invalid unit")
			}
			return last, nil
		}
		if last != "" {
			lastElement = last
		}
	}
	if lastElement != "" {
		return "", fmt.Errorf("caller cgroup element %q is not a .service unit", lastElement)
	}
	return "", fmt.Errorf("caller cgroup does not name a systemd unit")
}

// cgroupPathFromLine extracts the path from a cgroup v1 or v2 line. On cgroup
// v2 the line is "0::/path"; on v1 it is "<id>:<controllers>:/path".
func cgroupPathFromLine(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	if index := strings.Index(line, "::"); index >= 0 {
		return line[index+2:], true
	}
	index := strings.Index(line, ":")
	if index < 0 {
		return "", false
	}
	rest := line[index+1:]
	if next := strings.Index(rest, ":"); next >= 0 {
		return rest[next+1:], true
	}
	return "", false
}

// hookTarget is the stored object a unit belongs to, plus the container the
// unit runs. Constructing it through the store is also the object-exists check:
// a unit whose object was deleted is refused.
type hookTarget struct {
	Object    names.Kind
	Namespace string
	Name      string
	Container string
	Pod       *corev1.Pod
	// UID is the UID of the stored object, used for the events a failing
	// lifecycle hook records.
	UID types.UID
	// emptyDirOwner overrides the emptyDir volume owner component for the Job
	// and CronJob shapes; empty derives it from the pod.
	emptyDirOwner string
}

func (t hookTarget) spec() *corev1.PodSpec {
	return &t.Pod.Spec
}

// hookTargetForUnit maps a generated container service unit to its live object.
// A compacted (very long) name cannot be decoded by names.ReverseUnit, so the
// store is scanned for the object that renders exactly this unit before the
// name is refused.
func (s *Server) hookTargetForUnit(unit string) (hookTarget, error) {
	if ref, ok := names.ReverseUnit(unit); ok {
		return s.hookTargetForRef(ref)
	}
	if s.config.Store != nil {
		if ref, ok := s.hookRefFromStoreNames(unit); ok {
			return s.hookTargetForRef(ref)
		}
	}
	return hookTarget{}, fmt.Errorf("unit %q is not a q8s generated container unit", unit)
}

// hookRefFromStoreNames finds the stored object whose generated container unit
// name is exactly unit. It is the fallback for compacted names, which lose the
// original tuple and therefore cannot be parsed back.
func (s *Server) hookRefFromStoreNames(unit string) (names.UnitRef, bool) {
	for _, pod := range s.config.Store.AllPods() {
		if container, ok := podUnitContainer(pod, unit); ok {
			return names.UnitRef{Object: names.KindPod, Namespace: pod.Namespace, Name: pod.Name, Container: container}, true
		}
	}
	for _, job := range s.config.Store.AllJobs() {
		if container, ok := jobUnitContainer(job, unit); ok {
			return names.UnitRef{Object: names.KindJob, Namespace: job.Namespace, Name: job.Name, Container: container}, true
		}
	}
	for _, cj := range s.config.Store.AllCronJobs() {
		if container, ok := cronJobUnitContainer(cj, unit); ok {
			return names.UnitRef{Object: names.KindCronJob, Namespace: cj.Namespace, Name: cj.Name, Container: container}, true
		}
	}
	return names.UnitRef{}, false
}

func podUnitContainer(pod *corev1.Pod, unit string) (string, bool) {
	if quadlet.IsPodShape(&pod.Spec) {
		for _, c := range quadlet.AllContainers(&pod.Spec) {
			if names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, c.Name) == unit {
				return c.Name, true
			}
		}
		return "", false
	}
	return "", names.Host(names.KindPodService, pod.Namespace, pod.Name) == unit
}

func jobUnitContainer(job *batchv1.Job, unit string) (string, bool) {
	spec := job.Spec.Template.Spec
	if names.Host(names.KindJobService, job.Namespace, job.Name) == unit {
		return "", true
	}
	if quadlet.IsPodShape(&spec) {
		for _, c := range spec.InitContainers {
			if names.Host(names.KindJobPodContainerService, job.Namespace, job.Name, c.Name) == unit {
				return c.Name, true
			}
		}
	}
	return "", false
}

func cronJobUnitContainer(cj *batchv1.CronJob, unit string) (string, bool) {
	spec := cj.Spec.JobTemplate.Spec.Template.Spec
	if names.Host(names.KindCronJobService, cj.Namespace, cj.Name) == unit {
		return "", true
	}
	if quadlet.IsPodShape(&spec) {
		for _, c := range spec.InitContainers {
			if names.Host(names.KindCronJobPodContainerService, cj.Namespace, cj.Name, c.Name) == unit {
				return c.Name, true
			}
		}
	}
	return "", false
}

func (s *Server) hookTargetForRef(ref names.UnitRef) (hookTarget, error) {
	if s.config.Store == nil {
		return hookTarget{}, fmt.Errorf("hook store is not configured")
	}
	switch ref.Object {
	case names.KindPod:
		pod, err := s.config.Store.GetPod(ref.Namespace, ref.Name)
		if err != nil {
			return hookTarget{}, fmt.Errorf("pod %s/%s not found", ref.Namespace, ref.Name)
		}
		return hookTarget{Object: ref.Object, Namespace: ref.Namespace, Name: ref.Name, Container: ref.Container, Pod: pod, UID: pod.UID}, nil
	case names.KindJob:
		job, err := s.config.Store.GetJob(ref.Namespace, ref.Name)
		if err != nil {
			return hookTarget{}, fmt.Errorf("job %s/%s not found", ref.Namespace, ref.Name)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: job.Name, Namespace: job.Namespace},
			Spec:       job.Spec.Template.Spec,
		}
		return hookTarget{Object: ref.Object, Namespace: ref.Namespace, Name: ref.Name, Container: ref.Container, Pod: pod, UID: job.UID, emptyDirOwner: job.Name}, nil
	case names.KindCronJob:
		cj, err := s.config.Store.GetCronJob(ref.Namespace, ref.Name)
		if err != nil {
			return hookTarget{}, fmt.Errorf("cronjob %s/%s not found", ref.Namespace, ref.Name)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: cj.Name, Namespace: cj.Namespace},
			Spec:       cj.Spec.JobTemplate.Spec.Template.Spec,
		}
		return hookTarget{Object: ref.Object, Namespace: ref.Namespace, Name: ref.Name, Container: ref.Container, Pod: pod, UID: cj.UID, emptyDirOwner: cj.Name}, nil
	default:
		return hookTarget{}, fmt.Errorf("object kind %q is not supported", ref.Object)
	}
}

// hookAction is one host action a phase runs for a target. A required action
// that fails fails the unit start; a best-effort action only logs.
type hookAction struct {
	name     string
	required bool
	run      func(context.Context, hookTarget) error
}

// hookActions returns the actions registered for a phase. Before a container
// starts it creates named-volume subPath directories (a required action);
// after it starts it refreshes the namespace's Service data plane (best
// effort, because a running unit must never be failed by its post hook).
func (s *Server) hookActions(phase string) []hookAction {
	switch phase {
	case hookPhasePre:
		return []hookAction{{
			name:     "fs-group-empty-dirs",
			required: true,
			run:      s.ensureFSGroupEmptyDirVolumes,
		}, {
			name:     "empty-dir-modes",
			required: true,
			run:      s.ensureEmptyDirModes,
		}, {
			name:     "named-volume-subpaths",
			required: true,
			run:      s.ensureNamedVolumeSubPathDirs,
		}, {
			name:     "fs-group",
			required: true,
			run:      s.ensureVolumeFSGroups,
		}, {
			name:     "hostpath-create",
			required: true,
			run:      ensureHostPathVolumes,
		}}
	case hookPhasePost:
		return []hookAction{{
			name:     "service-network",
			required: false,
			run:      s.applyServiceNetworkForHook,
		}}
	case hookPhasePreStop, hookPhasePostStart:
		return []hookAction{{
			name:     "lifecycle-" + phase,
			required: true,
			run:      s.runLifecycleHook(phase),
		}}
	default:
		return nil
	}
}

// applyServiceNetworkForHook is the post-hook Service data-plane refresh for
// the pod's namespace. It only schedules the apply (debounced, in the
// background) and returns at once: ExecStartPost keeps the unit in
// "activating", and a unit stopped or restarted in that state skips ExecStop
// (podman stop) and waits for the container to die from SIGTERM, up to the
// stop timeout. A slow apply there made a pod patched right after it was
// created restart only after that timeout.
func (s *Server) applyServiceNetworkForHook(ctx context.Context, target hookTarget) error {
	s.serviceNetworkChanged(target.Namespace)
	return nil
}

func (s *Server) runHookActions(phase string, target hookTarget) error {
	for _, action := range s.hookActions(phase) {
		ctx, cancel := context.WithTimeout(context.Background(), hookPhaseTimeout(phase, target))
		err := action.run(ctx, target)
		cancel()
		if err == nil {
			continue
		}
		if action.required {
			return fmt.Errorf("action %s: %w", action.name, err)
		}
		fmt.Printf("hook %s: %s/%s: action %s (best effort): %v\n", phase, target.Namespace, target.Name, action.name, err)
	}
	return nil
}

// hookPhaseTimeout is the time one phase may take. A preStop hook is bounded
// by the pod's terminationGracePeriodSeconds, the same value that sets the
// unit's stop budget; a postStart hook gets Kubernetes' two minutes.
func hookPhaseTimeout(phase string, target hookTarget) time.Duration {
	switch phase {
	case hookPhasePreStop:
		return time.Duration(quadlet.TerminationGracePeriodSeconds(target.spec())) * time.Second
	case hookPhasePostStart:
		return hookPostStartTimeout
	default:
		return hookTimeout
	}
}

// runLifecycleHook executes the lifecycle handler of the target container. A
// container without the hook answers OK at once, so a stale unit line cannot
// break a pod whose spec no longer has the hook. A failure is recorded as a
// Kubernetes-style Warning event on the object before it is returned.
func (s *Server) runLifecycleHook(phase string) func(context.Context, hookTarget) error {
	return func(ctx context.Context, target hookTarget) error {
		c, err := target.containerSpec()
		if err != nil {
			return err
		}
		var hook *corev1.LifecycleHandler
		if c.Lifecycle != nil {
			if phase == hookPhasePreStop {
				hook = c.Lifecycle.PreStop
			} else {
				hook = c.Lifecycle.PostStart
			}
		}
		if hook == nil {
			return nil
		}
		name, err := target.podmanContainerName(c)
		if err != nil {
			return err
		}
		// systemd runs ExecStop also after the main process exited on its
		// own. Kubernetes runs preStop only for a container it terminates,
		// so a crashed or finished container gets no hook and no event.
		if phase == hookPhasePreStop && !s.lifecycleContainerRunning(ctx, name) {
			return nil
		}
		if err := s.executeLifecycleHook(ctx, phase, c, name, hook); err != nil {
			s.recordLifecycleHookFailure(target, phase, err)
			return err
		}
		return nil
	}
}

// executeLifecycleHook runs one lifecycle handler. exec and httpGet run
// through podman exec with an argv and no shell; sleep runs on the server and
// is bounded by the phase context.
func (s *Server) executeLifecycleHook(ctx context.Context, phase string, c corev1.Container, containerName string, hook *corev1.LifecycleHandler) error {
	if hook.TCPSocket != nil {
		return fmt.Errorf("%s: tcpSocket lifecycle hooks are not supported by q8s", lifecycleKind(phase))
	}
	switch {
	case hook.Exec != nil:
		if len(hook.Exec.Command) == 0 {
			return fmt.Errorf("%s: exec hook has an empty command", lifecycleKind(phase))
		}
		args := append([]string{"exec", containerName}, hook.Exec.Command...)
		if _, err := s.hookPodman(ctx, args...); err != nil {
			return fmt.Errorf("exec hook: %w", err)
		}
		return nil
	case hook.HTTPGet != nil:
		argv, err := quadlet.HTTPGetArgv(c, lifecycleKind(phase), hook.HTTPGet)
		if err != nil {
			return err
		}
		args := append([]string{"exec", containerName}, argv...)
		if _, err := s.hookPodman(ctx, args...); err != nil {
			return fmt.Errorf("httpGet hook: %w", err)
		}
		return nil
	case hook.Sleep != nil:
		return sleepHook(ctx, hook.Sleep.Seconds)
	default:
		return fmt.Errorf("%s: lifecycle hook has no action (exec, httpGet or sleep)", lifecycleKind(phase))
	}
}

func lifecycleKind(phase string) string {
	if phase == hookPhasePreStop {
		return "preStop"
	}
	return "postStart"
}

// sleepHook is the server-side sleep lifecycle action. It returns as soon as
// the phase context ends, so a preStop sleep never outlives the grace period.
func sleepHook(ctx context.Context, seconds int64) error {
	if seconds <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("sleep: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// containerSpec resolves the container the target unit runs. The single
// container shapes (a bare Pod, a Job, a CronJob) render with an empty
// container component in the unit name, so an empty target container means
// the only app container.
func (t hookTarget) containerSpec() (corev1.Container, error) {
	spec := t.spec()
	if spec == nil {
		return corev1.Container{}, fmt.Errorf("pod %s/%s has no spec", t.Namespace, t.Name)
	}
	for _, c := range quadlet.AllContainers(spec) {
		if c.Name == t.Container {
			return c, nil
		}
	}
	if t.Container == "" && len(spec.Containers) == 1 {
		return spec.Containers[0], nil
	}
	return corev1.Container{}, fmt.Errorf("container %q not found in pod %s/%s", t.Container, t.Namespace, t.Name)
}

// podmanContainerName is the ContainerName= q8s renders for the target unit.
// It follows the same naming the generator and the exec path use: a standalone
// Pod, Job or CronJob keeps its single-container name, a pod member carries the
// container component and a Job or CronJob pod member uses its own base.
func (t hookTarget) podmanContainerName(c corev1.Container) (string, error) {
	switch t.Object {
	case names.KindPod:
		if quadlet.IsPodShape(t.spec()) {
			return names.Host(names.KindPodContainer, t.Namespace, t.Name, c.Name), nil
		}
		return names.Host(names.KindPodContainer, t.Namespace, t.Name, ""), nil
	case names.KindJob:
		if t.Container != "" {
			return names.Host(names.KindJobPodContainer, t.Namespace, t.Name, c.Name), nil
		}
		return names.Host(names.KindJob, t.Namespace, t.Name), nil
	case names.KindCronJob:
		if t.Container != "" {
			return names.Host(names.KindCronJobPodContainer, t.Namespace, t.Name, c.Name), nil
		}
		return names.Host(names.KindCronJob, t.Namespace, t.Name), nil
	default:
		return "", fmt.Errorf("object kind %q is not supported", t.Object)
	}
}

// recordLifecycleHookFailure records the Warning event Kubernetes records for
// a failed lifecycle hook. The pod is the involved object for a Pod or a
// Deployment replica; a Job or CronJob has no stored run Pod, so the event goes
// on that object, like q8s's other Job and CronJob events.
func (s *Server) recordLifecycleHookFailure(target hookTarget, phase string, err error) {
	if s.config.Store == nil {
		return
	}
	reason := shortHookReason(err.Error())
	eventReason := "FailedPostStartHook"
	message := "PostStartHookError: " + reason
	if phase == hookPhasePreStop {
		eventReason = "FailedPreStopHook"
		message = "PreStopHookError: " + reason
	}
	s.config.Store.RecordEvent(target.eventKind(), target.Namespace, target.Name, target.UID,
		corev1.EventTypeWarning, eventReason, message)
}

func (t hookTarget) eventKind() string {
	switch t.Object {
	case names.KindJob:
		return "Job"
	case names.KindCronJob:
		return "CronJob"
	default:
		return "Pod"
	}
}

// shortHookReason makes an error text safe for one protocol line and one event
// message. The reason comes from errors q8s built itself, but podman output is
// included, so control characters are folded and the text is capped.
func shortHookReason(reason string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	const maxLen = 240
	if runes := []rune(reason); len(runes) > maxLen {
		reason = strings.TrimSpace(string(runes[:maxLen-3])) + "..."
	}
	if reason == "" {
		return "hook failed"
	}
	return reason
}

// ensureHostPathVolumes creates what a hostPath volume of type
// DirectoryOrCreate or FileOrCreate asks for, as the kubelet does before a
// container starts: an empty directory (0755) or an empty file (0644, its
// parent directory created too) when nothing exists at the path. Only volumes
// the unit's container mounts are handled. It runs on every start, so a path
// on a tmpfs such as /run is recreated after a reboot.
func ensureHostPathVolumes(_ context.Context, target hookTarget) error {
	if target.Pod == nil {
		return nil
	}
	mounted := map[string]bool{}
	for _, c := range quadlet.AllContainers(target.spec()) {
		if c.Name != target.Container {
			continue
		}
		for _, m := range c.VolumeMounts {
			mounted[m.Name] = true
		}
	}
	for _, vol := range target.spec().Volumes {
		if vol.HostPath == nil || vol.HostPath.Type == nil || !mounted[vol.Name] {
			continue
		}
		path := vol.HostPath.Path
		switch *vol.HostPath.Type {
		case corev1.HostPathDirectoryOrCreate:
			if err := os.MkdirAll(path, 0o755); err != nil {
				return fmt.Errorf("hostPath %s: %v", path, err)
			}
		case corev1.HostPathFileOrCreate:
			if _, err := os.Stat(path); err == nil {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return fmt.Errorf("hostPath %s: %v", path, err)
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return fmt.Errorf("hostPath %s: %v", path, err)
			}
			_ = f.Close()
		}
	}
	return nil
}

// ensureNamedVolumeSubPathDirs creates the subPath directories of every
// named-volume mount of the unit's container. This is the work the old
// ExecStartPre=/bin/sh line did, without a shell or a manifest value in unit
// text.
func (s *Server) ensureNamedVolumeSubPathDirs(ctx context.Context, target hookTarget) error {
	pvcMap := s.podPVCMap(target.Namespace, *target.spec())
	mounts, err := quadlet.NamedVolumeSubPaths(target.Pod, target.Container, pvcMap, target.emptyDirOwner)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if err := s.ensureNamedVolumeSubPath(ctx, mount.Volume, mount.SubPath); err != nil {
			return err
		}
	}
	return nil
}

// ensureEmptyDirModes applies the emptyDir.mode permission bits to each
// named Podman volume the unit's container mounts. An emptyDir volume has no
// .volume unit, so the pre hook creates the volume with --ignore, reads its
// mountpoint and sets the mode there before the container starts. Rootless
// the volume directory belongs to a mapped uid, so chmod runs through
// `podman unshare`, matching the subPath directory creation.
func (s *Server) ensureEmptyDirModes(ctx context.Context, target hookTarget) error {
	if target.Pod == nil {
		return nil
	}
	modes, err := quadlet.EmptyDirVolumeModes(target.Pod, target.Container, target.emptyDirOwner)
	if err != nil {
		return err
	}
	for _, mode := range modes {
		if err := s.ensureEmptyDirMode(ctx, mode.Volume, mode.Mode); err != nil {
			return err
		}
	}
	return nil
}

func emptyDirFileMode(mode int32) os.FileMode {
	perm := os.FileMode(mode & 0777)
	if mode&01000 != 0 {
		perm |= os.ModeSticky
	}
	return perm
}

func (s *Server) ensureEmptyDirMode(ctx context.Context, volume string, mode int32) error {
	if mode < 0 || mode > 01777 {
		return fmt.Errorf("volume %s emptyDir mode %d is out of range", volume, mode)
	}
	if _, err := s.hookPodman(ctx, "volume", "create", "--ignore", volume); err != nil {
		return fmt.Errorf("create volume %s: %w", volume, err)
	}
	out, err := s.hookPodman(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", volume)
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", volume, err)
	}
	mountpoint := strings.TrimSpace(string(out))
	if mountpoint == "" {
		return fmt.Errorf("volume %s has no mountpoint", volume)
	}
	if !filepath.IsAbs(mountpoint) {
		return fmt.Errorf("volume %s mountpoint %q is not absolute", volume, mountpoint)
	}
	if s.hookRootless() {
		if _, err := s.hookPodman(ctx, "unshare", "chmod", fmt.Sprintf("%04o", mode), mountpoint); err != nil {
			return fmt.Errorf("chmod volume %s to %04o: %w", volume, mode, err)
		}
		return nil
	}
	if err := os.Chmod(mountpoint, emptyDirFileMode(mode)); err != nil {
		return fmt.Errorf("chmod volume %s to %04o: %w", volume, mode, err)
	}
	return nil
}

// ensureNamedVolumeSubPath creates one directory inside a named Podman volume.
// The volume may not exist yet (an emptyDir is the normal case), so it is
// created with --ignore; its mountpoint is then read and the directory is
// created below it. Rootless volumes can be owned by a mapped uid, so the mkdir
// runs through `podman unshare`, matching the old shell behaviour.
func (s *Server) ensureNamedVolumeSubPath(ctx context.Context, volume, subPath string) error {
	if err := quadlet.ValidateNamedVolumeSubPath(subPath); err != nil {
		return fmt.Errorf("volume %s subPath %q %v", volume, subPath, err)
	}
	if _, err := s.hookPodman(ctx, "volume", "create", "--ignore", volume); err != nil {
		return fmt.Errorf("create volume %s: %w", volume, err)
	}
	out, err := s.hookPodman(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", volume)
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", volume, err)
	}
	mountpoint := strings.TrimSpace(string(out))
	if mountpoint == "" {
		return fmt.Errorf("volume %s has no mountpoint", volume)
	}
	if !filepath.IsAbs(mountpoint) {
		return fmt.Errorf("volume %s mountpoint %q is not absolute", volume, mountpoint)
	}
	dir := filepath.Join(mountpoint, subPath)
	rel, err := filepath.Rel(mountpoint, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("volume %s subPath %q escapes the volume", volume, subPath)
	}
	// A container can leave a symlink in its own volume; following it would
	// create directories outside the volume (as root on a rootful host), the
	// classic Kubernetes subPath escape. Refuse any existing component that
	// is a symlink. podman's own subpath mount resolves inside the volume.
	if err := refuseSymlinkComponents(mountpoint, subPath); err != nil {
		return fmt.Errorf("volume %s subPath %q: %w", volume, subPath, err)
	}
	if s.hookRootless() {
		if _, err := s.hookPodman(ctx, "unshare", "mkdir", "-p", dir); err != nil {
			return fmt.Errorf("create %s in volume %s: %w", subPath, volume, err)
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create %s in volume %s: %w", subPath, volume, err)
	}
	return nil
}

// refuseSymlinkComponents walks subPath below root and fails on the first
// existing component that is a symlink. It stops at the first component that
// does not exist yet (mkdir creates the rest). Components it cannot stat
// (rootless: owned by a mapped uid) are not followed either: the error is
// returned.
func refuseSymlinkComponents(root, subPath string) error {
	cur := root
	for _, part := range strings.Split(filepath.Clean(subPath), string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", strings.TrimPrefix(cur, root+string(filepath.Separator)))
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", strings.TrimPrefix(cur, root+string(filepath.Separator)))
		}
	}
	return nil
}

func (s *Server) hookRootless() bool {
	return s.config.Mode == systemd.ModeRootless
}

// hookPodman runs one podman command for a hook action. Tests replace it with
// HookPodman; production runs the real podman binary without a shell.
func (s *Server) hookPodman(ctx context.Context, args ...string) ([]byte, error) {
	if s.config.HookPodman != nil {
		return s.config.HookPodman(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, "podman", args...)
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return out, fmt.Errorf("podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return out, fmt.Errorf("podman %s: %w", strings.Join(args, " "), err)
}

// hookClientTimeout is the fixed client bound of a phase. preStop is the
// exception: its bound comes from the pod's grace period, which the client does
// not know.
func hookClientTimeout(phase string) (time.Duration, bool) {
	switch phase {
	case hookPhasePostStart:
		return hookPostStartTimeout + hookDeadlineMargin, true
	case hookPhasePreStop:
		return 0, false
	default:
		return hookTimeout, true
	}
}

// FetchHook is the client side of the hook socket, shared by `q8s hook` and
// the round-trip test. It sends one request line and returns nil on OK. A FAIL
// answer is a *HookFailure; a connection or deadline error wraps
// ErrHookUnreachable.
func FetchHook(socketPath, phase string) error {
	if socketPath == "" {
		return fmt.Errorf("%w: hook socket path is empty", ErrHookUnreachable)
	}
	switch phase {
	case hookPhasePre, hookPhasePost, hookPhasePreStop, hookPhasePostStart:
	default:
		return fmt.Errorf("invalid hook phase %q", phase)
	}
	conn, err := net.DialTimeout("unix", socketPath, hookTimeout)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHookUnreachable, err)
	}
	defer conn.Close()
	// A preStop hook may take the pod's terminationGracePeriodSeconds, which
	// the helper cannot know and which may be larger than any fixed client
	// bound. systemd's TimeoutStopSec (grace + 15) ends the helper instead, so
	// only the phases with a fixed bound set a client deadline here.
	if timeout, ok := hookClientTimeout(phase); ok {
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			return fmt.Errorf("%w: set hook socket deadline: %v", ErrHookUnreachable, err)
		}
	}
	if _, err := fmt.Fprintf(conn, "HOOK %s\n", phase); err != nil {
		return fmt.Errorf("%w: send hook request: %v", ErrHookUnreachable, err)
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("%w: read hook response: %v", ErrHookUnreachable, err)
	}
	answer := strings.TrimSpace(line)
	if answer == "OK" {
		return nil
	}
	if reason, ok := strings.CutPrefix(answer, "FAIL "); ok {
		return &HookFailure{Reason: strings.TrimSpace(reason)}
	}
	return fmt.Errorf("hook socket returned an unexpected answer %q", answer)
}

// lifecycleContainerRunning reports whether podman sees the container
// running. An inspect error (the container is gone) counts as not running.
func (s *Server) lifecycleContainerRunning(ctx context.Context, name string) bool {
	out, err := s.hookPodman(ctx, "container", "inspect", "--format", "{{.State.Running}}", name)
	return err == nil && strings.TrimSpace(string(out)) == "true"
}
