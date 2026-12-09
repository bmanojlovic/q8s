package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

func cwBoolPointer(v bool) *bool { return &v }

func newCWTestServer(t *testing.T) (*store.Store, *Server) {
	t.Helper()
	base := t.TempDir()
	st := store.New()
	srv := &Server{config: Config{
		Store:      st,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(base, "configmaps"),
	}}
	return st, srv
}

func cwSecretEnvSpec(secret, key string, optional bool) corev1.PodSpec {
	return corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:  "app",
			Image: "demo-app:1",
			Env: []corev1.EnvVar{{
				Name: "DEMO_TOKEN",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret},
					Key:                  key,
					Optional:             cwBoolPointer(optional),
				}},
			}},
		}},
	}
}

func cwCreateSecret(t *testing.T, st *store.Store, ns, name string, data map[string]string) *corev1.Secret {
	t.Helper()
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	if len(data) > 0 {
		sec.Data = make(map[string][]byte, len(data))
		for k, v := range data {
			sec.Data[k] = []byte(v)
		}
	}
	created, err := st.CreateSecret(sec)
	if err != nil {
		t.Fatalf("CreateSecret %s/%s: %v", ns, name, err)
	}
	return created
}

func cwGetPod(t *testing.T, st *store.Store, ns, name string) *corev1.Pod {
	t.Helper()
	pod, err := st.GetPod(ns, name)
	if err != nil {
		t.Fatalf("GetPod %s/%s: %v", ns, name, err)
	}
	return pod
}

func cwAssertPodWait(t *testing.T, pod *corev1.Pod, reason, message string) {
	t.Helper()
	if pod.Status.Phase != corev1.PodPending {
		t.Fatalf("pod %s phase = %q, want Pending", pod.Name, pod.Status.Phase)
	}
	gotReason, gotMessage, ok := configWaitFromPod(pod)
	if !ok {
		t.Fatalf("pod %s carries no config wait marker: %+v", pod.Name, pod.Status.Conditions)
	}
	if gotReason != reason || gotMessage != message {
		t.Fatalf("pod %s marker = %q/%q, want %q/%q", pod.Name, gotReason, gotMessage, reason, message)
	}
	if len(pod.Status.ContainerStatuses) == 0 {
		t.Fatalf("pod %s has no container statuses", pod.Name)
	}
	cs := pod.Status.ContainerStatuses[0]
	if cs.State.Waiting == nil || cs.State.Waiting.Reason != reason || cs.State.Waiting.Message != message {
		t.Fatalf("pod %s container state = %+v, want waiting %q/%q", pod.Name, cs.State, reason, message)
	}
	if cs.Ready {
		t.Fatalf("pod %s container is Ready while waiting for configuration", pod.Name)
	}
}

func TestConfigRefWaitDeploymentMissingSecret(t *testing.T) {
	st, srv := newCWTestServer(t)
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "supervisor", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "supervisor"}},
				Spec:       cwSecretEnvSpec("ha-supervisor-token", "token", false),
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)

	containerFile := filepath.Join(srv.config.QuadletDir, "default_supervisor-0.container")
	if fileExists(t, containerFile) {
		t.Fatalf("deployment instance was rendered before its Secret existed")
	}
	pod := cwGetPod(t, st, "default", "supervisor-0")
	cwAssertPodWait(t, pod, configWaitEnvReason, `secret "ha-supervisor-token" not found`)

	// The status sync has no unit to observe and must keep the waiting state.
	st.UpdatePodPhase("default", "supervisor-0", corev1.PodPending, "")
	st.UpdatePodContainerPhases("default", "supervisor-0", corev1.PodPending, nil)
	pod = cwGetPod(t, st, "default", "supervisor-0")
	cwAssertPodWait(t, pod, configWaitEnvReason, `secret "ha-supervisor-token" not found`)

	cwCreateSecret(t, st, "default", "ha-supervisor-token", map[string]string{"token": "s3cr3t"})
	// The existing PVC wait pass also retries configuration waits, so one
	// sync-loop callback covers both.
	srv.StartPodsWaitingForClaims()

	if !fileExists(t, containerFile) {
		t.Fatalf("deployment instance was not rendered after the Secret appeared")
	}
	pod = cwGetPod(t, st, "default", "supervisor-0")
	if podWaitingForConfig(pod) {
		t.Fatalf("config wait marker was not cleared: %+v", pod.Status.Conditions)
	}
	if want := []string{"default_supervisor-0.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
	srv.StartPodsWaitingForClaims()
	if !reflect.DeepEqual(starts, []string{"default_supervisor-0.service"}) {
		t.Fatalf("second pass restarted the rendered deployment instance: %v", starts)
	}
}

func TestConfigRefWaitMissingSecretKey(t *testing.T) {
	st, srv := newCWTestServer(t)
	sec := cwCreateSecret(t, st, "default", "creds", map[string]string{"other": "value"})

	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       cwSecretEnvSpec("creds", "token", false),
	})
	path := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, path) {
		t.Fatalf("pod was rendered while its Secret key was missing")
	}
	cwAssertPodWait(t, cwGetPod(t, st, "default", "app"), configWaitEnvReason,
		"couldn't find key token in Secret default/creds")

	sec.Data["token"] = []byte("value")
	if _, err := st.UpdateSecret(sec); err != nil {
		t.Fatalf("UpdateSecret: %v", err)
	}
	srv.StartPodsWaitingForConfigRefs()

	if !fileExists(t, path) {
		t.Fatalf("pod was not rendered after its Secret key was added")
	}
	if podWaitingForConfig(cwGetPod(t, st, "default", "app")) {
		t.Fatalf("config wait marker was not cleared after the key appeared")
	}
}

func TestConfigRefWaitBarePodMissingConfigMap(t *testing.T) {
	st, srv := newCWTestServer(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "app",
			Image: "demo-app:1",
			EnvFrom: []corev1.EnvFromSource{{
				ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "settings"},
				},
			}},
		}}},
	}
	postPodDirect(t, srv, pod)

	path := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, path) {
		t.Fatalf("pod was rendered before its ConfigMap existed")
	}
	cwAssertPodWait(t, cwGetPod(t, st, "default", "app"), configWaitEnvReason,
		`configmap "settings" not found`)

	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "default"},
		Data:       map[string]string{"TOKEN": "value"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	srv.StartPodsWaitingForConfigRefs()
	if !fileExists(t, path) {
		t.Fatalf("pod was not rendered after its ConfigMap existed")
	}
}

func TestConfigRefWaitOptionalSecretStarts(t *testing.T) {
	st, srv := newCWTestServer(t)
	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       cwSecretEnvSpec("missing", "token", true),
	})
	if !fileExists(t, filepath.Join(srv.config.QuadletDir, "default_app.container")) {
		t.Fatalf("pod with an optional missing Secret was not rendered")
	}
	if podWaitingForConfig(cwGetPod(t, st, "default", "app")) {
		t.Fatalf("optional Secret reference wrote a wait marker")
	}
}

func TestConfigRefWaitMissingSecretVolume(t *testing.T) {
	st := store.New()
	base := t.TempDir()
	srv := &Server{config: Config{
		Store:      st,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(base, "configmaps"),
	}}
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:         "app",
				Image:        "demo-app:1",
				VolumeMounts: []corev1.VolumeMount{{Name: "creds", MountPath: "/creds"}},
			}},
			Volumes: []corev1.Volume{{
				Name: "creds",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: "ha-supervisor-token",
				}},
			}},
		},
	})

	path := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, path) {
		t.Fatalf("pod with a missing Secret volume was rendered")
	}
	cwAssertPodWait(t, cwGetPod(t, st, "default", "app"), configWaitVolumeReason,
		`secret "ha-supervisor-token" not found`)

	cwCreateSecret(t, st, "default", "ha-supervisor-token", map[string]string{"token": "value"})
	srv.StartPodsWaitingForConfigRefs()

	if !fileExists(t, path) {
		t.Fatalf("pod was not rendered after its Secret volume source existed")
	}
	if want := []string{"default_app.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
	if podWaitingForConfig(cwGetPod(t, st, "default", "app")) {
		t.Fatalf("config wait marker was not cleared after the volume source appeared")
	}
}

func TestConfigRefWaitEnvFromMissingSecret(t *testing.T) {
	st, srv := newCWTestServer(t)
	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "app",
			Image: "demo-app:1",
			EnvFrom: []corev1.EnvFromSource{{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "creds"},
				},
			}},
		}}},
	})
	cwAssertPodWait(t, cwGetPod(t, st, "default", "app"), configWaitEnvReason,
		`secret "creds" not found`)
	if fileExists(t, filepath.Join(srv.config.QuadletDir, "default_app.container")) {
		t.Fatalf("pod was rendered while its envFrom Secret was missing")
	}
}

func TestConfigRefWaitJobMissingSecret(t *testing.T) {
	st, srv := newCWTestServer(t)
	job, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "once", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: cwSecretEnvSpec("creds", "token", false),
		}},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	srv.generateJobQuadlet(job)
	containerFile := filepath.Join(srv.config.QuadletDir, "default_once__job.container")
	if fileExists(t, containerFile) {
		t.Fatalf("job was rendered before its Secret existed")
	}
	stored, err := st.GetJob("default", "once")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !jobWaitingForConfig(stored) {
		t.Fatalf("job carries no config wait marker: %+v", stored.Status.Conditions)
	}
	reason, message, _ := jobConfigWaitFromStatus(stored)
	if reason != configWaitEnvReason || message != `secret "creds" not found` {
		t.Fatalf("job marker = %q/%q", reason, message)
	}
	derived := srv.jobPodObjectFor(stored, nil)
	cwAssertPodWait(t, derived, configWaitEnvReason, `secret "creds" not found`)

	cwCreateSecret(t, st, "default", "creds", map[string]string{"token": "value"})
	srv.StartPodsWaitingForConfigRefs()

	if !fileExists(t, containerFile) {
		t.Fatalf("job was not rendered after its Secret existed")
	}
	if want := []string{"default_once__job.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
	stored, err = st.GetJob("default", "once")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jobWaitingForConfig(stored) {
		t.Fatalf("job config wait marker was not cleared: %+v", stored.Status.Conditions)
	}
}

func TestConfigRefWaitSecretHandlerRetry(t *testing.T) {
	_, srv := newCWTestServer(t)
	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       cwSecretEnvSpec("creds", "token", false),
	})
	path := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, path) {
		t.Fatalf("pod was rendered before its Secret existed")
	}

	body := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"creds","namespace":"default"},"stringData":{"token":"value"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/default/secrets", strings.NewReader(body))
	srv.handleSecrets(rec, req, "default", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create Secret status = %d, body %s", rec.Code, rec.Body.String())
	}
	if !fileExists(t, path) {
		t.Fatalf("Secret create did not retry the waiting pod")
	}
}

func TestConfigRefWaitTableStatus(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "app",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: configWaitEnvReason, Message: `secret "creds" not found`}},
			}},
		},
	}
	tbl := podsToTable([]*corev1.Pod{pod}, "1")
	if got := tbl.Rows[0].Cells[2]; got != configWaitEnvReason {
		t.Fatalf("STATUS cell = %v, want %q", got, configWaitEnvReason)
	}
}

func TestConfigRefWaitSecretVolumeDirectory(t *testing.T) {
	// Guard the volume test against a future naming change: the check must
	// look at the object in the store, not at a file path.
	if got, _ := quadlet.VolumeHostDir("/run/q8s/configmaps", "default", "app", &corev1.Volume{
		Name:         "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "creds"}},
	}); got != "/run/q8s/secrets/default/creds" {
		t.Fatalf("unexpected Secret volume directory %q", got)
	}
}

// TestConfigRefWaitMissingProjectedSource: a projected volume waits for its
// non-optional Secret source like a plain secret volume (tic-2b41), while an
// optional ConfigMap source and the virtual kube-root-ca.crt never hold it.
func TestConfigRefWaitMissingProjectedSource(t *testing.T) {
	st := store.New()
	base := t.TempDir()
	srv := &Server{config: Config{
		Store:      st,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(base, "configmaps"),
	}}
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	optional := true

	postPodDirect(t, srv, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:         "app",
				Image:        "demo-app:1",
				VolumeMounts: []corev1.VolumeMount{{Name: "bundle", MountPath: "/bundle"}},
			}},
			Volumes: []corev1.Volume{{
				Name: "bundle",
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "maybe"}, Optional: &optional}},
						{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Items: []corev1.KeyToPath{{Key: "token", Path: "token"}}}},
					},
				}},
			}},
		},
	})

	path := filepath.Join(srv.config.QuadletDir, "default_app.container")
	if fileExists(t, path) {
		t.Fatalf("pod with a missing projected Secret source was rendered")
	}
	cwAssertPodWait(t, cwGetPod(t, st, "default", "app"), configWaitVolumeReason, `secret "creds" not found`)

	// The Secret exists but lacks the listed key: still waiting.
	cwCreateSecret(t, st, "default", "creds", map[string]string{"other": "x"})
	srv.StartPodsWaitingForConfigRefs()
	if fileExists(t, path) {
		t.Fatalf("pod was rendered although the projected item key is missing")
	}

	if err := st.DeleteSecret("default", "creds"); err != nil {
		t.Fatal(err)
	}
	cwCreateSecret(t, st, "default", "creds", map[string]string{"token": "value"})
	srv.StartPodsWaitingForConfigRefs()
	if !fileExists(t, path) {
		t.Fatalf("pod was not rendered after its projected Secret source existed")
	}
	if want := []string{"default_app.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
}
