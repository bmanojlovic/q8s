package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/store"
)

func oldUnitWithoutStopTimeout(t *testing.T, current string) string {
	t.Helper()
	old := strings.Replace(current, "PodmanArgs=--stop-timeout=30\n", "", 1)
	old = strings.Replace(old, "TimeoutStopSec=45\n", "", 1)
	if old == current {
		t.Fatalf("unit has no default stop timeout lines:\n%s", current)
	}
	return old
}

func TestWriteQuadletFilesTrackedSplitClassifiesStopTimeoutOnly(t *testing.T) {
	dir := t.TempDir()
	pod := simplePodForStopTest()
	newContent, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	oldContent := oldUnitWithoutStopTimeout(t, string(newContent))
	const name = "default_app.container"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(oldContent), 0644); err != nil {
		t.Fatal(err)
	}
	changed, metadataOnly, hostsOnly, err := writeQuadletFilesTrackedSplit(dir, map[string][]byte{
		name: newContent,
	})
	if err != nil {
		t.Fatalf("writeQuadletFilesTrackedSplit: %v", err)
	}
	if !changed[name] {
		t.Fatal("upgraded unit was not rewritten")
	}
	if !metadataOnly[name] || hostsOnly[name] {
		t.Fatalf("upgraded unit classification: changed=%v metadataOnly=%v hostsOnly=%v", changed, metadataOnly, hostsOnly)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "PodmanArgs=--stop-timeout=30\n") || !strings.Contains(string(got), "TimeoutStopSec=45\n") {
		t.Fatalf("upgraded file is missing stop timeout lines:\n%s", got)
	}
}

func TestDeployPodFilesStopTimeoutUpgradeDoesNotRestart(t *testing.T) {
	dir := t.TempDir()
	st := newStopTestStore(t)
	srv := &Server{config: Config{Store: st, QuadletDir: dir}}
	pod := simplePodForStopTest()
	newContent, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	const name = "default_app.container"
	oldContent := oldUnitWithoutStopTimeout(t, string(newContent))
	if err := os.WriteFile(filepath.Join(dir, name), []byte(oldContent), 0644); err != nil {
		t.Fatal(err)
	}
	var starts, restarts, stops []string
	reloads := 0
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.daemonReloadHook = func() error { reloads++; return nil }

	srv.deployPodFiles(dir, "default", "app", map[string][]byte{name: newContent}, []string{"default_app.service"}, true, false)

	if reloads == 0 {
		t.Fatal("stop-timeout-only deploy did not daemon-reload")
	}
	if len(starts) != 0 || len(restarts) != 0 || len(stops) != 0 {
		t.Fatalf("stop-timeout-only deploy touched units: starts=%v restarts=%v stops=%v", starts, restarts, stops)
	}
	got := readQuadletFile(t, dir, name)
	if !strings.Contains(got, "PodmanArgs=--stop-timeout=30\n") || !strings.Contains(got, "TimeoutStopSec=45\n") {
		t.Fatalf("upgraded file was not written:\n%s", got)
	}
}

func TestContainerImageRefsForDeployIgnoresStopTimeoutOnly(t *testing.T) {
	dir := t.TempDir()
	pod := simplePodForStopTest()
	pod.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
	newContent, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	const name = "default_app.container"
	oldContent := oldUnitWithoutStopTimeout(t, string(newContent))
	if err := os.WriteFile(filepath.Join(dir, name), []byte(oldContent), 0644); err != nil {
		t.Fatal(err)
	}
	refs := containerImageRefsForDeploy(map[string][]byte{name: newContent}, dir, true)
	if len(refs) != 0 {
		t.Fatalf("stop-timeout-only diff produced image refs to pull: %+v", refs)
	}
}

func simplePodForStopTest() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}}},
	}
}

func newStopTestStore(t *testing.T) *store.Store {
	t.Helper()
	return store.New()
}

type stopCall struct {
	container   string
	timeout     int64
	deadline    time.Time
	hasDeadline bool
}

func installStopHook(t *testing.T, hook func(ctx context.Context, container string, timeout int64) error) {
	t.Helper()
	old := stopContainerHook
	stopContainerHook = hook
	t.Cleanup(func() { stopContainerHook = old })
}

func deletePodRequest(t *testing.T, srv *Server, name, query, body string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/api/v1/namespaces/default/pods/" + name
	if query != "" {
		url += "?" + query
	}
	req := httptest.NewRequest(http.MethodDelete, url, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.handlePods(rec, req, "default", name)
	return rec
}

func TestDeletePodWithGracePeriodStopsAppContainers(t *testing.T) {
	dir := t.TempDir()
	st := newStopTestStore(t)
	srv := &Server{config: Config{Store: st, QuadletDir: dir}}
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "duo", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "init", Image: "example.com/init:1"},
				{Name: "sidecar", Image: "example.com/sidecar:1", RestartPolicy: &always},
			},
			Containers: []corev1.Container{
				{Name: "web", Image: "example.com/web:1"},
				{Name: "worker", Image: "example.com/worker:1"},
			},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	var mu sync.Mutex
	var calls []stopCall
	var events []string
	installStopHook(t, func(ctx context.Context, container string, timeout int64) error {
		deadline, ok := ctx.Deadline()
		mu.Lock()
		calls = append(calls, stopCall{container: container, timeout: timeout, deadline: deadline, hasDeadline: ok})
		events = append(events, "container "+container)
		mu.Unlock()
		return nil
	})
	srv.stopUnitHook = func(name string) {
		mu.Lock()
		events = append(events, "unit "+name)
		mu.Unlock()
	}

	before := time.Now()
	rec := deletePodRequest(t, srv, "duo", "", `{"gracePeriodSeconds":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}

	want := map[string]int64{
		"default_duo_web":     5,
		"default_duo_worker":  5,
		"default_duo_sidecar": 5,
	}
	if len(calls) != len(want) {
		t.Fatalf("stop hook calls = %+v, want %d calls", calls, len(want))
	}
	for _, call := range calls {
		if got, ok := want[call.container]; !ok || got != call.timeout {
			t.Errorf("unexpected stop hook call %+v, want %v", call, want)
		}
		if !call.hasDeadline {
			t.Errorf("stop hook call for %s has no context deadline", call.container)
		} else if d := call.deadline.Sub(before); d < 18*time.Second || d > 22*time.Second {
			t.Errorf("stop hook deadline for %s = %v, want about 20s", call.container, d)
		}
	}
	firstUnit := -1
	for i, event := range events {
		if strings.HasPrefix(event, "unit ") {
			firstUnit = i
			break
		}
	}
	if firstUnit < 0 {
		t.Fatalf("unit stop not called, events %v", events)
	}
	for _, event := range events[firstUnit:] {
		if strings.HasPrefix(event, "container ") {
			t.Fatalf("container stop happened after unit stop: %v", events)
		}
	}
	for _, event := range events[:firstUnit] {
		if strings.Contains(event, "default_duo_init") {
			t.Fatalf("plain init container was stopped with an explicit grace period: %v", events)
		}
	}
}

func TestDeletePodGracePeriodQueryWinsAndZeroWorks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		body  string
		want  int64
	}{
		{"query wins over body", "gracePeriodSeconds=7", `{"gracePeriodSeconds":5}`, 7},
		{"zero grace", "gracePeriodSeconds=0", `{"gracePeriodSeconds":5}`, 0},
		{"body zero", "", `{"gracePeriodSeconds":0}`, 0},
		{"body only", "", `{"gracePeriodSeconds":5}`, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStopTestStore(t)
			srv := &Server{config: Config{Store: st, QuadletDir: t.TempDir()}}
			pod := simplePodForStopTest()
			if _, err := st.CreatePod(pod); err != nil {
				t.Fatalf("CreatePod: %v", err)
			}
			var mu sync.Mutex
			var calls []stopCall
			installStopHook(t, func(ctx context.Context, container string, timeout int64) error {
				mu.Lock()
				calls = append(calls, stopCall{container: container, timeout: timeout})
				mu.Unlock()
				return nil
			})
			rec := deletePodRequest(t, srv, "app", tc.query, tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
			}
			if len(calls) != 1 || calls[0].container != "default_app" || calls[0].timeout != tc.want {
				t.Fatalf("stop hook calls = %+v, want default_app with timeout %d", calls, tc.want)
			}
		})
	}
}

func TestDeletePodWithoutGracePeriodDoesNotCallStopHook(t *testing.T) {
	st := newStopTestStore(t)
	srv := &Server{config: Config{Store: st, QuadletDir: t.TempDir()}}
	if _, err := st.CreatePod(simplePodForStopTest()); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	called := false
	installStopHook(t, func(context.Context, string, int64) error {
		called = true
		return nil
	})
	rec := deletePodRequest(t, srv, "app", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("stop hook was called without gracePeriodSeconds")
	}
}

func TestDeleteDeploymentReplicaPodWithGracePeriod(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)

	var mu sync.Mutex
	var calls []stopCall
	installStopHook(t, func(ctx context.Context, container string, timeout int64) error {
		mu.Lock()
		calls = append(calls, stopCall{container: container, timeout: timeout})
		mu.Unlock()
		return nil
	})
	var stops []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }

	rec := deletePodRequest(t, srv, "web-0", "", `{"gracePeriodSeconds":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	if len(calls) != 1 || calls[0].container != "default_web-0" || calls[0].timeout != 5 {
		t.Fatalf("stop hook calls = %+v, want default_web-0 with timeout 5", calls)
	}
	if !hasCall(stops, "default_web-0.service") {
		t.Fatalf("unit stop not called for deployment replica, stops %v", stops)
	}
	if _, err := st.GetPod("default", "web-0"); err != nil {
		t.Fatalf("deployment replica was not recreated: %v", err)
	}
}

func TestDeletePodWithNegativeGracePeriodIsBadRequest(t *testing.T) {
	st := newStopTestStore(t)
	srv := &Server{config: Config{Store: st, QuadletDir: t.TempDir()}}
	if _, err := st.CreatePod(simplePodForStopTest()); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	rec := deletePodRequest(t, srv, "app", "", `{"gracePeriodSeconds":-1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("negative grace period delete status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestNegativeTerminationGracePeriodRejectedWith422(t *testing.T) {
	st := newStopTestStore(t)
	srv := &Server{config: Config{Store: st, QuadletDir: t.TempDir()}}
	body := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"negative","namespace":"default"},"spec":{"containers":[{"name":"app","image":"example.com/app:1"}],"terminationGracePeriodSeconds":-1}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/default/pods", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handlePods(rec, req, "default", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("negative terminationGracePeriodSeconds status = %d, body %s", rec.Code, rec.Body.String())
	}
	var status metav1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !strings.Contains(status.Message, "terminationGracePeriodSeconds") {
		t.Fatalf("status message = %q, want terminationGracePeriodSeconds", status.Message)
	}
}

func TestDeploymentGracePeriodChangeRolls(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)
	oldContent := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	oldHash := labelValueForTest(oldContent)
	if !strings.Contains(oldContent, "PodmanArgs=--stop-timeout=30\n") {
		t.Fatalf("initial deployment unit missing default stop timeout:\n%s", oldContent)
	}
	oldAsync := replaceInstanceAsync
	replaceInstanceAsync = false
	t.Cleanup(func() { replaceInstanceAsync = oldAsync })
	var stops, starts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { starts = append(starts, "restart "+name) }
	srv.daemonReloadHook = func() error { return nil }

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"terminationGracePeriodSeconds":260}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	newContent := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	if !strings.Contains(newContent, "PodmanArgs=--stop-timeout=260\n") || !strings.Contains(newContent, "TimeoutStopSec=275\n") {
		t.Fatalf("new grace period not rendered:\n%s", newContent)
	}
	if labelValueForTest(newContent) == oldHash {
		t.Fatalf("grace change kept template hash %s", oldHash)
	}
	if !hasCall(stops, "default_web-0.service") && !hasCall(starts, "default_web-0.service") {
		t.Fatalf("grace change did not replace the deployment instance: stops=%v starts=%v", stops, starts)
	}
}

func labelValueForTest(content string) string {
	prefix := "Label=" + quadlet.TemplateHashLabel + "="
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}

func TestWriteQuadletFilesTrackedSplitPreStopUpgradeIsNoRestart(t *testing.T) {
	dir := t.TempDir()
	if err := quadlet.SetHookBinary("/usr/local/bin/q8s"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { quadlet.SetHookBinary("") })
	pod := simplePodForStopTest()
	pod.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
	}
	newContent, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	oldContent := strings.Replace(string(newContent), "PodmanArgs=--stop-timeout=30\n", "", 1)
	oldHash := labelValueForTest(string(newContent))
	if oldHash == "" {
		t.Fatal("rendered preStop unit has no template hash")
	}
	oldContent = strings.Replace(oldContent, oldHash, "0123456789ab", 1)
	const name = "default_app.container"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(oldContent), 0644); err != nil {
		t.Fatal(err)
	}
	changed, metadataOnly, hostsOnly, err := writeQuadletFilesTrackedSplit(dir, map[string][]byte{name: newContent})
	if err != nil {
		t.Fatalf("writeQuadletFilesTrackedSplit: %v", err)
	}
	if !changed[name] || !metadataOnly[name] || hostsOnly[name] {
		t.Fatalf("preStop upgrade classification: changed=%v metadataOnly=%v hostsOnly=%v", changed, metadataOnly, hostsOnly)
	}
	got := readQuadletFile(t, dir, name)
	if strings.Count(got, "TimeoutStopSec=") != 1 {
		t.Fatalf("preStop upgrade wrote duplicate TimeoutStopSec lines:\n%s", got)
	}
}

func TestPodAppContainerNamesSkipsPreStop(t *testing.T) {
	hook := &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
	spec := &corev1.PodSpec{Containers: []corev1.Container{
		{Name: "app", Image: "demo-app:1"},
		{Name: "db", Image: "demo-db:1", Lifecycle: hook},
	}}
	got := podAppContainerNames("demo", "web", spec)
	if len(got) != 1 || got[0] != names.Host(names.KindPodContainer, "demo", "web", "app") {
		t.Fatalf("names = %v, want only the container without preStop", got)
	}
	single := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "demo-app:1", Lifecycle: hook}}}
	if got := podAppContainerNames("demo", "one", single); len(got) != 0 {
		t.Fatalf("single preStop container = %v, want none", got)
	}
}
