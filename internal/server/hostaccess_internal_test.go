package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/store"
)

type hostAccessTestEnv struct {
	ts         *httptest.Server
	srv        *Server
	st         *store.Store
	quadletDir string
}

func hostAccessPod(name, namespace string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "nginx:1.25"}},
		},
	}
}

// restrictedPod is a pod that satisfies the restricted Pod Security level.
func restrictedPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	nonRoot := true
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot:   &nonRoot,
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	return pod
}

func privilegedPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: boolPtr(true)}
	return pod
}

func hostPIDPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.HostPID = true
	return pod
}

func hostNetworkPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.HostNetwork = true
	return pod
}

func hostUsersPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.HostUsers = boolPtr(true)
	return pod
}

func sysctlPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		Sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_sack", Value: "0"}},
	}
	return pod
}

func hostPathPod(name, namespace string) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "host-root",
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "host-root", MountPath: "/host"}}
	return pod
}

func hostPathDeployment(name, namespace string) *appsv1.Deployment {
	pod := hostPathPod(name, namespace)
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       pod.Spec,
			},
		},
	}
}

func privilegedDeployment(name, namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "main",
						Image:           "nginx:1.25",
						SecurityContext: &corev1.SecurityContext{Privileged: boolPtr(true)},
					}},
				},
			},
		},
	}
}

func privilegedDaemonSet(name, namespace string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "main",
						Image:           "nginx:1.25",
						SecurityContext: &corev1.SecurityContext{Privileged: boolPtr(true)},
					}},
				},
			},
		},
	}
}

func privilegedJob(name, namespace string) *batchv1.Job {
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:            "main",
						Image:           "busybox:1.36",
						SecurityContext: &corev1.SecurityContext{Privileged: boolPtr(true)},
					}},
				},
			},
		},
	}
}

func privilegedCronJob(name, namespace string) *batchv1.CronJob {
	job := privilegedJob(name, namespace)
	return &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{
				Spec: job.Spec,
			},
		},
	}
}

func hostPathPVC(name, namespace string) *corev1.PersistentVolumeClaim {
	class := "hostpath"
	return &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: map[string]string{"q8s.io/host-path": "/srv/data"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		},
	}
}

func int32Ptr(n int32) *int32 { return &n }

// allowEdit lets a user create and update workloads in namespace, the way the
// built-in edit ClusterRole does for the kinds used here.
func allowEdit(t *testing.T, s *Server, namespace, user string) {
	t.Helper()
	createRoleBindingForTest(t, s, namespace, user+"-edit", "ClusterRole", "edit", userSubject(user))
}

func newHostAccessTestEnv(t *testing.T) (*hostAccessTestEnv, *testCA) {
	t.Helper()
	ca := newTestCA(t)
	ts, srv, st := newEnforceTestServer(t, ca)
	quadletDir := t.TempDir()
	srv.config.QuadletDir = quadletDir
	srv.config.ConfigDir = filepath.Join(t.TempDir(), "configmaps")
	return &hostAccessTestEnv{
		ts:         ts,
		srv:        srv,
		st:         st,
		quadletDir: quadletDir,
	}, ca
}

func (e *hostAccessTestEnv) URL(path string) string {
	return e.ts.URL + path
}

// TestNonAdminPodHostAccessIsPodSecurity checks the Pod write path: every
// host access field is refused by the namespace's Pod Security level now,
// not by the old q8s host-access rule.
func TestNonAdminPodHostAccessIsPodSecurity(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")

	cases := []struct {
		name       string
		body       func(string) interface{}
		wantReason string
	}{
		{
			name:       "privileged pod",
			body:       func(name string) interface{} { return privilegedPod(name, "team") },
			wantReason: "privileged",
		},
		{
			name:       "hostPID pod",
			body:       func(name string) interface{} { return hostPIDPod(name, "team") },
			wantReason: "host namespaces",
		},
		{
			name:       "hostNetwork pod",
			body:       func(name string) interface{} { return hostNetworkPod(name, "team") },
			wantReason: "host namespaces",
		},
		{
			name:       "hostUsers pod",
			body:       func(name string) interface{} { return hostUsersPod(name, "team") },
			wantReason: "hostUsers=true",
		},
		{
			name:       "hostPath pod",
			body:       func(name string) interface{} { return hostPathPod(name, "team") },
			wantReason: "hostPath volumes",
		},
		{
			name:       "unsafe sysctl pod",
			body:       func(name string) interface{} { return sysctlPod(name, "team") },
			wantReason: "sysctls",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "denied-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
			resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), tc.body(name))
			requirePodSecurityForbidden(t, resp, "pods", name, tc.wantReason)
			if _, err := env.st.GetPod("team", name); err == nil {
				t.Fatalf("%s was stored after a forbidden create", name)
			}
		})
	}
	entries, err := os.ReadDir(env.quadletDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("forbidden creates wrote quadlet files: %v", entries)
	}

	for _, tc := range cases {
		t.Run("admin "+tc.name, func(t *testing.T) {
			name := "admin-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
			requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), tc.body(name)), http.StatusCreated)
			if _, err := env.st.GetPod("team", name); err != nil {
				t.Fatalf("%s was not stored for an administrator", name)
			}
		})
	}
}

// TestNonAdminWorkloadHostAccessIsHeldBack checks the workload write path:
// the object is stored with a Warning, but no unit is rendered for it.
func TestNonAdminWorkloadHostAccessIsHeldBack(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	allowEdit(t, env.srv, "team", "alice")

	cases := []struct {
		name      string
		path      string
		body      func(string) interface{}
		exists    func(string) bool
		container string
	}{
		{
			name: "privileged deployment",
			path: "/apis/apps/v1/namespaces/team/deployments",
			body: func(name string) interface{} { return privilegedDeployment(name, "team") },
			exists: func(name string) bool {
				_, err := env.st.GetDeployment("team", name)
				return err == nil
			},
			container: names.Host(names.KindPodContainerFile, "team", "held-deployment-0", ""),
		},
		{
			name: "privileged daemonset",
			path: "/apis/apps/v1/namespaces/team/daemonsets",
			body: func(name string) interface{} { return privilegedDaemonSet(name, "team") },
			exists: func(name string) bool {
				_, err := env.st.GetDeployment("team", name)
				return err == nil
			},
			container: names.Host(names.KindPodContainerFile, "team", "held-daemonset-0", ""),
		},
		{
			name: "privileged job",
			path: "/apis/batch/v1/namespaces/team/jobs",
			body: func(name string) interface{} { return privilegedJob(name, "team") },
			exists: func(name string) bool {
				_, err := env.st.GetJob("team", name)
				return err == nil
			},
		},
		{
			name: "privileged cronjob",
			path: "/apis/batch/v1/namespaces/team/cronjobs",
			body: func(name string) interface{} { return privilegedCronJob(name, "team") },
			exists: func(name string) bool {
				_, err := env.st.GetCronJob("team", name)
				return err == nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "held-" + strings.Split(tc.name, " ")[1]
			resp := doAs(t, alice, http.MethodPost, env.URL(tc.path), tc.body(name))
			if resp.StatusCode != http.StatusCreated {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Fatalf("status = %d, want 201: %s", resp.StatusCode, body)
			}
			if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") {
				t.Fatalf("Warning = %q, want a PodSecurity warning", got)
			}
			resp.Body.Close()
			if !tc.exists(name) {
				t.Fatalf("%s was not stored", name)
			}
			if tc.container != "" {
				if _, err := os.Stat(filepath.Join(env.quadletDir, tc.container)); err == nil {
					t.Fatalf("%s wrote a quadlet file for a held-back workload", name)
				}
			}
		})
	}
}

// TestNonAdminCannotCreateHostAccessNonPods keeps the parts of host access
// that are not pods and stay administrator-only.
func TestNonAdminCannotCreateHostAccessNonPods(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")

	resp := doAs(t, alice, http.MethodPost,
		env.URL("/api/v1/namespaces/team/persistentvolumeclaims"), hostPathPVC("denied-pvc", "team"))
	requireHostAccessForbidden(t, resp, "denied-pvc", `spec.storageClassName "hostpath"`)
	if _, err := env.st.GetPVC("team", "denied-pvc"); err == nil {
		t.Fatal("hostpath PVC was stored after a forbidden create")
	}
	requireStatus(t, doAs(t, admin, http.MethodPost,
		env.URL("/api/v1/namespaces/team/persistentvolumeclaims"), hostPathPVC("admin-pvc", "team")), http.StatusCreated)
}

func TestHostAccessDryRunIsChecked(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")

	pod := privilegedPod("dry-run", "team")
	resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods?dryRun=All"), pod)
	requirePodSecurityForbidden(t, resp, "pods", "dry-run", "privileged")
	if _, err := env.st.GetPod("team", "dry-run"); err == nil {
		t.Fatal("dry-run request stored the pod")
	}

	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods?dryRun=All"), pod), http.StatusCreated)
	if _, err := env.st.GetPod("team", "dry-run"); err == nil {
		t.Fatal("admin dry-run request stored the pod")
	}
}

func TestHostAccessPatchAndScaleChecks(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")

	requireStatus(t, doAs(t, admin, http.MethodPost,
		env.URL("/apis/apps/v1/namespaces/team/deployments"), privilegedDeployment("host-dep", "team")),
		http.StatusCreated)
	requireStatus(t, doAs(t, admin, http.MethodPost,
		env.URL("/api/v1/namespaces/team/pods"), hostAccessPod("plain", "team")),
		http.StatusCreated)

	t.Run("image-only patch of a privileged deployment is held back", func(t *testing.T) {
		body := map[string]interface{}{
			"spec": map[string]interface{}{
				"template": map[string]interface{}{
					"spec": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{"name": "main", "image": "nginx:1.26"}},
					},
				},
			},
		}
		resp := doAs(t, alice, http.MethodPatch, env.URL("/apis/apps/v1/namespaces/team/deployments/host-dep"), body)
		requireStatus(t, resp, http.StatusOK)
		if got := resp.Header.Get("Warning"); !strings.Contains(got, "would violate PodSecurity") {
			t.Fatalf("Warning = %q, want a PodSecurity warning", got)
		}
		resp.Body.Close()
		dep, err := env.st.GetDeployment("team", "host-dep")
		if err != nil {
			t.Fatal(err)
		}
		if podSecurityBlockedMessage(dep) == "" {
			t.Fatal("held-back patch did not mark the deployment")
		}
	})

	t.Run("patch setting hostPID", func(t *testing.T) {
		body := map[string]interface{}{"spec": map[string]interface{}{"hostPID": true}}
		resp := doAs(t, alice, http.MethodPatch, env.URL("/api/v1/namespaces/team/pods/plain"), body)
		requirePodSecurityForbidden(t, resp, "pods", "plain", "host namespaces")

		pod, err := env.st.GetPod("team", "plain")
		if err != nil {
			t.Fatal(err)
		}
		if pod.Spec.HostPID {
			t.Fatal("forbidden patch set hostPID")
		}
	})

	t.Run("scale of a privileged deployment is allowed", func(t *testing.T) {
		createRoleForTest(t, env.srv, "team", "deployment-scale", rbacv1.PolicyRule{
			APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}, Verbs: []string{"patch", "update"},
		})
		createRoleBindingForTest(t, env.srv, "team", "alice-deployment-scale", "Role", "deployment-scale",
			rbacv1.Subject{Kind: "User", Name: "alice"})
		body := map[string]interface{}{"spec": map[string]interface{}{"replicas": 2}}
		resp := doAs(t, alice, http.MethodPatch, env.URL("/apis/apps/v1/namespaces/team/deployments/host-dep/scale"), body)
		requireStatus(t, resp, http.StatusOK)

		dep, err := env.st.GetDeployment("team", "host-dep")
		if err != nil {
			t.Fatal(err)
		}
		if got := deploymentReplicas(dep); got != 2 {
			t.Fatalf("scale changed replicas to %d, want 2", got)
		}
	})

	t.Run("admin may patch the privileged deployment", func(t *testing.T) {
		body := map[string]interface{}{
			"spec": map[string]interface{}{
				"template": map[string]interface{}{
					"spec": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{"name": "main", "image": "nginx:1.27"}},
					},
				},
			},
		}
		requireStatus(t, doAs(t, admin, http.MethodPatch, env.URL("/apis/apps/v1/namespaces/team/deployments/host-dep"), body), http.StatusOK)
		dep, err := env.st.GetDeployment("team", "host-dep")
		if err != nil {
			t.Fatal(err)
		}
		if podSecurityBlockedMessage(dep) != "" {
			t.Fatal("administrator patch left the deployment held back")
		}
	})
}

func requireHostAccessForbidden(t *testing.T, resp *http.Response, name, wantReason string) {
	t.Helper()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("status = %d, want 403: %s", resp.StatusCode, body)
	}
	body := statusBody(t, resp)
	if body["reason"] != "Forbidden" {
		t.Fatalf("reason = %v, want Forbidden", body["reason"])
	}
	message, _ := body["message"].(string)
	if !strings.Contains(message, "uses host access") {
		t.Fatalf("message = %q, want host access refusal", message)
	}
	if !strings.Contains(message, wantReason) {
		t.Fatalf("message = %q, want reason %q", message, wantReason)
	}
	if !strings.Contains(message, `"`+name+`"`) {
		t.Fatalf("message = %q, want object name %q", message, name)
	}
	if !strings.HasSuffix(message, "which only an administrator may configure") {
		t.Fatalf("message = %q, want administrator-only suffix", message)
	}
}

// requirePodSecurityForbidden checks the Pod Security 403 on a Pod write: the
// kube-apiserver message shape and every wanted reason.
func requirePodSecurityForbidden(t *testing.T, resp *http.Response, resource, name string, wantReasons ...string) {
	t.Helper()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("status = %d, want 403: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Warning"); got != "" {
		resp.Body.Close()
		t.Fatalf("forbidden response carries Warning %q, want none", got)
	}
	body := statusBody(t, resp)
	if body["reason"] != "Forbidden" {
		t.Fatalf("reason = %v, want Forbidden", body["reason"])
	}
	message, _ := body["message"].(string)
	wantPrefix := resource + ` "` + name + `" is forbidden: violates PodSecurity "`
	if !strings.Contains(message, wantPrefix) {
		t.Fatalf("message = %q, want prefix %q", message, wantPrefix)
	}
	for _, reason := range wantReasons {
		if !strings.Contains(message, reason) {
			t.Fatalf("message = %q, want reason %q", message, reason)
		}
	}
}

func TestApplyHostAccessAndFallbackAuthorization(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	allowEdit(t, env.srv, "team", "alice")
	createRoleForTest(t, env.srv, "team", "pod-patch", rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"patch"},
	})
	createRoleBindingForTest(t, env.srv, "team", "bob-patch", "Role", "pod-patch",
		rbacv1.Subject{Kind: "User", Name: "bob"})

	privilegedYAML := `apiVersion: v1
kind: Pod
metadata:
  name: applied-privileged
  namespace: team
spec:
  hostPID: true
  containers:
  - name: main
    image: nginx:1.25
`
	t.Run("apply of a privileged pod", func(t *testing.T) {
		resp := doRawAs(t, alice, http.MethodPatch, env.URL("/api/v1/namespaces/team/pods/applied-privileged"),
			"application/apply-patch+yaml", privilegedYAML)
		requirePodSecurityForbidden(t, resp, "pods", "applied-privileged", "host namespaces")
		if _, err := env.st.GetPod("team", "applied-privileged"); err == nil {
			t.Fatal("forbidden apply created the pod")
		}
	})

	podYAML := func(name string) string {
		return `apiVersion: v1
kind: Pod
metadata:
  name: ` + name + `
  namespace: team
spec:
  containers:
  - name: main
    image: nginx:1.25
`
	}

	t.Run("apply with only patch is denied create", func(t *testing.T) {
		resp := doRawAs(t, bob, http.MethodPatch, env.URL("/api/v1/namespaces/team/pods/apply-new"),
			"application/apply-patch+yaml", podYAML("apply-new"))
		requireForbidden(t, resp, `pods is forbidden: User "bob" cannot create resource "pods" in API group "" in the namespace "team"`)
		if _, err := env.st.GetPod("team", "apply-new"); err == nil {
			t.Fatal("apply fallback created the pod without create permission")
		}
	})

	t.Run("apply with create and patch creates the pod", func(t *testing.T) {
		createRoleForTest(t, env.srv, "team", "pod-create-patch", rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create", "patch"},
		})
		createRoleBindingForTest(t, env.srv, "team", "bob-create-patch", "Role", "pod-create-patch",
			rbacv1.Subject{Kind: "User", Name: "bob"})
		resp := doRawAs(t, bob, http.MethodPatch, env.URL("/api/v1/namespaces/team/pods/apply-created"),
			"application/apply-patch+yaml", podYAML("apply-created"))
		requireStatus(t, resp, http.StatusCreated)
		if _, err := env.st.GetPod("team", "apply-created"); err != nil {
			t.Fatalf("apply did not create the pod: %v", err)
		}
	})
}

func TestPOSTToNamedObjectURLIsMethodNotAllowed(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	allowEdit(t, env.srv, "team", "alice")

	resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods/debug"),
		hostAccessPod("debug", "team"))
	requireStatus(t, resp, http.StatusMethodNotAllowed)
	if _, err := env.st.GetPod("team", "debug"); err == nil {
		t.Fatal("POST to a named pod URL created the pod")
	}

	// The streaming subresources that take POST stay reachable.
	resp = doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods/web/exec"), nil)
	if resp.StatusCode == http.StatusMethodNotAllowed {
		resp.Body.Close()
		t.Fatal("POST to pods/exec was refused as a named object URL")
	}
	resp.Body.Close()
}

// doRawAs sends a request with an arbitrary body and Content-Type for a user.
func doRawAs(t *testing.T, client *http.Client, method, url, contentType, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

// TestNodeDebugPodShape: the whole Pod shape kubectl debug node/<node>
// creates is refused for a non-administrator by Pod Security and accepted for
// an administrator, whose generated unit mounts the host root without an
// SELinux relabel.
func TestNodeDebugPodShape(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")

	privileged := true
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "node-debug", Namespace: "team"},
		Spec: corev1.PodSpec{
			NodeName:        "node",
			HostPID:         true,
			HostNetwork:     true,
			HostIPC:         true,
			RestartPolicy:   corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{},
			Tolerations:     []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            "debugger",
				Image:           "busybox:1.36",
				Command:         []string{"sh"},
				Stdin:           true,
				TTY:             true,
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
				VolumeMounts:    []corev1.VolumeMount{{Name: "host-root", MountPath: "/host"}},
			}},
			Volumes: []corev1.Volume{{
				Name:         "host-root",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
			}},
		},
	}

	resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod)
	requirePodSecurityForbidden(t, resp, "pods", "node-debug", "privileged", "hostPath volumes")
	if _, err := env.st.GetPod("team", "node-debug"); err == nil {
		t.Fatal("node debug pod was stored after a forbidden create")
	}

	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod), http.StatusCreated)
	stored, err := env.st.GetPod("team", "node-debug")
	if err != nil {
		t.Fatalf("admin node debug pod was not stored: %v", err)
	}
	if stored.Spec.NodeName != "node" || !stored.Spec.HostPID || !stored.Spec.HostNetwork || !stored.Spec.HostIPC {
		t.Fatalf("stored node debug pod lost its host fields: %+v", stored.Spec)
	}

	entries, err := os.ReadDir(env.quadletDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(env.quadletDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "Volume=/:/host\n") {
			found = true
		}
		if strings.Contains(string(data), "Volume=/:/host:z") || strings.Contains(string(data), "Volume=/:/host:Z") {
			t.Fatalf("%s relabels the host root:\n%s", entry.Name(), data)
		}
	}
	if !found {
		t.Fatalf("no generated unit mounts the host root at /host: %v", entries)
	}
}
