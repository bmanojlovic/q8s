package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func useImagePullHooks(t *testing.T, exists func(context.Context, string) (bool, error), pull func(context.Context, string) error) {
	t.Helper()
	oldExists, oldPull := imageExists, pullImage
	oldInitial, oldMax := imagePullInitialBackoff, imagePullMaxBackoff
	t.Cleanup(func() {
		imageExists, pullImage = oldExists, oldPull
		imagePullInitialBackoff, imagePullMaxBackoff = oldInitial, oldMax
	})
	imageExists, pullImage = exists, pull
	imagePullInitialBackoff, imagePullMaxBackoff = time.Millisecond, 5*time.Millisecond
}

func imagePullTestPod(name, image string, policy corev1.PullPolicy) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:            "app",
			Image:           image,
			ImagePullPolicy: policy,
		}}},
	}
}

func waitForStarts(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case name := <-ch:
		return name
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a unit start")
		return ""
	}
}

func eventSummaries(st *store.Store) []string {
	var out []string
	for _, ev := range st.AllEvents() {
		switch ev.Reason {
		case "Pulling", "Pulled", "Failed", "BackOff", "ErrImageNeverPull":
			out = append(out, ev.Type+"/"+ev.Reason+": "+ev.Message)
		}
	}
	return out
}

func containerWaitingReason(t *testing.T, st *store.Store, ns, name string) (string, string) {
	t.Helper()
	pod, err := st.GetPod(ns, name)
	if err != nil {
		t.Fatalf("GetPod %s/%s: %v", ns, name, err)
	}
	if len(pod.Status.ContainerStatuses) == 0 || pod.Status.ContainerStatuses[0].State.Waiting == nil {
		t.Fatalf("pod %s has no waiting container state: %+v", name, pod.Status.ContainerStatuses)
	}
	waiting := pod.Status.ContainerStatuses[0].State.Waiting
	return waiting.Reason, waiting.Message
}

func TestImagePullParser(t *testing.T) {
	files := map[string][]byte{
		"default_app.container":   []byte("[Container]\nImage=registry.example.com/demo-app:1.0\nPull=missing\n"),
		"default_side.container":  []byte("[Container]\nImage=registry.example.com/demo-app:1.0\nPull=always\n"),
		"default_never.container": []byte("[Container]\nImage=registry.example.com/other:1.0\nPull=never\n"),
		"default_bare.container":  []byte("[Container]\nImage=registry.example.com/bare:1.0\n"),
		"default_build.container": []byte("[Container]\nImage=registry.example.com/demo-app:2.0.image\nPull=always\n"),
		"default_pod.pod":         []byte("[Pod]\nImage=registry.example.com/ignored:1.0\n"),
		"default_other.build":     []byte("[Container]\nImage=registry.example.com/other:2.0.build\nPull=missing\n"),
	}
	got := parseContainerImages(files)
	want := map[string]string{
		"registry.example.com/demo-app:1.0": "always",
		"registry.example.com/other:1.0":    "never",
		"registry.example.com/bare:1.0":     "missing",
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
	for _, ref := range got {
		if want[ref.Ref] != ref.Policy {
			t.Fatalf("ref %s policy = %q, want %q", ref.Ref, ref.Policy, want[ref.Ref])
		}
	}
}

func TestImagePullFastPathMissingImageExists(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	existsCalls, pullCalls := 0, 0
	useImagePullHooks(t, func(context.Context, string) (bool, error) {
		existsCalls++
		return true, nil
	}, func(context.Context, string) error {
		pullCalls++
		return nil
	})
	starts := make(chan string, 4)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullIfNotPresent))
	if got := <-starts; got != "default_app.service" {
		t.Fatalf("start = %q, want default_app.service", got)
	}
	// The start happened synchronously inside the create request.
	if existsCalls != 1 || pullCalls != 0 {
		t.Fatalf("exists calls = %d, pull calls = %d, want 1 and 0", existsCalls, pullCalls)
	}
	if events := eventSummaries(st); len(events) != 0 {
		t.Fatalf("fast path recorded events: %v", events)
	}
}

func TestImagePullSlowPathWaitsForPull(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(ctx context.Context, ref string) error {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	starts := make(chan string, 4)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullIfNotPresent))
	<-entered
	unitPath := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, unitPath) {
		t.Fatal("unit file was written before the image pull finished")
	}
	select {
	case got := <-starts:
		t.Fatalf("unit started before image pull finished: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if got := waitForStarts(t, starts); got != "default_app.service" {
		t.Fatalf("start = %q", got)
	}
	if !fileExists(t, unitPath) {
		t.Fatal("unit file was not written after the image pull finished")
	}
	if got := readQuadletFile(t, srv.config.QuadletDir, "default_app.container"); !strings.Contains(got, "Image=registry.example.com/demo-app:1.0") {
		t.Fatalf("unit file missing pulled image:\n%s", got)
	}
	events := eventSummaries(st)
	if len(events) != 2 || !strings.HasPrefix(events[0], "Normal/Pulling:") || !strings.HasPrefix(events[1], "Normal/Pulled:") {
		t.Fatalf("events = %v, want Pulling then Pulled", events)
	}
}

func TestImagePullFailureThenSuccessMarkerAndEvents(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	var mu sync.Mutex
	pullCount := 0
	retryEntered := make(chan struct{})
	releaseRetry := make(chan struct{})
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(ctx context.Context, ref string) error {
		mu.Lock()
		pullCount++
		n := pullCount
		mu.Unlock()
		if n == 1 {
			return errors.New("pull failed\nsecond line")
		}
		close(retryEntered)
		select {
		case <-releaseRetry:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	starts := make(chan string, 4)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullIfNotPresent))
	<-retryEntered
	reason, msg := containerWaitingReason(t, st, "default", "app")
	if reason != "ImagePullBackOff" || msg != `Back-off pulling image "registry.example.com/demo-app:1.0"` {
		t.Fatalf("waiting = %q/%q", reason, msg)
	}
	// The store status refresh must preserve the image pull waiting state.
	st.UpdatePodPhase("default", "app", corev1.PodPending, "")
	st.UpdatePodContainerPhases("default", "app", corev1.PodPending, nil)
	reason, _ = containerWaitingReason(t, st, "default", "app")
	if reason != "ImagePullBackOff" {
		t.Fatalf("status refresh lost image pull marker: %q", reason)
	}
	close(releaseRetry)
	if got := waitForStarts(t, starts); got != "default_app.service" {
		t.Fatalf("start = %q", got)
	}
	select {
	case got := <-starts:
		t.Fatalf("units started more than once: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	reason, _ = containerWaitingReason(t, st, "default", "app")
	if reason != "ContainerCreating" {
		t.Fatalf("marker not cleared after success: %q", reason)
	}
	events := eventSummaries(st)
	wantPrefixes := []string{
		"Normal/Pulling:",
		"Warning/Failed: Failed to pull image",
		"Warning/Failed: Error: ErrImagePull",
		"Normal/BackOff:",
		"Warning/Failed: Error: ImagePullBackOff",
		"Normal/Pulling:",
		"Normal/Pulled:",
	}
	if len(events) != len(wantPrefixes) {
		t.Fatalf("events = %v, want %d", events, len(wantPrefixes))
	}
	for i, prefix := range wantPrefixes {
		if !strings.HasPrefix(events[i], prefix) {
			t.Fatalf("event %d = %q, want prefix %q", i, events[i], prefix)
		}
	}
	if strings.Contains(events[1], "\n") {
		t.Fatalf("error event is not one line: %q", events[1])
	}
}

func TestImagePullNeverMissing(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	pulls := 0
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(context.Context, string) error {
		pulls++
		return nil
	})
	starts := make(chan string, 2)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullNever))
	select {
	case got := <-starts:
		t.Fatalf("never policy started unit: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	if pulls != 0 {
		t.Fatalf("never policy pulled %d times", pulls)
	}
	reason, msg := containerWaitingReason(t, st, "default", "app")
	if reason != "ErrImageNeverPull" || msg != `Container image "registry.example.com/demo-app:1.0" is not present with pull policy of Never` {
		t.Fatalf("waiting = %q/%q", reason, msg)
	}
	events := eventSummaries(st)
	if len(events) != 1 || events[0] != `Warning/ErrImageNeverPull: Container image "registry.example.com/demo-app:1.0" is not present with pull policy of Never` {
		t.Fatalf("events = %v", events)
	}
}

func TestImagePullAlwaysPullsEvenWhenPresent(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	pulls := 0
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return true, nil }, func(context.Context, string) error {
		pulls++
		return nil
	})
	starts := make(chan string, 2)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullAlways))
	waitForStarts(t, starts)
	time.Sleep(50 * time.Millisecond)
	if pulls != 1 {
		t.Fatalf("pull calls = %d, want 1", pulls)
	}
	if len(eventSummaries(st)) != 2 {
		t.Fatalf("events = %v", eventSummaries(st))
	}
}

func TestImagePullSameRefsReusesRunningPull(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	var mu sync.Mutex
	pulls := 0
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(ctx context.Context, ref string) error {
		mu.Lock()
		pulls++
		mu.Unlock()
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	srv.config.Manager = nil
	var muStart sync.Mutex
	var runs []string
	srv.startUnitHook = func(name string) {
		muStart.Lock()
		runs = append(runs, name)
		muStart.Unlock()
	}
	st.CreatePod(imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullIfNotPresent))
	pod, _ := st.GetPod("default", "app")
	target := srv.podImagePullTarget("default", "app")
	refs := []imageRef{{Ref: "registry.example.com/demo-app:1.0", Policy: "missing"}}

	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	srv.runOrPullImages(target.key, target, refs, func() {
		close(firstDone)
	}, false)
	<-entered
	srv.runOrPullImages(target.key, target, refs, func() {
		close(secondDone)
	}, false)
	close(release)
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("second deferred function did not run")
	}
	mu.Lock()
	gotPulls := pulls
	mu.Unlock()
	if gotPulls != 1 {
		t.Fatalf("pull calls = %d, want 1", gotPulls)
	}
	select {
	case <-firstDone:
		t.Fatal("first deferred function ran instead of the newest one")
	default:
	}
	if pod.UID == "" {
		t.Fatal("stored pod has no UID")
	}
}

func TestImagePullDeleteCancelsAndStartsNothing(t *testing.T) {
	_, srv := newReplicaTestServer(t)
	pullStarted := make(chan struct{})
	pullCanceled := make(chan struct{})
	var startedOnce sync.Once
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(ctx context.Context, ref string) error {
		startedOnce.Do(func() { close(pullStarted) })
		<-ctx.Done()
		close(pullCanceled)
		return ctx.Err()
	})
	starts := make(chan string, 2)
	srv.startUnitHook = func(name string) { starts <- name }
	postPodDirect(t, srv, imagePullTestPod("app", "registry.example.com/demo-app:1.0", corev1.PullIfNotPresent))
	<-pullStarted
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/namespaces/default/pods/app", nil)
	srv.handlePods(rec, req, "default", "app")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	select {
	case <-pullCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("pull context was not cancelled by delete")
	}
	select {
	case got := <-starts:
		t.Fatalf("unit started after delete: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	if fileExists(t, filepath.Join(srv.config.QuadletDir, "default_app.container")) {
		t.Fatal("unit file was written after the pod was deleted during the pull")
	}
}

func TestImagePullDeploymentReplacePullsBeforeStop(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "registry.example.com/demo-app:1.0"}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	var mu sync.Mutex
	var order []string
	srv.stopUnitHook = func(name string) {
		mu.Lock()
		order = append(order, "stop "+name)
		mu.Unlock()
	}
	srv.startUnitHook = func(name string) {
		mu.Lock()
		order = append(order, "start "+name)
		mu.Unlock()
	}
	srv.daemonReloadHook = func() error {
		mu.Lock()
		order = append(order, "reload")
		mu.Unlock()
		return nil
	}
	useImagePullHooks(t, func(_ context.Context, ref string) (bool, error) {
		return strings.HasSuffix(ref, ":1.0"), nil
	}, func(ctx context.Context, ref string) error {
		mu.Lock()
		order = append(order, "pull "+ref)
		mu.Unlock()
		return nil
	})
	srv.generateDeploymentQuadlets(dep)
	// Initial create was a fast path; clear recorded calls.
	mu.Lock()
	order = nil
	mu.Unlock()

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"registry.example.com/demo-app:2.0"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	var got []string
	for {
		mu.Lock()
		got = append([]string(nil), order...)
		mu.Unlock()
		stopIdx := -1
		for i, entry := range got {
			if strings.HasPrefix(entry, "stop ") {
				stopIdx = i
				break
			}
		}
		if stopIdx >= 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replacement did not stop the old instance, order %v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	pullIdx, stopIdx := callIndex(got, "pull registry.example.com/demo-app:2.0"), -1
	for i, entry := range got {
		if strings.HasPrefix(entry, "stop ") {
			stopIdx = i
			break
		}
	}
	if pullIdx < 0 || stopIdx < 0 || pullIdx > stopIdx {
		t.Fatalf("order = %v, want pull before stop", got)
	}
}

func TestImagePullDeploymentRolloutKeepsOldInstanceDuringPull(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "registry.example.com/demo-app:1.0"}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	var mu sync.Mutex
	var order []string
	var pullCount int
	useImagePullHooks(t, func(_ context.Context, ref string) (bool, error) {
		return strings.HasSuffix(ref, ":1.0"), nil
	}, func(ctx context.Context, ref string) error {
		mu.Lock()
		pullCount++
		order = append(order, "pull "+ref)
		mu.Unlock()
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	srv.generateDeploymentQuadlets(dep)
	srv.stopUnitHook = func(name string) {
		mu.Lock()
		order = append(order, "stop "+name)
		mu.Unlock()
	}
	starts := make(chan string, 4)
	srv.startUnitHook = func(name string) {
		mu.Lock()
		order = append(order, "start "+name)
		mu.Unlock()
		starts <- name
	}
	srv.daemonReloadHook = func() error {
		mu.Lock()
		order = append(order, "reload")
		mu.Unlock()
		return nil
	}
	st.UpdatePodPhase("default", "web-0", corev1.PodRunning, "")
	if pod, err := st.GetPod("default", "web-0"); err != nil || pod.Status.Phase != corev1.PodRunning {
		t.Fatalf("could not mark old instance Running: pod %+v err %v", pod, err)
	}
	oldContent := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	mu.Lock()
	order = nil
	pullCount = 0
	mu.Unlock()

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"registry.example.com/demo-app:2.0"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	<-entered
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	for _, entry := range got {
		if strings.HasPrefix(entry, "stop ") || strings.HasPrefix(entry, "start ") {
			t.Fatalf("instance changed during the pull: %v", got)
		}
	}
	if gotContent := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container"); gotContent != oldContent {
		t.Fatalf("old unit file changed during the pull:\nold:\n%s\nnew:\n%s", oldContent, gotContent)
	}
	podDuring, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod during pull: %v", err)
	}
	if podDuring.Status.Phase != corev1.PodRunning {
		t.Fatalf("pod status reset during pull: phase %q, want Running", podDuring.Status.Phase)
	}
	close(release)
	if got := waitForStarts(t, starts); got != "default_web-0.service" {
		t.Fatalf("start after pull = %q, want default_web-0.service", got)
	}
	newContent := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	if !strings.Contains(newContent, "Image=registry.example.com/demo-app:2.0") {
		t.Fatalf("new unit file does not carry the new image:\n%s", newContent)
	}
	mu.Lock()
	got = append([]string(nil), order...)
	gotPulls := pullCount
	mu.Unlock()
	if gotPulls != 1 {
		t.Fatalf("pull calls = %d, want 1, order %v", gotPulls, got)
	}
	pullIdx, stopIdx := callIndex(got, "pull registry.example.com/demo-app:2.0"), -1
	for i, entry := range got {
		if strings.HasPrefix(entry, "stop ") {
			stopIdx = i
			break
		}
	}
	if pullIdx < 0 || stopIdx < 0 || pullIdx > stopIdx {
		t.Fatalf("order = %v, want pull before stop", got)
	}
}

func TestImagePullCronJobPrePullsBeforeTimerStarts(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	pullEntered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	useImagePullHooks(t, func(context.Context, string) (bool, error) { return false, nil }, func(ctx context.Context, ref string) error {
		once.Do(func() { close(pullEntered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	starts := make(chan string, 8)
	srv.startUnitHook = func(name string) { starts <- name }
	cj, err := st.CreateCronJob(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "tick", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "*/5 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "app", Image: "registry.example.com/demo-app:1.0"}},
				}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	srv.generateCronJobQuadlets(cj)
	<-pullEntered
	select {
	case got := <-starts:
		t.Fatalf("timer started before pull finished: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case got := <-starts:
		if !strings.Contains(got, "tick") || !strings.HasSuffix(got, ".timer") {
			t.Fatalf("unexpected start after pull: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timer was not started after pull")
	}
	var cronEvents int
	for _, ev := range st.AllEvents() {
		if ev.Reason == "Pulling" || ev.Reason == "Pulled" {
			if ev.InvolvedObject.Kind != "CronJob" || ev.InvolvedObject.Name != "tick" {
				t.Fatalf("event kind/name = %s/%s, want CronJob/tick", ev.InvolvedObject.Kind, ev.InvolvedObject.Name)
			}
			cronEvents++
		}
	}
	if cronEvents != 2 {
		t.Fatalf("cronjob pull events = %d, want 2", cronEvents)
	}
}

func TestImagePullFailedRolloutLeavesRunningPodStatus(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "registry.example.com/demo-app:1.0"}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	var mu sync.Mutex
	failedOnce := false
	entered := make(chan struct{})
	var enteredOnce sync.Once
	useImagePullHooks(t, func(_ context.Context, ref string) (bool, error) {
		return strings.HasSuffix(ref, ":1.0"), nil
	}, func(ctx context.Context, ref string) error {
		enteredOnce.Do(func() { close(entered) })
		mu.Lock()
		fail := !failedOnce
		failedOnce = true
		mu.Unlock()
		if fail {
			return errors.New("temporary pull failure")
		}
		<-ctx.Done()
		return ctx.Err()
	})
	srv.generateDeploymentQuadlets(dep)
	pod, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "app",
		Image: "registry.example.com/demo-app:1.0",
		Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}}
	if _, err := st.UpdatePod(pod); err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"registry.example.com/demo-app:2.0"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	<-entered
	var pullTaskFinished chan struct{}
	srv.imagePullsMu.Lock()
	for _, task := range srv.imagePulls {
		if task.key == imagePullPodKey("default", "web-0") {
			pullTaskFinished = task.finished
			break
		}
	}
	srv.imagePullsMu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		found := false
		for _, ev := range st.AllEvents() {
			if ev.Reason == "Failed" && ev.Message == "Error: ErrImagePull" {
				found = true
				break
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed pull event was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	during, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod during failed pull: %v", err)
	}
	if during.Status.Phase != corev1.PodRunning {
		t.Fatalf("phase = %q, want Running", during.Status.Phase)
	}
	if len(during.Status.ContainerStatuses) != 1 || during.Status.ContainerStatuses[0].State.Running == nil ||
		during.Status.ContainerStatuses[0].Image != "registry.example.com/demo-app:1.0" {
		t.Fatalf("container status overwritten during failed pull: %+v", during.Status.ContainerStatuses)
	}
	if podWaitingForImagePull(during) {
		t.Fatalf("running rollback pod got an image pull wait marker: %+v", during.Status.Conditions)
	}
	if err := srv.deleteDeploymentByName("default", "web"); err != nil {
		t.Fatalf("deleteDeploymentByName: %v", err)
	}
	if pullTaskFinished != nil {
		select {
		case <-pullTaskFinished:
		case <-time.After(3 * time.Second):
			t.Fatal("image pull task did not stop after delete")
		}
	}
}
