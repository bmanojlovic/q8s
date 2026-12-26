package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/quadlet"
)

// imagePullConditionType is the server-owned pod condition written while an
// image is being pulled or failed to pull. Its Reason and Message become the
// containers' waiting state, like configWaitConditionType.
const imagePullConditionType corev1.PodConditionType = "PodReadyToStartContainers"

const (
	imagePullReasonErrImagePull      = "ErrImagePull"
	imagePullReasonImagePullBackOff  = "ImagePullBackOff"
	imagePullReasonErrImageNeverPull = "ErrImageNeverPull"
	imagePullMaxErrorLength          = 512
	defaultImagePullInitialBackoff   = 10 * time.Second
	defaultImagePullMaximumBackoff   = 5 * time.Minute
)

// imageExists and pullImage are package vars so tests can replace them and
// never reach a real podman or registry.
var imageExists = func(ctx context.Context, ref string) (bool, error) {
	cmd := exec.CommandContext(ctx, "podman", "image", "exists", ref)
	cmd.Env = podmanEnv(os.Environ())
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// pullImage has no total timeout: only cancellation of ctx stops it. Removing
// NOTIFY_SOCKET keeps podman from treating itself as a systemd service and
// applying its own pull timeout.
var pullImage = func(ctx context.Context, ref string) error {
	cmd := exec.CommandContext(ctx, "podman", "pull", "--quiet", ref)
	cmd.Env = pullImageEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		if len(out) > 0 {
			return fmt.Errorf("podman pull %s: %w: %s", ref, err, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("podman pull %s: %w", ref, err)
	}
	return nil
}

func pullImageEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "NOTIFY_SOCKET" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// The kubelet backoff for a failed image pull. Both are package vars so tests
// can make them tiny.
var (
	imagePullInitialBackoff = defaultImagePullInitialBackoff
	imagePullMaxBackoff     = defaultImagePullMaximumBackoff
)

func imagePullBackoffDurations() (time.Duration, time.Duration) {
	initial := imagePullInitialBackoff
	maximum := imagePullMaxBackoff
	if initial <= 0 {
		initial = time.Nanosecond
	}
	if maximum < initial {
		maximum = initial
	}
	return initial, maximum
}

type imageRef struct {
	Ref    string
	Policy string
}

type imagePullTarget struct {
	key  string
	kind string
	ns   string
	name string
	uid  types.UID
}

type imagePullTask struct {
	key      string
	target   imagePullTarget
	refs     []imageRef
	refSet   string
	ctx      context.Context
	cancel   context.CancelFunc
	deferred func()
	finished chan struct{}
}

func imagePullPodKey(ns, name string) string {
	return "pod/" + ns + "/" + name
}

func imagePullJobKey(ns, name string) string {
	return "job/" + ns + "/" + name
}

func imagePullCronJobKey(ns, name string) string {
	return "cronjob/" + ns + "/" + name
}

func imagePullPolicyRank(policy string) int {
	switch policy {
	case "always":
		return 4
	case "newer":
		return 3
	case "missing", "":
		return 2
	case "never":
		return 1
	default:
		return 2
	}
}

func normalizeImagePullPolicy(policy string) string {
	switch policy {
	case "always", "newer", "missing", "never":
		return policy
	default:
		return "missing"
	}
}

// parseContainerImages extracts Image= and Pull= from the [Container] section
// of every rendered .container file. An absent Pull= means missing. Refs
// ending in .image or .build are image-build directives, not refs to pull, and
// are ignored. Duplicate refs keep the strongest policy:
// always > newer > missing > never.
func parseContainerImages(files map[string][]byte) []imageRef {
	names := make([]string, 0, len(files))
	for name := range files {
		if strings.HasSuffix(name, ".container") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var out []imageRef
	index := make(map[string]int)
	for _, name := range names {
		ref, policy, ok := parseContainerImageFile(files[name])
		if !ok || ref == "" || strings.HasSuffix(ref, ".image") || strings.HasSuffix(ref, ".build") {
			continue
		}
		if i, found := index[ref]; found {
			if imagePullPolicyRank(policy) > imagePullPolicyRank(out[i].Policy) {
				out[i].Policy = policy
			}
			continue
		}
		index[ref] = len(out)
		out = append(out, imageRef{Ref: ref, Policy: policy})
	}
	return out
}

func parseContainerImageFile(content []byte) (string, string, bool) {
	section := ""
	var image, pull string
	hasImage := false
	for _, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != "Container" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "Image":
			image = value
			hasImage = image != ""
		case "Pull":
			pull = normalizeImagePullPolicy(value)
		}
	}
	if !hasImage {
		return "", "", false
	}
	if pull == "" {
		pull = "missing"
	}
	return image, pull, true
}

// containerImageRefsForDeploy returns the refs a deploy path has to classify
// before writing files. A fresh deploy parses every rendered .container file;
// a restart only looks at container files whose content really differs from
// disk, ignoring metadata-only, host-alias-only and stop-timeout-only rewrites
// like writeQuadletFilesTrackedSplit does. An unchanged restart needs no pull.
func containerImageRefsForDeploy(files map[string][]byte, dir string, restart bool) []imageRef {
	if !restart {
		return parseContainerImages(files)
	}
	existing := readExistingQuadletFiles(dir, files)
	changed := make(map[string][]byte)
	for name, content := range files {
		if !strings.HasSuffix(name, ".container") {
			continue
		}
		if old, ok := existing[name]; ok {
			if sameTemplateHash(old, content) {
				continue
			}
			if quadlet.UserMetadataOnly(old, content) || quadlet.HostAliasesOnly(old, content) || quadlet.StopTimeoutOnly(old, content) {
				continue
			}
		}
		changed[name] = content
	}
	return parseContainerImages(changed)
}

func imageRefSet(refs []imageRef) string {
	seen := make(map[string]bool, len(refs))
	list := make([]string, 0, len(refs))
	for _, ref := range refs {
		if seen[ref.Ref] {
			continue
		}
		seen[ref.Ref] = true
		list = append(list, ref.Ref)
	}
	sort.Strings(list)
	return strings.Join(list, "\x00")
}

// classifyImagesForKey is classifyImages for one workload key. The "just
// pulled" set for the key is consumed here: refs a finished pull task just
// downloaded count as present for this one re-invocation, so a policy of
// always or newer does not pull in a loop.
func (s *Server) classifyImagesForKey(key string, refs []imageRef) (toPull []imageRef, neverMissing []imageRef) {
	var justPulled map[string]bool
	if key != "" {
		s.imagePullsMu.Lock()
		if pulled := s.imageJustPulled[key]; pulled != nil {
			justPulled = pulled
			delete(s.imageJustPulled, key)
		}
		s.imagePullsMu.Unlock()
	}
	ctx := context.Background()
	for _, ref := range refs {
		if justPulled[ref.Ref] {
			continue
		}
		switch ref.Policy {
		case "always", "newer":
			toPull = append(toPull, ref)
		case "never":
			exists, err := imageExists(ctx, ref.Ref)
			if err == nil && !exists {
				neverMissing = append(neverMissing, ref)
			}
		default: // missing
			exists, err := imageExists(ctx, ref.Ref)
			if err == nil && !exists {
				toPull = append(toPull, ref)
			}
		}
	}
	return toPull, neverMissing
}

// gateImagePull checks the rendered container images before a deploy writes
// any files. It returns true when the deploy may continue now (nothing to
// pull, or everything was already present). Otherwise it records the never
// marker or schedules the pull with onPulled and returns false, so the deploy
// returns without writing unit files. The pull task calls onPulled after it
// finishes and the deploy entry point re-renders from fresh store objects.
func (s *Server) gateImagePull(key string, target imagePullTarget, refs []imageRef, onPulled func()) bool {
	if len(refs) == 0 || key == "" {
		return true
	}
	toPull, neverMissing := s.classifyImagesForKey(key, refs)
	if len(neverMissing) > 0 {
		s.cancelImagePull(key)
		ref := neverMissing[0].Ref
		message := fmt.Sprintf("Container image %q is not present with pull policy of Never", ref)
		s.recordImageEvent(target, corev1.EventTypeWarning, imagePullReasonErrImageNeverPull, message)
		s.markImagePullWait(target, ref, imagePullReasonErrImageNeverPull, message)
		return false
	}
	if len(toPull) == 0 {
		s.cancelImagePull(key)
		return true
	}
	s.scheduleImagePull(key, target, toPull, onPulled)
	return false
}

// runOrPullImages either runs deferred synchronously (fast path or no images)
// or schedules the pull and the deferred action for the workload key.
func (s *Server) runOrPullImages(key string, target imagePullTarget, refs []imageRef, deferred func(), wait bool) {
	if len(refs) == 0 || key == "" {
		deferred()
		return
	}
	toPull, neverMissing := s.classifyImagesForKey(key, refs)
	if len(neverMissing) > 0 {
		s.cancelImagePull(key)
		ref := neverMissing[0].Ref
		message := fmt.Sprintf("Container image %q is not present with pull policy of Never", ref)
		s.recordImageEvent(target, corev1.EventTypeWarning, imagePullReasonErrImageNeverPull, message)
		s.markImagePullWait(target, ref, imagePullReasonErrImageNeverPull, message)
		return
	}
	if len(toPull) == 0 {
		s.cancelImagePull(key)
		deferred()
		return
	}
	task := s.scheduleImagePull(key, target, toPull, deferred)
	if wait {
		<-task.finished
	}
}

func (s *Server) scheduleImagePull(key string, target imagePullTarget, refs []imageRef, deferred func()) *imagePullTask {
	set := imageRefSet(refs)
	s.imagePullsMu.Lock()
	if s.imagePulls == nil {
		s.imagePulls = make(map[string]*imagePullTask)
	}
	if existing := s.imagePulls[key]; existing != nil && existing.refSet == set {
		existing.deferred = deferred
		s.imagePullsMu.Unlock()
		return existing
	}
	if existing := s.imagePulls[key]; existing != nil {
		existing.cancel()
		delete(s.imagePulls, key)
		delete(s.imageJustPulled, key)
	}
	ctx, cancel := context.WithCancel(context.Background())
	task := &imagePullTask{
		key:      key,
		target:   target,
		refs:     append([]imageRef(nil), refs...),
		refSet:   set,
		ctx:      ctx,
		cancel:   cancel,
		deferred: deferred,
		finished: make(chan struct{}),
	}
	s.imagePulls[key] = task
	s.imagePullsMu.Unlock()
	go s.runImagePullTask(task)
	return task
}

func (s *Server) cancelImagePull(key string) {
	if key == "" {
		return
	}
	s.imagePullsMu.Lock()
	delete(s.imageJustPulled, key)
	task := s.imagePulls[key]
	if task != nil {
		delete(s.imagePulls, key)
		task.cancel()
	}
	s.imagePullsMu.Unlock()
}

func (s *Server) cancelImagePullsForDeployment(dep *appsv1.Deployment) {
	if dep == nil {
		return
	}
	for i := int32(0); i < deploymentReplicas(dep); i++ {
		s.cancelImagePull(imagePullPodKey(dep.Namespace, quadlet.DeploymentInstanceName(dep.Name, i)))
	}
	for _, pod := range s.config.Store.Pods(dep.Namespace) {
		if podOwnedByDeployment(pod, dep.Name) {
			s.cancelImagePull(imagePullPodKey(pod.Namespace, pod.Name))
		}
	}
}

func (s *Server) runImagePullTask(task *imagePullTask) {
	defer close(task.finished)
	defer func() {
		s.imagePullsMu.Lock()
		if s.imagePulls[task.key] == task {
			delete(s.imagePulls, task.key)
		}
		s.imagePullsMu.Unlock()
	}()
	for _, ref := range task.refs {
		if task.ctx.Err() != nil {
			return
		}
		if !s.pullImageWithRetry(task, ref) {
			return
		}
	}
	if task.ctx.Err() != nil {
		return
	}
	if !s.imagePullTargetExists(task.target) {
		return
	}
	s.imagePullsMu.Lock()
	if s.imagePulls[task.key] != task {
		s.imagePullsMu.Unlock()
		return
	}
	delete(s.imagePulls, task.key)
	pulled := make(map[string]bool, len(task.refs))
	for _, ref := range task.refs {
		pulled[ref.Ref] = true
	}
	if s.imageJustPulled == nil {
		s.imageJustPulled = make(map[string]map[string]bool)
	}
	s.imageJustPulled[task.key] = pulled
	deferred := task.deferred
	s.imagePullsMu.Unlock()
	if task.ctx.Err() != nil {
		return
	}
	deferred()
}

func (s *Server) pullImageWithRetry(task *imagePullTask, image imageRef) bool {
	backoff, maximum := imagePullBackoffDurations()
	for {
		if task.ctx.Err() != nil {
			return false
		}
		start := time.Now()
		s.recordImageEvent(task.target, corev1.EventTypeNormal, "Pulling",
			fmt.Sprintf("Pulling image %q", image.Ref))
		err := pullImage(task.ctx, image.Ref)
		if err == nil {
			if task.ctx.Err() != nil {
				return false
			}
			elapsed := time.Since(start)
			s.recordImageEvent(task.target, corev1.EventTypeNormal, "Pulled",
				fmt.Sprintf("Successfully pulled image %q in %s", image.Ref, formatImagePullDuration(elapsed)))
			s.clearImagePullWait(task.target)
			return true
		}
		if task.ctx.Err() != nil {
			return false
		}
		trimmed := imagePullErrorLine(err)
		s.recordImageEvent(task.target, corev1.EventTypeWarning, "Failed",
			fmt.Sprintf("Failed to pull image %q: %s", image.Ref, trimmed))
		s.recordImageEvent(task.target, corev1.EventTypeWarning, "Failed", "Error: ErrImagePull")
		s.markImagePullWait(task.target, image.Ref, imagePullReasonErrImagePull, trimmed)

		backoffMessage := fmt.Sprintf("Back-off pulling image %q", image.Ref)
		s.markImagePullWait(task.target, image.Ref, imagePullReasonImagePullBackOff, backoffMessage)
		s.recordImageEvent(task.target, corev1.EventTypeNormal, "BackOff", backoffMessage)
		s.recordImageEvent(task.target, corev1.EventTypeWarning, "Failed", "Error: ImagePullBackOff")

		timer := time.NewTimer(backoff)
		select {
		case <-task.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if backoff < maximum {
			backoff *= 2
			if backoff > maximum {
				backoff = maximum
			}
		} else {
			backoff = maximum
		}
	}
}

func imagePullErrorLine(err error) string {
	if err == nil {
		return ""
	}
	line := strings.Join(strings.Fields(err.Error()), " ")
	runes := []rune(line)
	if len(runes) > imagePullMaxErrorLength {
		line = string(runes[:imagePullMaxErrorLength])
	}
	return line
}

func formatImagePullDuration(d time.Duration) string {
	return fmt.Sprintf("%.1fs", d.Round(100*time.Millisecond).Seconds())
}

func (s *Server) recordImageEvent(target imagePullTarget, eventType, reason, message string) {
	if target.kind == "" || s.config.Store == nil {
		return
	}
	s.config.Store.RecordEvent(target.kind, target.ns, target.name, target.uid, eventType, reason, message)
}

func (s *Server) imagePullTargetExists(target imagePullTarget) bool {
	if s.config.Store == nil {
		return false
	}
	switch target.kind {
	case "Pod":
		pod, err := s.config.Store.GetPod(target.ns, target.name)
		if err != nil {
			return false
		}
		return target.uid == "" || pod.UID == target.uid
	case "Job":
		job, err := s.config.Store.GetJob(target.ns, target.name)
		if err != nil {
			return false
		}
		return target.uid == "" || job.UID == target.uid
	case "CronJob":
		cj, err := s.config.Store.GetCronJob(target.ns, target.name)
		if err != nil {
			return false
		}
		return target.uid == "" || cj.UID == target.uid
	default:
		return false
	}
}

func imagePullWaitReason(reason string) bool {
	return reason == imagePullReasonErrImagePull ||
		reason == imagePullReasonImagePullBackOff ||
		reason == imagePullReasonErrImageNeverPull
}

func imagePullWaitFromPod(pod *corev1.Pod) (reason, message string, ok bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type != imagePullConditionType || c.Status != corev1.ConditionFalse {
			continue
		}
		if !imagePullWaitReason(c.Reason) || c.Message == "" {
			continue
		}
		return c.Reason, c.Message, true
	}
	return "", "", false
}

func podWaitingForImagePull(pod *corev1.Pod) bool {
	_, _, ok := imagePullWaitFromPod(pod)
	return ok
}

func (s *Server) markImagePullWait(target imagePullTarget, ref, reason, message string) {
	if target.kind != "Pod" {
		return
	}
	s.markPodWaitingForImagePull(target.ns, target.name, ref, reason, message)
}

func podHasRunningContainers(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodRunning {
		return true
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Running != nil {
			return true
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Running != nil {
			return true
		}
	}
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.State.Running != nil {
			return true
		}
	}
	return false
}

func (s *Server) markPodWaitingForImagePull(ns, name, ref, reason, message string) {
	pod, err := s.config.Store.GetPod(ns, name)
	if err != nil {
		fmt.Printf("image pull: mark pod %s/%s: %v\n", ns, name, err)
		return
	}
	if podHasRunningContainers(pod) {
		// A Deployment rollout pulls while the old instance keeps serving.
		// That running pod stays Running; the failure is only an event.
		return
	}
	before := pod.Status.DeepCopy()
	if pod.Status.Phase != corev1.PodPending {
		pod.Status.Phase = corev1.PodPending
	}
	if pod.Status.StartTime == nil {
		now := metav1.Now()
		pod.Status.StartTime = &now
	}
	cond := corev1.PodCondition{
		Type:               imagePullConditionType,
		Status:             corev1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
	replaced := false
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type != imagePullConditionType {
			continue
		}
		if pod.Status.Conditions[i].Status == cond.Status &&
			pod.Status.Conditions[i].Reason == cond.Reason &&
			pod.Status.Conditions[i].Message == cond.Message {
			cond.LastTransitionTime = pod.Status.Conditions[i].LastTransitionTime
		}
		pod.Status.Conditions[i] = cond
		replaced = true
		break
	}
	if !replaced {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
	}
	pod.Status.ContainerStatuses = markImagePullContainerStatuses(pod.Status.ContainerStatuses, pod.Spec.Containers, ref, reason, message)
	pod.Status.InitContainerStatuses = markImagePullContainerStatuses(pod.Status.InitContainerStatuses, pod.Spec.InitContainers, ref, reason, message)
	if reflect.DeepEqual(*before, pod.Status) {
		return
	}
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("image pull: mark pod %s/%s: %v\n", ns, name, err)
	}
}

func markImagePullContainerStatuses(existing []corev1.ContainerStatus, containers []corev1.Container, ref, reason, message string) []corev1.ContainerStatus {
	if len(containers) == 0 {
		return existing
	}
	byName := make(map[string]corev1.ContainerStatus, len(existing))
	for _, cs := range existing {
		byName[cs.Name] = cs
	}
	statuses := make([]corev1.ContainerStatus, 0, len(containers))
	for _, c := range containers {
		cs := byName[c.Name]
		cs.Name = c.Name
		cs.Image = c.Image
		if c.Image == ref {
			cs.Ready = false
			cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
		} else if cs.State.Waiting != nil && imagePullWaitReason(cs.State.Waiting.Reason) {
			cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
		} else if cs.State.Waiting == nil && cs.State.Running == nil && cs.State.Terminated == nil {
			cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
		}
		statuses = append(statuses, cs)
	}
	return statuses
}

func (s *Server) clearImagePullWait(target imagePullTarget) {
	if target.kind != "Pod" || s.config.Store == nil {
		return
	}
	pod, err := s.config.Store.GetPod(target.ns, target.name)
	if err != nil || !podWaitingForImagePull(pod) {
		return
	}
	conds := make([]corev1.PodCondition, 0, len(pod.Status.Conditions))
	for _, c := range pod.Status.Conditions {
		if c.Type == imagePullConditionType && imagePullWaitReason(c.Reason) {
			continue
		}
		conds = append(conds, c)
	}
	pod.Status.Conditions = conds
	clearImagePullContainerStatuses := func(statuses []corev1.ContainerStatus) {
		for i := range statuses {
			cs := &statuses[i]
			if cs.State.Waiting != nil && imagePullWaitReason(cs.State.Waiting.Reason) {
				cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
				cs.Ready = false
			}
		}
	}
	clearImagePullContainerStatuses(pod.Status.ContainerStatuses)
	clearImagePullContainerStatuses(pod.Status.InitContainerStatuses)
	if _, err := s.config.Store.UpdatePod(pod); err != nil {
		fmt.Printf("image pull: clear pod %s/%s: %v\n", target.ns, target.name, err)
	}
}

func (s *Server) podImagePullTarget(ns, name string) imagePullTarget {
	target := imagePullTarget{
		key:  imagePullPodKey(ns, name),
		kind: "Pod",
		ns:   ns,
		name: name,
	}
	if pod, err := s.config.Store.GetPod(ns, name); err == nil {
		target.uid = pod.UID
	}
	return target
}

func (s *Server) jobImagePullTarget(job *batchv1.Job) imagePullTarget {
	uid := job.UID
	if uid == "" {
		if stored, err := s.config.Store.GetJob(job.Namespace, job.Name); err == nil {
			uid = stored.UID
		}
	}
	return imagePullTarget{
		key:  imagePullJobKey(job.Namespace, job.Name),
		kind: "Job",
		ns:   job.Namespace,
		name: job.Name,
		uid:  uid,
	}
}

func (s *Server) cronJobImagePullTarget(cj *batchv1.CronJob) imagePullTarget {
	uid := cj.UID
	if uid == "" {
		if stored, err := s.config.Store.GetCronJob(cj.Namespace, cj.Name); err == nil {
			uid = stored.UID
		}
	}
	return imagePullTarget{
		key:  imagePullCronJobKey(cj.Namespace, cj.Name),
		kind: "CronJob",
		ns:   cj.Namespace,
		name: cj.Name,
		uid:  uid,
	}
}
