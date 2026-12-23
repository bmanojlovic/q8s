package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// podShapeDeployment is a Deployment whose pod shape matches the reported
// case: one init container, the app container and a sidecar.
func podShapeDeployment(name string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{
					Name:    "prepare",
					Image:   "busybox:1.36",
					Command: []string{"sh", "-c", "true"},
				}},
				Containers: []corev1.Container{
					{Name: "app", Image: "demo-app:1"},
					{Name: "socket-proxy", Image: "demo-proxy:1"},
				},
			}},
		},
	}
}

func patchDeploymentBody(t *testing.T, srv *Server, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch,
		"/apis/apps/v1/namespaces/default/deployments/"+name, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/strategic-merge-patch+json")
	srv.handleDeployments(rec, req, "default", name)
	return rec
}

func putDeployment(t *testing.T, srv *Server, name string, dep *appsv1.Deployment) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(dep)
	if err != nil {
		t.Fatalf("marshal deployment: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut,
		"/apis/apps/v1/namespaces/default/deployments/"+name, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	srv.handleDeployments(rec, req, "default", name)
	return rec
}

func readQuadletFile(t *testing.T, dir, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(content)
}

// A pod template change replaces every instance as a whole, as a rollout does
// in Kubernetes: all member units and the .pod service stop before any of them
// starts again, so the init containers run again before the app (tic-e7ca).
func TestDeploymentTemplateChangeReplacesWholeInstance(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(podShapeDeployment("homeassistant", one))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	// The previous incarnation is up, so the status reset is observable.
	st.UpdatePodPhase("default", "homeassistant-0", corev1.PodRunning, "")

	var stops, starts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	// Only the sidecar's environment changes, as in the reported case.
	rec := patchDeploymentBody(t, srv, "homeassistant",
		`{"spec":{"template":{"spec":{"containers":[{"name":"socket-proxy","image":"demo-proxy:1","env":[{"name":"FOO","value":"bar"}]}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := readQuadletFile(t, srv.config.QuadletDir, "default_homeassistant-0_socket-proxy.container"); !strings.Contains(got, "FOO=bar") {
		t.Fatalf("socket-proxy quadlet missing the new env:\n%s", got)
	}

	wantStops := []string{
		"default_homeassistant-0-pod.service",
		"default_homeassistant-0_prepare.service",
		"default_homeassistant-0_app.service",
		"default_homeassistant-0_socket-proxy.service",
	}
	for _, want := range wantStops {
		if !hasCall(stops, want) {
			t.Errorf("template change did not stop %s, stops %v", want, stops)
		}
		if !hasCall(starts, want) {
			t.Errorf("template change did not start %s again, starts %v", want, starts)
		}
	}
	// The init container has to run again before the app starts.
	initStart := callIndex(starts, "default_homeassistant-0_prepare.service")
	appStart := callIndex(starts, "default_homeassistant-0_app.service")
	if initStart < 0 || appStart < 0 || initStart > appStart {
		t.Errorf("init container did not start before the app: starts %v", starts)
	}
	if podStart := callIndex(starts, "default_homeassistant-0-pod.service"); podStart < 0 || podStart > initStart {
		t.Errorf("the .pod service did not start first: starts %v", starts)
	}

	// The stored pod starts fresh: no container status of the replaced pod.
	pod, err := st.GetPod("default", "homeassistant-0")
	if err != nil {
		t.Fatalf("GetPod homeassistant-0: %v", err)
	}
	if pod.Status.Phase != corev1.PodPending {
		t.Errorf("replaced pod phase = %q, want Pending", pod.Status.Phase)
	}
	if len(pod.Status.ContainerStatuses) != 0 || len(pod.Status.InitContainerStatuses) != 0 {
		t.Errorf("replaced pod kept container statuses: %v / %v",
			pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses)
	}
}

// An unchanged re-apply restarts nothing.
func TestUnchangedDeploymentReapplyTouchesNoUnit(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(podShapeDeployment("homeassistant", one))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	dep, err := st.GetDeployment("default", "homeassistant")
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}

	var stops, starts, restarts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }

	if rec := putDeployment(t, srv, "homeassistant", dep); rec.Code != http.StatusOK {
		t.Fatalf("put status = %d, body %s", rec.Code, rec.Body.String())
	}
	if len(stops) != 0 || len(starts) != 0 || len(restarts) != 0 {
		t.Errorf("unchanged re-apply touched units: stops %v starts %v restarts %v", stops, starts, restarts)
	}
}

// A replica count change only touches the new or dropped instances.
func TestDeploymentReplicaChangeLeavesExistingInstance(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(podShapeDeployment("homeassistant", one))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)

	var stops, starts, restarts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }

	rec := patchDeploymentBody(t, srv, "homeassistant", `{"spec":{"replicas":2}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	for _, call := range append(append([]string{}, stops...), restarts...) {
		if strings.Contains(call, "homeassistant-0") {
			t.Errorf("replica change touched the existing instance: %s", call)
		}
	}
	// The new instance is started, the existing one is not.
	for _, call := range starts {
		if strings.Contains(call, "homeassistant-0") {
			t.Errorf("replica change started the existing instance: %s", call)
		}
	}
	if !hasCall(starts, "default_homeassistant-1_app.service") {
		t.Errorf("new instance was not started, starts %v", starts)
	}
}

// A single-container instance still restarts its one container, and its status
// is reset too, so the status describes the new container.
func TestSingleContainerDeploymentTemplateChangeRestartsAndResets(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "solo", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	st.UpdatePodPhase("default", "solo-0", corev1.PodRunning, "")

	var stops, starts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	rec := patchDeploymentBody(t, srv, "solo",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"demo-app:2"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"stops", "starts"} {
		calls := stops
		if want == "starts" {
			calls = starts
		}
		if !hasCall(calls, "default_solo-0.service") {
			t.Errorf("template change did not %s the container, calls %v", want, calls)
		}
	}
	pod, err := st.GetPod("default", "solo-0")
	if err != nil {
		t.Fatalf("GetPod solo-0: %v", err)
	}
	if pod.Status.Phase != corev1.PodPending || len(pod.Status.ContainerStatuses) != 0 {
		t.Errorf("single-container instance was not reset: phase %q statuses %v",
			pod.Status.Phase, pod.Status.ContainerStatuses)
	}
}

// A write that both scales and changes the template rolls the instances that
// stay, not just the new ones.
func TestDeploymentScaleAndTemplateChangeRollsKeptInstances(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(podShapeDeployment("homeassistant", one))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)

	var stops, starts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	rec := patchDeploymentBody(t, srv, "homeassistant",
		`{"spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"app","image":"demo-app:2"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	// The kept instance is replaced as a whole...
	for _, want := range []string{
		"default_homeassistant-0-pod.service",
		"default_homeassistant-0_prepare.service",
		"default_homeassistant-0_app.service",
		"default_homeassistant-0_socket-proxy.service",
	} {
		if !hasCall(stops, want) {
			t.Errorf("kept instance unit %s was not stopped, stops %v", want, stops)
		}
		if !hasCall(starts, want) {
			t.Errorf("kept instance unit %s was not started, starts %v", want, starts)
		}
	}
	if got := readQuadletFile(t, srv.config.QuadletDir, "default_homeassistant-0_app.container"); !strings.Contains(got, "demo-app:2") {
		t.Errorf("kept instance still renders the old template:\n%s", got)
	}
	// ... and the new instance is started from the new template.
	if !hasCall(starts, "default_homeassistant-1_app.service") {
		t.Errorf("new instance was not started, starts %v", starts)
	}
}

// A replacement reloads systemd before it stops the old units. Between a stop
// and a later reload, systemd still holds the old unit definition, so a
// connection on a socket-activated port would start the service again from
// the old ExecStart and the new template would never apply.
func TestDeploymentTemplateChangeReloadsBeforeStop(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(podShapeDeployment("web", one))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)

	var calls []string
	srv.daemonReloadHook = func() error { calls = append(calls, "reload"); return nil }
	srv.stopUnitHook = func(name string) { calls = append(calls, "stop "+name) }
	srv.startUnitHook = func(name string) { calls = append(calls, "start "+name) }

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"demo-app:2"}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	firstStop, lastReload := -1, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "stop ") && firstStop < 0 {
			firstStop = i
		}
		if c == "reload" {
			lastReload = i
		}
	}
	if firstStop < 0 || lastReload < 0 {
		t.Fatalf("expected a reload and stops, calls %v", calls)
	}
	if lastReload > firstStop {
		t.Fatalf("daemon-reload ran after the first stop (old definition window), calls %v", calls)
	}
}
