package server

import (
	"bytes"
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

	"q8s/internal/quadlet"
	"q8s/internal/systemd"
)

// patchPodMetadata sends a merge PATCH for one pod through the real handler.
func patchPodMetadata(t *testing.T, srv *Server, ns, name string, body map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal patch: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/namespaces/"+ns+"/pods/"+name, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	srv.handlePods(rec, req, ns, name)
	return rec
}

// recordUnitCalls installs the hooks that observe what a write asks systemd to
// do. The daemon reload is counted separately: a metadata-only label or
// annotation change still needs one so the generated units pick up the file.
func recordUnitCalls(srv *Server) (*[]string, *[]string, *int) {
	var starts, restarts []string
	reloads := 0
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
	srv.daemonReloadHook = func() error { reloads++; return nil }
	return &starts, &restarts, &reloads
}

// TestLabelPatchOnRunningPodDoesNotRestart pins tic-2a91: a label change on a
// standalone pod is metadata-only. The quadlet file keeps the new label (it is
// the recovery source), but the running container is not restarted, because
// podman cannot change labels on a running container and Kubernetes never
// restarts a pod for a label change.
func TestLabelPatchOnRunningPodDoesNotRestart(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	created, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "labelled",
			Namespace: "default",
			Labels:    map[string]string{"app": "demo"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	srv.generatePodQuadlet(created)
	st.UpdatePodPhase("default", "labelled", corev1.PodRunning, "")

	starts, restarts, reloads := recordUnitCalls(srv)

	rec := patchPodMetadata(t, srv, "default", "labelled", map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"example.com/tier": "backend"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	content := readQuadletFile(t, srv.config.QuadletDir, "default_labelled.container")
	for _, want := range []string{"Label=app=demo", "Label=example.com/tier=backend"} {
		if !strings.Contains(content, want) {
			t.Errorf("quadlet file is missing %q:\n%s", want, content)
		}
	}
	if len(*restarts) != 0 {
		t.Errorf("label patch restarted units: %v", *restarts)
	}
	if len(*starts) != 0 {
		t.Errorf("label patch started units: %v", *starts)
	}
	if *reloads == 0 {
		t.Error("label patch did not daemon-reload after rewriting the unit")
	}
}

// A Deployment instance pod patched directly with kubectl label is a pod
// object path too, so it follows the same metadata-only rule. A template
// label change still rolls the instance (see the rollout test below).
func TestLabelPatchOnDeploymentInstancePodDoesNotRestart(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	st.UpdatePodPhase("default", "web-0", corev1.PodRunning, "")

	starts, restarts, reloads := recordUnitCalls(srv)

	rec := patchPodMetadata(t, srv, "default", "web-0", map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"example.com/tier": "backend"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	content := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	if !strings.Contains(content, "Label=example.com/tier=backend") {
		t.Errorf("instance quadlet file is missing the new label:\n%s", content)
	}
	if len(*restarts) != 0 {
		t.Errorf("instance label patch restarted units: %v", *restarts)
	}
	if len(*starts) != 0 {
		t.Errorf("instance label patch started units: %v", *starts)
	}
	if *reloads == 0 {
		t.Error("instance label patch did not daemon-reload after rewriting the unit")
	}

	// The store is the source of truth for selectors and endpoints.
	pod, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod web-0: %v", err)
	}
	if pod.Labels["example.com/tier"] != "backend" {
		t.Errorf("stored instance labels = %v, want the patched label", pod.Labels)
	}
}

// A Deployment pod-template label change is not metadata-only: it is a
// rollout, so the instance units are re-rendered and replaced as before.
func TestDeploymentTemplateLabelChangeStillRolls(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)

	var stops, starts, restarts []string
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }

	rec := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"metadata":{"labels":{"example.com/tier":"backend"}}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	content := readQuadletFile(t, srv.config.QuadletDir, "default_web-0.container")
	if !strings.Contains(content, "Label=example.com/tier=backend") {
		t.Errorf("template label change did not re-render the instance:\n%s", content)
	}
	if !hasCall(stops, "default_web-0.service") || !hasCall(starts, "default_web-0.service") {
		t.Errorf("template label change did not roll the instance: stops %v starts %v", stops, starts)
	}
}

// A pod-shaped workload renders the pod's user labels twice: as
// PodmanArgs=--label= lines on the .pod and as Label= lines on every member
// container. A label-only change rewrites all of them without a restart.
func TestLabelPatchOnPodShapeDoesNotRestart(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	created, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "duo",
			Namespace: "default",
			Labels:    map[string]string{"app": "demo"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "app", Image: "busybox:1"},
			{Name: "sidecar", Image: "busybox:1"},
		}},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	srv.generatePodQuadlet(created)
	st.UpdatePodPhase("default", "duo", corev1.PodRunning, "")

	before := map[string]string{
		"default_duo.pod":               readQuadletFile(t, srv.config.QuadletDir, "default_duo.pod"),
		"default_duo_app.container":     readQuadletFile(t, srv.config.QuadletDir, "default_duo_app.container"),
		"default_duo_sidecar.container": readQuadletFile(t, srv.config.QuadletDir, "default_duo_sidecar.container"),
	}

	starts, restarts, reloads := recordUnitCalls(srv)

	rec := patchPodMetadata(t, srv, "default", "duo", map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"example.com/tier": "backend"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	podFile := readQuadletFile(t, srv.config.QuadletDir, "default_duo.pod")
	if !strings.Contains(podFile, "PodmanArgs=--label=example.com/tier=backend") {
		t.Errorf("the .pod file is missing the new PodmanArgs label:\n%s", podFile)
	}
	for name := range before {
		after := readQuadletFile(t, srv.config.QuadletDir, name)
		if got, want := string(quadlet.StripUserMetadata([]byte(after))), string(quadlet.StripUserMetadata([]byte(before[name]))); got != want {
			t.Errorf("%s changed outside its user metadata lines:\nbefore:\n%s\nafter:\n%s", name, before[name], after)
		}
	}
	if len(*restarts) != 0 || len(*starts) != 0 {
		t.Errorf("pod-shape label patch touched units: starts %v restarts %v", *starts, *restarts)
	}
	if *reloads == 0 {
		t.Error("pod-shape label patch did not daemon-reload")
	}
}

// A plain user annotation change on a pod object is metadata-only too. q8s
// renders annotations only for Deployment-owned pods, so this is the case
// where an Annotation= line exists at all.
func TestAnnotationPatchOnDeploymentInstancePodDoesNotRestart(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "annotated", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"app": "web"},
					Annotations: map[string]string{"example.com/build": "1"},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	st.UpdatePodPhase("default", "annotated-0", corev1.PodRunning, "")

	starts, restarts, reloads := recordUnitCalls(srv)

	rec := patchPodMetadata(t, srv, "default", "annotated-0", map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{"example.com/build": "2"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	content := readQuadletFile(t, srv.config.QuadletDir, "default_annotated-0.container")
	if !strings.Contains(content, "Annotation=example.com/build=2") {
		t.Errorf("instance quadlet file is missing the new annotation:\n%s", content)
	}
	if len(*restarts) != 0 || len(*starts) != 0 {
		t.Errorf("annotation patch touched units: starts %v restarts %v", *starts, *restarts)
	}
	if *reloads == 0 {
		t.Error("annotation patch did not daemon-reload")
	}
}

// A q8s.io/* annotation drives the rendered container (here the ulimit
// lines), so changing it is not metadata-only and still restarts the unit.
func TestQ8sAnnotationChangeOnDeploymentInstanceRestarts(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	one := int32(1)
	created, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ulimited", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	st.UpdatePodPhase("default", "ulimited-0", corev1.PodRunning, "")

	_, restarts, _ := recordUnitCalls(srv)

	rec := patchPodMetadata(t, srv, "default", "ulimited-0", map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{quadlet.AnnotationUlimits: "nofile=1024"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	if !hasCall(*restarts, "default_ulimited-0.service") {
		t.Errorf("q8s.io annotation change did not restart the unit: restarts %v", *restarts)
	}
}

// startupReconcileServer stores one labelled pod, writes its unit through the
// normal render path, and installs hooks plus an "active" unit state so the
// startup reconcile's restart pass is observable without systemd.
func startupReconcileServer(t *testing.T) (*Server, string) {
	t.Helper()
	st, srv := newReplicaTestServer(t)
	created, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stored",
			Namespace: "default",
			Labels:    map[string]string{"app": "demo", "example.com/tier": "backend"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	srv.generatePodQuadlet(created)
	srv.config.UnitState = func(string) (*systemd.UnitState, error) {
		return &systemd.UnitState{Active: "active"}, nil
	}
	return srv, srv.config.QuadletDir
}

// TestReconcileRewritesUserLabelOnlyWithoutRestart pins the startup half of
// tic-2a91: a file that differs from the current render only in a user Label=
// line is rewritten silently. An image difference is not metadata-only and
// restarts the active unit as before.
func TestReconcileRewritesUserLabelOnlyWithoutRestart(t *testing.T) {
	t.Run("label only", func(t *testing.T) {
		srv, quadletDir := startupReconcileServer(t)
		path := filepath.Join(quadletDir, "default_stored.container")
		stale, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read unit: %v", err)
		}
		staleText := strings.Replace(string(stale), "Label=example.com/tier=backend", "Label=example.com/tier=frontend", 1)
		if staleText == string(stale) {
			t.Fatalf("stale unit has no user label to change:\n%s", stale)
		}
		if err := os.WriteFile(path, []byte(staleText), 0644); err != nil {
			t.Fatalf("write stale unit: %v", err)
		}

		var restarts []string
		reloads := 0
		srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
		srv.daemonReloadHook = func() error { reloads++; return nil }

		srv.ReconcileQuadlets()

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read rewritten unit: %v", err)
		}
		if !strings.Contains(string(got), "Label=example.com/tier=backend") || strings.Contains(string(got), "Label=example.com/tier=frontend") {
			t.Fatalf("reconcile did not rewrite the user label:\n%s", got)
		}
		if len(restarts) != 0 {
			t.Errorf("label-only reconcile restarted units: %v", restarts)
		}
		if reloads == 0 {
			t.Error("label-only reconcile did not daemon-reload")
		}
	})

	t.Run("image change", func(t *testing.T) {
		srv, quadletDir := startupReconcileServer(t)
		pod, err := srv.config.Store.GetPod("default", "stored")
		if err != nil {
			t.Fatalf("GetPod: %v", err)
		}
		updated := pod.DeepCopy()
		updated.Spec.Containers[0].Image = "busybox:2"
		if _, err := srv.config.Store.UpdatePod(updated); err != nil {
			t.Fatalf("UpdatePod: %v", err)
		}

		var restarts []string
		srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
		srv.daemonReloadHook = func() error { return nil }

		srv.ReconcileQuadlets()

		got := readQuadletFile(t, quadletDir, "default_stored.container")
		if !strings.Contains(got, "Image=busybox:2") {
			t.Fatalf("reconcile did not write the new image:\n%s", got)
		}
		if !hasCall(restarts, "default_stored.service") {
			t.Errorf("image change did not restart the active unit: restarts %v", restarts)
		}
	})
}
