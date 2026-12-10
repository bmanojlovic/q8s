package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/pod-security-admission/api"
	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/pkg/install"
)

// newPodSecurityTestServer builds a Server without TLS for the pure
// evaluation tests. The store is real, so namespace labels and PVCs are read
// through it exactly as in production.
func newPodSecurityTestServer(t *testing.T, cfg install.PodSecurityConfig) (*Server, *store.Store) {
	t.Helper()
	st := store.New()
	srv := &Server{config: Config{
		Store:       st,
		PodSecurity: cfg.Normalized(),
		QuadletDir:  t.TempDir(),
		ConfigDir:   filepath.Join(t.TempDir(), "configmaps"),
		Devices:     map[string]string{"example.com/ttyUSB0": "/dev/ttyUSB0"},
	}}
	return srv, st
}

func createPodSecurityNamespace(t *testing.T, st *store.Store, name string, labels map[string]string) {
	t.Helper()
	if _, err := st.CreateNamespace(&corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}); err != nil {
		t.Fatalf("create namespace %s: %v", name, err)
	}
}

// TestPodSecurityEvaluator is the table test of the evaluator wrapper: levels,
// versions, the configured defaults and the q8s extras.
func TestPodSecurityEvaluator(t *testing.T) {
	hostpathPVC := hostPathPVC("data", "team")
	devicePod := hostAccessPod("device", "team")
	devicePod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("example.com/ttyUSB0"): {},
	}
	attachAll := hostAccessPod("attach", "team")
	attachAll.Annotations = map[string]string{quadlet.AnnotationAttachAllNetworks: "true"}

	cases := []struct {
		name        string
		config      install.PodSecurityConfig
		namespace   string
		labels      map[string]string
		pod         *corev1.Pod
		wantEnforce string // "" means allowed
		wantWarn    string
	}{
		{
			name:        "unlabelled namespace uses the baseline default",
			pod:         hostNetworkPod("host-net", "team"),
			wantEnforce: `violates PodSecurity "baseline:latest": host namespaces`,
		},
		{
			name:   "privileged label allows host access",
			labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"},
			pod:    hostNetworkPod("host-net", "team"),
		},
		{
			name:        "restricted label needs runAsNonRoot",
			labels:      map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
			pod:         hostAccessPod("plain", "team"),
			wantEnforce: "runAsNonRoot != true",
		},
		{
			name:   "restricted label allows a compliant pod",
			labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
			pod:    restrictedPod("compliant", "team"),
		},
		{
			name:        "configured enforce default applies to an unlabelled namespace",
			config:      install.PodSecurityConfig{Enforce: "restricted"},
			pod:         hostAccessPod("plain", "team"),
			wantEnforce: `violates PodSecurity "restricted:latest":`,
		},
		{
			name:   "configured privileged default allows host access",
			config: install.PodSecurityConfig{Enforce: "privileged"},
			pod:    hostNetworkPod("host-net", "team"),
		},
		{
			name:        "version v1.18 does not know the restricted seccomp check",
			labels:      map[string]string{"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "v1.18"},
			pod:         hostAccessPod("plain", "team"),
			wantEnforce: `violates PodSecurity "restricted:v1.18":`,
		},
		{
			name:     "warn level follows its own label",
			labels:   map[string]string{"pod-security.kubernetes.io/enforce": "privileged", "pod-security.kubernetes.io/warn": "restricted"},
			pod:      hostAccessPod("plain", "team"),
			wantWarn: `would violate PodSecurity "restricted:latest":`,
		},
		{
			name:        "hostUsers is privileged-only",
			pod:         hostUsersPod("host-users", "team"),
			wantEnforce: "hostUsers=true",
		},
		{
			name:        "attach-all-networks is privileged-only",
			pod:         attachAll,
			wantEnforce: "q8s.io/attach-all-networks annotation",
		},
		{
			name:        "hostpath PVC is privileged-only",
			pod:         podSecurityPVCPod("pvc-pod", "team", "data"),
			wantEnforce: `hostpath PersistentVolumeClaim "data"`,
		},
		{
			name:        "device resource is privileged-only",
			pod:         devicePod,
			wantEnforce: `device resource "example.com/ttyUSB0"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newPodSecurityTestServer(t, tc.config)
			if _, err := st.CreatePVC(hostpathPVC.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			if tc.namespace == "" {
				tc.namespace = "team"
			}
			createPodSecurityNamespace(t, st, tc.namespace, tc.labels)
			result := srv.evaluatePodSecurity(tc.namespace, &tc.pod.ObjectMeta, &tc.pod.Spec)
			if tc.wantEnforce == "" {
				if result.Enforce != nil {
					t.Fatalf("enforce = %q, want allowed", result.Enforce.forbidden())
				}
			} else {
				if result.Enforce == nil {
					t.Fatal("enforce allowed the pod, want a violation")
				}
				if got := result.Enforce.forbidden(); !strings.Contains(got, tc.wantEnforce) {
					t.Fatalf("enforce = %q, want %q", got, tc.wantEnforce)
				}
			}
			if tc.wantWarn == "" {
				// The warn level is not asserted by this case; an enforce
				// label stricter than the configured warn default also
				// raises the warn level, as in Kubernetes.
				return
			}
			if result.Warn == nil {
				t.Fatal("warn allowed the pod, want a violation")
			}
			if got := result.Warn.warning(); !strings.Contains(got, tc.wantWarn) {
				t.Fatalf("warn = %q, want %q", got, tc.wantWarn)
			}
		})
	}

	t.Run("version changes the evaluated checks", func(t *testing.T) {
		srv, st := newPodSecurityTestServer(t, install.PodSecurityConfig{})
		createPodSecurityNamespace(t, st, "team", nil)
		pod := hostAccessPod("plain", "team")
		old := srv.podSecurityDetail("team", &pod.ObjectMeta, &pod.Spec,
			apiLevelVersion(t, "restricted", "v1.18"))
		latest := srv.podSecurityDetail("team", &pod.ObjectMeta, &pod.Spec,
			apiLevelVersion(t, "restricted", "latest"))
		if strings.Contains(old, "seccompProfile") {
			t.Fatalf("restricted v1.18 detail = %q, want no seccompProfile reason", old)
		}
		if !strings.Contains(latest, "seccompProfile") {
			t.Fatalf("restricted latest detail = %q, want the seccompProfile reason", latest)
		}
	})
}

func requireJSONBody(t *testing.T, resp *http.Response, want int) map[string]interface{} {
	t.Helper()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("status = %d, want %d: %s", resp.StatusCode, want, body)
	}
	return decodeJSONBody(t, resp)
}

func decodeJSONBody(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	defer resp.Body.Close()
	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return body
}

func apiLevelVersion(t *testing.T, level, version string) api.LevelVersion {
	t.Helper()
	parsedLevel, err := api.ParseLevel(level)
	if err != nil {
		t.Fatal(err)
	}
	parsedVersion, err := api.ParseVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	return api.LevelVersion{Level: parsedLevel, Version: parsedVersion}
}

func podSecurityPVCPod(name, namespace, claim string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.Volumes = []corev1.Volume{{
		Name: "data",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: claim,
		}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
	return pod
}

// TestPodSecurityAdministratorExemption checks that an exempt caller gets no
// refusal, no Warning header and no audit line.
func TestPodSecurityAdministratorExemption(t *testing.T) {
	srv, st := newPodSecurityTestServer(t, install.PodSecurityConfig{})
	createPodSecurityNamespace(t, st, "team", nil)
	pod := hostNetworkPod("host-net", "team")

	adminRequest := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team/pods", nil)
		return r.WithContext(withUserInfo(r.Context(), userInfo{Name: "alice", Groups: []string{"system:masters"}}))
	}
	rec := httptest.NewRecorder()
	if srv.admitPodSecurity(rec, adminRequest(), "team", pod.Name, &pod.ObjectMeta, &pod.Spec) {
		t.Fatal("admitPodSecurity refused an administrator")
	}
	if got := rec.Header().Get("Warning"); got != "" {
		t.Fatalf("administrator got Warning %q, want none", got)
	}

	userRequest := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team/pods", nil)
		return r.WithContext(withUserInfo(r.Context(), userInfo{Name: "bob"}))
	}
	rec = httptest.NewRecorder()
	if !srv.admitPodSecurity(rec, userRequest(), "team", pod.Name, &pod.ObjectMeta, &pod.Spec) {
		t.Fatal("admitPodSecurity allowed a non-administrator")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

// TestPodSecurityPodAdmission covers the Pod handler: refusal, the privileged
// label, the restricted level and the warn level.
func TestPodSecurityPodAdmission(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	allowEdit(t, env.srv, "team", "alice")
	allowEdit(t, env.srv, "locked", "alice")
	allowEdit(t, env.srv, "warned", "alice")
	createPodSecurityNamespace(t, env.st, "team", nil)
	createPodSecurityNamespace(t, env.st, "locked", map[string]string{
		"pod-security.kubernetes.io/enforce": "restricted",
	})
	createPodSecurityNamespace(t, env.st, "warned", map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
		"pod-security.kubernetes.io/warn":    "restricted",
	})

	t.Run("hostNetwork pod in an unlabelled namespace", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			hostNetworkPod("host-net", "team"))
		requirePodSecurityForbidden(t, resp, "pods", "host-net", `violates PodSecurity "baseline:latest"`, "host namespaces")
	})

	t.Run("the same pod in a privileged namespace", func(t *testing.T) {
		createPodSecurityNamespace(t, env.st, "privileged-ns", map[string]string{
			"pod-security.kubernetes.io/enforce": "privileged",
		})
		allowEdit(t, env.srv, "privileged-ns", "alice")
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/privileged-ns/pods"),
			hostNetworkPod("host-net", "privileged-ns")), http.StatusCreated)
	})

	t.Run("plain pod in a restricted namespace", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/locked/pods"),
			hostAccessPod("plain", "locked"))
		requirePodSecurityForbidden(t, resp, "pods", "plain", `violates PodSecurity "restricted:latest"`, "runAsNonRoot != true")
	})

	t.Run("warn level returns 201 and a Warning", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/warned/pods"),
			hostAccessPod("plain", "warned"))
		requireStatus(t, resp, http.StatusCreated)
		if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") || !strings.Contains(got, "restricted:latest") {
			t.Fatalf("Warning = %q, want the restricted warning", got)
		}
	})
}

// TestPodSecurityHeldBackDeploymentAndRelease covers the workload path: the
// object is stored, no unit is written, and a namespace relabel to privileged
// renders it.
func TestPodSecurityHeldBackDeploymentAndRelease(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")
	createPodSecurityNamespace(t, env.st, "team", nil)

	resp := doAs(t, alice, http.MethodPost, env.URL("/apis/apps/v1/namespaces/team/deployments"),
		hostPathDeployment("held", "team"))
	requireStatus(t, resp, http.StatusCreated)
	if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") {
		t.Fatalf("Warning = %q, want a PodSecurity warning", got)
	}

	dep, err := env.st.GetDeployment("team", "held")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(dep) == "" {
		t.Fatal("held-back deployment carries no marker")
	}
	instanceFile := filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "team", "held-0", ""))
	if _, err := os.Stat(instanceFile); err == nil {
		t.Fatal("held-back deployment wrote a quadlet file")
	}

	// GET derives the ReplicaFailure condition.
	getResp := doAs(t, admin, http.MethodGet, env.URL("/apis/apps/v1/namespaces/team/deployments/held"), nil)
	body := requireJSONBody(t, getResp, http.StatusOK)
	status := body["status"].(map[string]interface{})
	conditions, _ := status["conditions"].([]interface{})
	if !hasDeploymentCondition(conditions, "ReplicaFailure", "FailedCreate") {
		t.Fatalf("conditions = %v, want ReplicaFailure/FailedCreate", conditions)
	}
	if !hasDeploymentCondition(conditions, "Available", "MinimumReplicasUnavailable") {
		t.Fatalf("conditions = %v, want Available/MinimumReplicasUnavailable", conditions)
	}

	// A Warning Event was recorded on the object.
	foundEvent := false
	for _, ev := range env.st.Events("team") {
		if ev.InvolvedObject.Kind == "Deployment" && ev.InvolvedObject.Name == "held" &&
			ev.Reason == "FailedCreate" && ev.Type == corev1.EventTypeWarning {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Fatal("no FailedCreate Warning event for the held-back deployment")
	}

	// Relabelling the namespace to privileged releases it.
	patch := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
	}}}
	requireStatus(t, doAs(t, admin, http.MethodPatch, env.URL("/api/v1/namespaces/team"), patch), http.StatusOK)

	dep, err = env.st.GetDeployment("team", "held")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(dep) != "" {
		t.Fatal("released deployment still carries the hold-back marker")
	}
	if _, err := os.Stat(instanceFile); err != nil {
		t.Fatalf("released deployment did not write its quadlet file: %v", err)
	}

	getResp = doAs(t, admin, http.MethodGet, env.URL("/apis/apps/v1/namespaces/team/deployments/held"), nil)
	body = requireJSONBody(t, getResp, http.StatusOK)
	conditions, _ = body["status"].(map[string]interface{})["conditions"].([]interface{})
	if hasDeploymentCondition(conditions, "ReplicaFailure", "FailedCreate") {
		t.Fatalf("released deployment still reports ReplicaFailure: %v", conditions)
	}
}

// hostNetworkDeploymentForTest is a Deployment whose pod template joins the
// host network, the field the default baseline level forbids.
func hostNetworkDeploymentForTest(name, namespace string) *appsv1.Deployment {
	dep := hostPathDeployment(name, namespace)
	dep.Spec.Template.Spec.Volumes = nil
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = nil
	dep.Spec.Template.Spec.HostNetwork = true
	return dep
}

func hasDeploymentCondition(conditions []interface{}, conditionType, reason string) bool {
	for _, raw := range conditions {
		condition, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if condition["type"] == conditionType && condition["reason"] == reason {
			return true
		}
	}
	return false
}

// TestPodSecurityOtherWorkloadKindsAreHeldBack covers DaemonSet, Job and
// CronJob: warning plus no unit, and the relabel release.
func TestPodSecurityOtherWorkloadKindsAreHeldBack(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")
	createPodSecurityNamespace(t, env.st, "team", nil)

	deploymentSpec := privilegedDeployment("held-ds", "team").Spec
	create := func(t *testing.T, path string, body interface{}) {
		t.Helper()
		resp := doAs(t, alice, http.MethodPost, env.URL(path), body)
		requireStatus(t, resp, http.StatusCreated)
		if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") {
			t.Fatalf("Warning = %q, want a PodSecurity warning", got)
		}
	}
	create(t, "/apis/apps/v1/namespaces/team/daemonsets", &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: "held-ds", Namespace: "team"},
		Spec: appsv1.DaemonSetSpec{
			Selector: deploymentSpec.Selector,
			Template: deploymentSpec.Template,
		},
	})
	create(t, "/apis/batch/v1/namespaces/team/jobs", privilegedJob("held-job", "team"))
	create(t, "/apis/batch/v1/namespaces/team/cronjobs", privilegedCronJob("held-cron", "team"))

	files := map[string]string{
		"daemonset": filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "team", "held-ds-0", "")),
		"job":       filepath.Join(env.quadletDir, names.Host(names.KindJobFile, "team", "held-job")),
		"cronjob":   filepath.Join(env.quadletDir, names.Host(names.KindCronJobFile, "team", "held-cron")),
	}
	for kind, file := range files {
		if _, err := os.Stat(file); err == nil {
			t.Fatalf("%s wrote %s although it was held back", kind, file)
		}
	}

	patch := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
	}}}
	requireStatus(t, doAs(t, admin, http.MethodPatch, env.URL("/api/v1/namespaces/team"), patch), http.StatusOK)

	for kind, file := range files {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%s was not rendered after the namespace relabel: %v", kind, err)
		}
	}
	for kind, get := range map[string]func() string{
		"daemonset": func() string { d, _ := env.st.GetDeployment("team", "held-ds"); return podSecurityBlockedMessage(d) },
		"job":       func() string { j, _ := env.st.GetJob("team", "held-job"); return podSecurityBlockedMessage(j) },
		"cronjob":   func() string { c, _ := env.st.GetCronJob("team", "held-cron"); return podSecurityBlockedMessage(c) },
	} {
		if message := get(); message != "" {
			t.Fatalf("%s still held back: %s", kind, message)
		}
	}
}

// TestPodSecurityAdministratorWorkloadSurvivesRestart pins that startup
// reconcile never re-evaluates pod security: an administrator's hostNetwork
// Deployment in a baseline namespace keeps its units.
func TestPodSecurityAdministratorWorkloadSurvivesRestart(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")
	createPodSecurityNamespace(t, env.st, "team", nil)

	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/apis/apps/v1/namespaces/team/deployments"),
		hostPathDeployment("admin-dep", "team")), http.StatusCreated)
	instanceFile := filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "team", "admin-dep-0", ""))
	if _, err := os.Stat(instanceFile); err != nil {
		t.Fatalf("admin deployment was not rendered: %v", err)
	}

	// A simulated restart/upgrade: the startup reconcile runs with the
	// namespace still at the baseline default.
	env.srv.ReconcileQuadlets()

	dep, err := env.st.GetDeployment("team", "admin-dep")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(dep) != "" {
		t.Fatal("reconcile held back an administrator's workload")
	}
	if _, err := os.Stat(instanceFile); err != nil {
		t.Fatalf("reconcile removed the administrator's units: %v", err)
	}
	if _, err := env.st.GetPod("team", "admin-dep-0"); err != nil {
		t.Fatalf("reconcile removed the administrator's pod: %v", err)
	}

	// A held-back workload stays held back across the same reconcile.
	alice := tlsClient(ca.issue(t, "alice", nil))
	requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/apis/apps/v1/namespaces/team/deployments"),
		hostPathDeployment("user-dep", "team")), http.StatusCreated)
	userFile := filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "team", "user-dep-0", ""))
	userDep, err := env.st.GetDeployment("team", "user-dep")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(userDep) == "" {
		t.Fatal("user deployment was not held back at create time")
	}
	env.srv.ReconcileQuadlets()
	if _, err := os.Stat(userFile); err == nil {
		t.Fatal("reconcile rendered a held-back workload")
	}
}

// TestPodSecurityRolloutRestart pins the controller-identity rule: an
// administrator's PATCH of the restartedAt annotation is exempt and restarts
// the workload; the same PATCH by a non-administrator is stored with a
// Warning and a ReplicaFailure and leaves the running units alone.
func TestPodSecurityRolloutRestart(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	alice := tlsClient(ca.issue(t, "alice", nil))
	allowEdit(t, env.srv, "team", "alice")
	createPodSecurityNamespace(t, env.st, "team", nil)

	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/apis/apps/v1/namespaces/team/deployments"),
		hostNetworkDeploymentForTest("hostdep", "team")), http.StatusCreated)
	instanceFile := filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "team", "hostdep-0", ""))
	if _, err := os.Stat(instanceFile); err != nil {
		t.Fatalf("admin deployment was not rendered: %v", err)
	}

	restartedAt := map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{
			"kubectl.kubernetes.io/restartedAt": "2026-01-02T03:04:05Z",
		}},
	}}}
	resp := doAs(t, admin, http.MethodPatch, env.URL("/apis/apps/v1/namespaces/team/deployments/hostdep"), restartedAt)
	requireStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("Warning"); got != "" {
		resp.Body.Close()
		t.Fatalf("admin rollout restart got Warning %q, want none", got)
	}
	resp.Body.Close()

	dep, err := env.st.GetDeployment("team", "hostdep")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(dep) != "" {
		t.Fatal("admin rollout restart marked the deployment as held back")
	}
	pod, err := env.st.GetPod("team", "hostdep-0")
	if err != nil {
		t.Fatal(err)
	}
	if pod.Annotations["kubectl.kubernetes.io/restartedAt"] == "" {
		t.Fatal("admin rollout restart did not re-render the instance pod")
	}

	nonAdminRestart := map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{
			"kubectl.kubernetes.io/restartedAt": "2026-02-03T04:05:06Z",
		}},
	}}}
	resp = doAs(t, alice, http.MethodPatch, env.URL("/apis/apps/v1/namespaces/team/deployments/hostdep"), nonAdminRestart)
	requireStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") {
		t.Fatalf("non-admin rollout restart Warning = %q, want a PodSecurity warning", got)
	}

	dep, err = env.st.GetDeployment("team", "hostdep")
	if err != nil {
		t.Fatal(err)
	}
	if podSecurityBlockedMessage(dep) == "" {
		t.Fatal("non-admin rollout restart was not held back")
	}
	pod, err = env.st.GetPod("team", "hostdep-0")
	if err != nil {
		t.Fatal(err)
	}
	if pod.Annotations["kubectl.kubernetes.io/restartedAt"] == "2026-02-03T04:05:06Z" {
		// The non-admin restart must not have re-rendered the stored pod.
		t.Fatal("non-admin restart re-rendered the instance pod")
	}

	getResp := doAs(t, admin, http.MethodGet, env.URL("/apis/apps/v1/namespaces/team/deployments/hostdep"), nil)
	body := requireJSONBody(t, getResp, http.StatusOK)
	conditions, _ := body["status"].(map[string]interface{})["conditions"].([]interface{})
	if !hasDeploymentCondition(conditions, "ReplicaFailure", "FailedCreate") {
		t.Fatalf("conditions = %v, want ReplicaFailure/FailedCreate", conditions)
	}
}

// TestPodSecurityNamespaceLabelValidation covers the six labels on create and
// patch: a bad level or version is 422 with the kube-apiserver message.
func TestPodSecurityNamespaceLabelValidation(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))

	bad := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "bad-level", Labels: map[string]string{
			"pod-security.kubernetes.io/enforce": "unrestricted",
		}},
	}
	resp := doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces"), bad)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		resp.Body.Close()
		t.Fatalf("status = %d, want 422", resp.StatusCode)
	}
	body := statusBody(t, resp)
	if body["reason"] != "Invalid" {
		t.Fatalf("reason = %v, want Invalid", body["reason"])
	}
	message, _ := body["message"].(string)
	for _, want := range []string{`Namespace "bad-level" is invalid`, "Invalid value: \"unrestricted\"", "must be one of privileged, baseline, restricted"} {
		if !strings.Contains(message, want) {
			t.Fatalf("message = %q, want %q", message, want)
		}
	}
	if _, err := env.st.GetNamespace("bad-level"); err == nil {
		t.Fatal("namespace with an invalid label was stored")
	}

	badVersion := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "bad-version", Labels: map[string]string{
			"pod-security.kubernetes.io/audit-version": "1.30",
		}},
	}
	resp = doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces"), badVersion)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		resp.Body.Close()
		t.Fatalf("status = %d, want 422", resp.StatusCode)
	}
	body = statusBody(t, resp)
	message, _ = body["message"].(string)
	if !strings.Contains(message, `must be "latest" or "v1.x"`) {
		t.Fatalf("message = %q, want the version error", message)
	}

	createPodSecurityNamespace(t, env.st, "existing", nil)
	patch := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]string{
		"pod-security.kubernetes.io/warn": "hi",
	}}}
	resp = doAs(t, admin, http.MethodPatch, env.URL("/api/v1/namespaces/existing"), patch)
	requireStatus(t, resp, http.StatusUnprocessableEntity)
	ns, err := env.st.GetNamespace("existing")
	if err != nil {
		t.Fatal(err)
	}
	if ns.Labels["pod-security.kubernetes.io/warn"] != "" {
		t.Fatal("invalid label was stored by a patch")
	}
}

// TestPodSecurityNamespaceTighteningWarns pins the Warning headers a
// Namespace write gets when existing pods violate the new enforce level.
func TestPodSecurityNamespaceTighteningWarns(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	createPodSecurityNamespace(t, env.st, "team", nil)
	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
		hostAccessPod("plain", "team")), http.StatusCreated)

	patch := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]string{
		"pod-security.kubernetes.io/enforce": "restricted",
	}}}
	resp := doAs(t, admin, http.MethodPatch, env.URL("/api/v1/namespaces/team"), patch)
	requireStatus(t, resp, http.StatusOK)
	warnings := resp.Header.Values("Warning")
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, `existing pods in namespace \"team\" violate the new PodSecurity enforce level \"restricted:latest\"`) {
		t.Fatalf("warnings = %q, want the existing-pods warning", joined)
	}
	if !strings.Contains(joined, "plain: ") {
		t.Fatalf("warnings = %q, want the violating pod named", joined)
	}

	// The pod itself is still stored: tightening never stops a running pod.
	if _, err := env.st.GetPod("team", "plain"); err != nil {
		t.Fatal("namespace relabel removed an existing pod")
	}
}
