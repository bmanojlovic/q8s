package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

func saEscalationPodSpec(sa string) corev1.PodSpec {
	return corev1.PodSpec{
		ServiceAccountName: sa,
		Containers:         []corev1.Container{{Name: "main", Image: "nginx:1.25"}},
	}
}

func saEscalationPod(name, namespace, sa string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       saEscalationPodSpec(sa),
	}
}

func saEscalationDeployment(name, namespace, sa string) *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       saEscalationPodSpec(sa),
			},
		},
	}
}

func saEscalationJob(name, namespace, sa string) *batchv1.Job {
	spec := saEscalationPodSpec(sa)
	spec.RestartPolicy = corev1.RestartPolicyNever
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: spec},
		},
	}
}

func saEscalationCronJob(name, namespace, sa string) *batchv1.CronJob {
	job := saEscalationJob(name, namespace, sa)
	return &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.CronJobSpec{
			Schedule:    "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: job.Spec},
		},
	}
}

// saEscalationWeakRules are the permissions of the weak ServiceAccount and of
// user alice. They allow workload writes and exec/attach/debug but nothing on
// Secrets, so they cannot cover the strong ServiceAccount.
func saEscalationWeakRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create", "get", "patch"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec", "pods/attach"}, Verbs: []string{"create"}},
		{APIGroups: []string{""}, Resources: []string{"pods/ephemeralcontainers"}, Verbs: []string{"patch"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"create", "get", "patch"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}, Verbs: []string{"patch"}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs", "cronjobs"}, Verbs: []string{"create", "get", "patch"}},
	}
}

func setupSAEscalationRBAC(t *testing.T, s *Server) {
	t.Helper()
	secretRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}}
	addClusterRole(t, s, "secret-lister", nil, secretRule)
	addClusterRoleBinding(t, s, "strong-secrets", "secret-lister",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "strong", Namespace: "demo"})

	addRole(t, s, "demo", "weak-role", saEscalationWeakRules()...)
	addRoleBinding(t, s, "demo", "weak-role-binding", "Role", "weak-role",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "weak", Namespace: "demo"})
	addRoleBinding(t, s, "demo", "alice-role-binding", "Role", "weak-role",
		rbacv1.Subject{Kind: "User", Name: "alice"})

	addRole(t, s, "demo", "weaker-role",
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}})
	addRoleBinding(t, s, "demo", "weaker-role-binding", "Role", "weaker-role",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "weaker", Namespace: "demo"})

	// equal holds the same Secret permission as strong plus the rights needed
	// to exec and attach into a pod.
	addClusterRole(t, s, "equal-role", nil,
		secretRule,
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods/exec", "pods/attach"}, Verbs: []string{"create"}},
	)
	addClusterRoleBinding(t, s, "equal-binding", "equal-role",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "equal", Namespace: "demo"})
}

// saActor acts as a ServiceAccount through administrator impersonation. A
// client certificate for system:serviceaccount:* needs a workload URI SAN, so
// the tests use impersonation, which also exercises the same userInfo the
// authorizer sees.
type saActor struct {
	client *http.Client
	name   string
}

func newSAActor(t *testing.T, ca *testCA, name string) saActor {
	t.Helper()
	return saActor{client: tlsClient(ca.issue(t, "root", []string{"system:masters"})), name: name}
}

func (a saActor) headers() map[string][]string {
	return map[string][]string{
		"Impersonate-User":  {"system:serviceaccount:demo:" + a.name},
		"Impersonate-Group": {"system:serviceaccounts", "system:serviceaccounts:demo"},
	}
}

func (a saActor) do(t *testing.T, method, url string, body interface{}) *http.Response {
	t.Helper()
	return doAsHeaders(t, a.client, method, url, body, a.headers())
}

func (a saActor) doRaw(t *testing.T, method, url, contentType, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	for name, values := range a.headers() {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func requireForbiddenContaining(t *testing.T, resp *http.Response, parts ...string) {
	t.Helper()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := readAllAndClose(resp)
		t.Fatalf("status = %d, want 403: %s", resp.StatusCode, body)
	}
	body := statusBody(t, resp)
	if body["reason"] != "Forbidden" {
		t.Fatalf("reason = %v, want Forbidden", body["reason"])
	}
	message, _ := body["message"].(string)
	for _, part := range parts {
		if !strings.Contains(message, part) {
			t.Fatalf("message = %q, want it to contain %q", message, part)
		}
	}
}

func readAllAndClose(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

func createStoredSAEscalationPod(t *testing.T, st *store.Store, name, namespace, sa string) {
	t.Helper()
	if _, err := st.CreatePod(saEscalationPod(name, namespace, sa)); err != nil {
		t.Fatalf("create pod %s/%s: %v", namespace, name, err)
	}
}

func createStoredSAEscalationDeployment(t *testing.T, st *store.Store, name, namespace, sa string) {
	t.Helper()
	if _, err := st.CreateDeployment(saEscalationDeployment(name, namespace, sa)); err != nil {
		t.Fatalf("create deployment %s/%s: %v", namespace, name, err)
	}
}

func createStoredSAEscalationJob(t *testing.T, st *store.Store, name, namespace, sa string) {
	t.Helper()
	if _, err := st.CreateJob(saEscalationJob(name, namespace, sa)); err != nil {
		t.Fatalf("create job %s/%s: %v", namespace, name, err)
	}
}

func createStoredSAEscalationCronJob(t *testing.T, st *store.Store, name, namespace, sa string) {
	t.Helper()
	if _, err := st.CreateCronJob(saEscalationCronJob(name, namespace, sa)); err != nil {
		t.Fatalf("create cronjob %s/%s: %v", namespace, name, err)
	}
}

func TestServiceAccountEscalationOnCreate(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	weak := newSAActor(t, ca, "weak")
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))

	t.Run("weak cannot run as strong", func(t *testing.T) {
		resp := weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-strong", "demo", "strong"))
		requireForbidden(t, resp,
			`pods "pod-strong" is forbidden: user "system:serviceaccount:demo:weak" cannot run a workload as ServiceAccount "strong": it lacks [list secrets (cluster-wide)]`)
		if _, err := env.st.GetPod("demo", "pod-strong"); err == nil {
			t.Fatal("the forbidden pod was stored")
		}
	})

	t.Run("weak cannot run a deployment as strong", func(t *testing.T) {
		resp := weak.do(t, http.MethodPost,
			env.URL("/apis/apps/v1/namespaces/demo/deployments"), saEscalationDeployment("dep-strong", "demo", "strong"))
		requireForbiddenContaining(t, resp,
			`deployments "dep-strong" is forbidden: user "system:serviceaccount:demo:weak"`,
			`cannot run a workload as ServiceAccount "strong"`, "list secrets")
	})

	t.Run("weak cannot run a job as strong", func(t *testing.T) {
		resp := weak.do(t, http.MethodPost,
			env.URL("/apis/batch/v1/namespaces/demo/jobs"), saEscalationJob("job-strong", "demo", "strong"))
		requireForbiddenContaining(t, resp,
			`jobs "job-strong" is forbidden: user "system:serviceaccount:demo:weak"`,
			`cannot run a workload as ServiceAccount "strong"`, "list secrets")
	})

	t.Run("weak cannot run a cronjob as strong", func(t *testing.T) {
		resp := weak.do(t, http.MethodPost,
			env.URL("/apis/batch/v1/namespaces/demo/cronjobs"), saEscalationCronJob("cron-strong", "demo", "strong"))
		requireForbiddenContaining(t, resp,
			`cronjobs "cron-strong" is forbidden: user "system:serviceaccount:demo:weak"`,
			`cannot run a workload as ServiceAccount "strong"`, "list secrets")
	})

	t.Run("the same ServiceAccount is always allowed", func(t *testing.T) {
		requireStatus(t, weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-weak", "demo", "weak")),
			http.StatusCreated)
	})

	t.Run("a weaker ServiceAccount is allowed", func(t *testing.T) {
		requireStatus(t, weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-weaker", "demo", "weaker")),
			http.StatusCreated)
	})

	t.Run("no ServiceAccount is allowed", func(t *testing.T) {
		requireStatus(t, weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-none", "demo", "")),
			http.StatusCreated)
	})

	t.Run("automount disabled is allowed", func(t *testing.T) {
		pod := saEscalationPod("pod-no-automount", "demo", "strong")
		pod.Spec.AutomountServiceAccountToken = boolPtr(false)
		requireStatus(t, weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), pod), http.StatusCreated)
	})

	t.Run("the deprecated serviceAccount field gives no credential", func(t *testing.T) {
		pod := saEscalationPod("pod-deprecated", "demo", "")
		pod.Spec.DeprecatedServiceAccount = "strong"
		requireStatus(t, weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), pod), http.StatusCreated)
	})

	t.Run("administrator is allowed", func(t *testing.T) {
		requireStatus(t, doAs(t, admin, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-admin", "demo", "strong")),
			http.StatusCreated)
	})

	t.Run("user alice with the same rights as weak is denied", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-alice", "demo", "strong"))
		requireForbidden(t, resp,
			`pods "pod-alice" is forbidden: user "alice" cannot run a workload as ServiceAccount "strong": it lacks [list secrets (cluster-wide)]`)
	})
}

func TestServiceAccountEscalationOnPatch(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	weak := newSAActor(t, ca, "weak")

	createStoredSAEscalationPod(t, env.st, "patch-pod", "demo", "weak")
	createStoredSAEscalationDeployment(t, env.st, "patch-dep", "demo", "weak")
	createStoredSAEscalationJob(t, env.st, "patch-job", "demo", "weak")
	createStoredSAEscalationCronJob(t, env.st, "patch-cron", "demo", "weak")

	cases := []struct {
		name string
		path string
		body map[string]interface{}
	}{
		{
			name: "pod",
			path: "/api/v1/namespaces/demo/pods/patch-pod",
			body: map[string]interface{}{"spec": map[string]interface{}{"serviceAccountName": "strong"}},
		},
		{
			name: "deployment",
			path: "/apis/apps/v1/namespaces/demo/deployments/patch-dep",
			body: map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
				"spec": map[string]interface{}{"serviceAccountName": "strong"},
			}}},
		},
		{
			name: "job",
			path: "/apis/batch/v1/namespaces/demo/jobs/patch-job",
			body: map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
				"spec": map[string]interface{}{"serviceAccountName": "strong"},
			}}},
		},
		{
			name: "cronjob",
			path: "/apis/batch/v1/namespaces/demo/cronjobs/patch-cron",
			body: map[string]interface{}{"spec": map[string]interface{}{"jobTemplate": map[string]interface{}{
				"spec": map[string]interface{}{"template": map[string]interface{}{
					"spec": map[string]interface{}{"serviceAccountName": "strong"},
				}},
			}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := weak.do(t, http.MethodPatch, env.URL(tc.path), tc.body)
			requireForbiddenContaining(t, resp,
				"cannot run a workload as ServiceAccount \"strong\"", "list secrets")
		})
	}

	if pod, err := env.st.GetPod("demo", "patch-pod"); err != nil || pod.Spec.ServiceAccountName != "weak" {
		t.Fatalf("the forbidden pod patch changed the stored pod: %v", err)
	}

	t.Run("deployment scale is not a template write", func(t *testing.T) {
		createStoredSAEscalationDeployment(t, env.st, "scale-dep", "demo", "strong")
		requireStatus(t, weak.do(t, http.MethodPatch,
			env.URL("/apis/apps/v1/namespaces/demo/deployments/scale-dep/scale"),
			map[string]interface{}{"spec": map[string]interface{}{"replicas": 1}}), http.StatusOK)
	})
}

func applyDeploymentBody(name, sa string) []byte {
	body := map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]interface{}{"name": name, "namespace": "demo"},
		"spec": map[string]interface{}{
			"replicas": 1,
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec": map[string]interface{}{
					"serviceAccountName": sa,
					"containers": []interface{}{map[string]interface{}{
						"name": "main", "image": "nginx:1.25",
					}},
				},
			},
		},
	}
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return data
}

func TestServiceAccountEscalationOnApply(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	weak := newSAActor(t, ca, "weak")

	t.Run("apply create", func(t *testing.T) {
		resp := weak.doRaw(t, http.MethodPatch,
			env.URL("/apis/apps/v1/namespaces/demo/deployments/apply-new"),
			"application/apply-patch+yaml", string(applyDeploymentBody("apply-new", "strong")))
		requireForbiddenContaining(t, resp,
			"cannot run a workload as ServiceAccount \"strong\"", "list secrets")
	})

	t.Run("apply update", func(t *testing.T) {
		createStoredSAEscalationDeployment(t, env.st, "apply-existing", "demo", "weak")
		resp := weak.doRaw(t, http.MethodPatch,
			env.URL("/apis/apps/v1/namespaces/demo/deployments/apply-existing"),
			"application/apply-patch+yaml", string(applyDeploymentBody("apply-existing", "strong")))
		requireForbiddenContaining(t, resp,
			"cannot run a workload as ServiceAccount \"strong\"", "list secrets")
		if dep, err := env.st.GetDeployment("demo", "apply-existing"); err != nil || dep.Spec.Template.Spec.ServiceAccountName != "weak" {
			t.Fatalf("the forbidden apply changed the stored deployment: %v", err)
		}
	})
}

func TestServiceAccountEscalationOnExecAttachAndEphemeral(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	weak := newSAActor(t, ca, "weak")
	equal := newSAActor(t, ca, "equal")

	createStoredSAEscalationPod(t, env.st, "strong-pod", "demo", "strong")
	createStoredSAEscalationPod(t, env.st, "weak-pod", "demo", "weak")

	execPath := "/api/v1/namespaces/demo/pods/strong-pod/exec?command=id"
	attachPath := "/api/v1/namespaces/demo/pods/strong-pod/attach"

	t.Run("weak cannot exec into a strong pod", func(t *testing.T) {
		resp := weak.do(t, http.MethodGet, env.URL(execPath), nil)
		requireForbidden(t, resp,
			`pods "strong-pod" is forbidden: user "system:serviceaccount:demo:weak" cannot exec into a pod that runs as ServiceAccount "strong": it lacks [list secrets (cluster-wide)]`)
	})

	t.Run("weak cannot attach to a strong pod", func(t *testing.T) {
		resp := weak.do(t, http.MethodGet, env.URL(attachPath), nil)
		requireForbidden(t, resp,
			`pods "strong-pod" is forbidden: user "system:serviceaccount:demo:weak" cannot attach to a pod that runs as ServiceAccount "strong": it lacks [list secrets (cluster-wide)]`)
	})

	t.Run("weak cannot add ephemeral containers to a strong pod", func(t *testing.T) {
		body := map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"spec": map[string]interface{}{
				"ephemeralcontainers": []interface{}{map[string]interface{}{
					"name": "debug", "image": "busybox:1.36", "targetContainerName": "main",
				}},
			},
		}
		resp := weak.do(t, http.MethodPatch,
			env.URL("/api/v1/namespaces/demo/pods/strong-pod/ephemeralcontainers"), body)
		requireForbiddenContaining(t, resp,
			"cannot add ephemeral containers to a pod that runs as ServiceAccount \"strong\"", "list secrets")
	})

	t.Run("an equal ServiceAccount may exec and attach", func(t *testing.T) {
		requireStatus(t, equal.do(t, http.MethodGet, env.URL(execPath), nil), http.StatusUpgradeRequired)
		requireStatus(t, equal.do(t, http.MethodGet, env.URL(attachPath), nil), http.StatusUpgradeRequired)
	})

	t.Run("the same ServiceAccount may exec into its own pod", func(t *testing.T) {
		requireStatus(t, weak.do(t, http.MethodGet,
			env.URL("/api/v1/namespaces/demo/pods/weak-pod/exec?command=id"), nil), http.StatusUpgradeRequired)
	})
}

func TestServiceAccountEscalationCountsGroupAndAggregatedRules(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	alice := tlsClient(ca.issue(t, "alice", nil))
	equal := newSAActor(t, ca, "equal")

	secretRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}}

	// The grouped ServiceAccount holds its rule only through a group subject.
	addRole(t, env.srv, "demo", "group-secrets", secretRule)
	addRoleBinding(t, env.srv, "demo", "group-secrets-binding", "Role", "group-secrets",
		rbacv1.Subject{Kind: "Group", Name: "system:serviceaccounts:demo"})

	t.Run("group subject counts for the ServiceAccount", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-grouped", "demo", "grouped"))
		requireForbiddenContaining(t, resp,
			"cannot run a workload as ServiceAccount \"grouped\"", "list secrets")
		requireStatus(t, equal.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-grouped-equal", "demo", "grouped")),
			http.StatusCreated)
	})

	// The aggregated ServiceAccount holds its rule only through aggregation.
	if _, err := env.st.CreateClusterRole(&rbacv1.ClusterRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacAPIVersion, Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{Name: "aggregated-strong"},
		AggregationRule: &rbacv1.AggregationRule{
			ClusterRoleSelectors: []metav1.LabelSelector{{
				MatchLabels: map[string]string{"aggregate-to-strong": "true"},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	addClusterRole(t, env.srv, "aggregated-part", map[string]string{"aggregate-to-strong": "true"}, secretRule)
	addClusterRoleBinding(t, env.srv, "aggregated-binding", "aggregated-strong",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "aggregated", Namespace: "demo"})

	t.Run("aggregated rules count for the ServiceAccount", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-aggregated", "demo", "aggregated"))
		requireForbiddenContaining(t, resp,
			"cannot run a workload as ServiceAccount \"aggregated\"", "list secrets")
		requireStatus(t, equal.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-aggregated-equal", "demo", "aggregated")),
			http.StatusCreated)
	})
}

func TestServiceAccountEscalationCoversHostNetworkPermission(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	weak := newSAActor(t, ca, "weak")
	hostUser := tlsClient(ca.issue(t, "hostuser", nil))

	hostRule := rbacv1.PolicyRule{APIGroups: []string{hostNetworkAPIGroup}, Resources: []string{hostNetworkResource}, Verbs: []string{hostNetworkVerb}}
	addClusterRole(t, env.srv, "hostnet-role", nil, hostRule)
	addClusterRoleBinding(t, env.srv, "hostnet-binding", "hostnet-role",
		rbacv1.Subject{Kind: "ServiceAccount", Name: "hostnet", Namespace: "demo"})

	t.Run("the host network permission must be covered", func(t *testing.T) {
		resp := weak.do(t, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-hostnet", "demo", "hostnet"))
		requireForbiddenContaining(t, resp,
			"cannot run a workload as ServiceAccount \"hostnet\"", "use hostnetworks.q8s.io")
	})

	t.Run("a caller with the host network permission covers it", func(t *testing.T) {
		addClusterRole(t, env.srv, "host-user-role", nil,
			rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create"}},
			hostRule,
		)
		addClusterRoleBinding(t, env.srv, "host-user-binding", "host-user-role", userSubject("hostuser"))
		requireStatus(t, doAs(t, hostUser, http.MethodPost,
			env.URL("/api/v1/namespaces/demo/pods"), saEscalationPod("pod-hostuser", "demo", "hostnet")),
			http.StatusCreated)
	})
}

func TestPolicyRulesCover(t *testing.T) {
	rule := func(group string, resources, verbs, names []string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: verbs, ResourceNames: names}
	}
	cases := []struct {
		name    string
		owner   []rbacv1.PolicyRule
		servant []rbacv1.PolicyRule
		want    bool
	}{
		{
			name:    "wildcard verb and resource cover a subresource",
			owner:   []rbacv1.PolicyRule{rule("", []string{"pods/*"}, []string{"*"}, nil)},
			servant: []rbacv1.PolicyRule{rule("", []string{"pods/exec"}, []string{"create"}, nil)},
			want:    true,
		},
		{
			name:    "a rule naming pods does not cover pods/exec",
			owner:   []rbacv1.PolicyRule{rule("", []string{"pods"}, []string{"create"}, nil)},
			servant: []rbacv1.PolicyRule{rule("", []string{"pods/exec"}, []string{"create"}, nil)},
			want:    false,
		},
		{
			name:    "wildcard api group covers the core group",
			owner:   []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"secrets"}, Verbs: []string{"list"}}},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"list"}, nil)},
			want:    true,
		},
		{
			name:    "an unrestricted owner rule covers any name",
			owner:   []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, nil)},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"db"})},
			want:    true,
		},
		{
			name:    "a named owner rule covers the same name",
			owner:   []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"db"})},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"db"})},
			want:    true,
		},
		{
			name:    "a named owner rule does not cover another name",
			owner:   []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"db"})},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"other"})},
			want:    false,
		},
		{
			name:    "a named owner rule does not cover an unrestricted rule",
			owner:   []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, []string{"db"})},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, nil)},
			want:    false,
		},
		{
			name:    "the union of owner rules covers several servant rules",
			owner:   []rbacv1.PolicyRule{rule("", []string{"pods"}, []string{"get"}, nil), rule("", []string{"secrets"}, []string{"list"}, nil)},
			servant: []rbacv1.PolicyRule{rule("", []string{"pods"}, []string{"get"}, nil), rule("", []string{"secrets"}, []string{"list"}, nil)},
			want:    true,
		},
		{
			name:    "a missing verb is not covered",
			owner:   []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"get"}, nil)},
			servant: []rbacv1.PolicyRule{rule("", []string{"secrets"}, []string{"list"}, nil)},
			want:    false,
		},
		{
			name:    "a nonResourceURL prefix covers a longer path",
			owner:   []rbacv1.PolicyRule{{NonResourceURLs: []string{"/healthz*"}, Verbs: []string{"get"}}},
			servant: []rbacv1.PolicyRule{{NonResourceURLs: []string{"/healthz/ready"}, Verbs: []string{"get"}}},
			want:    true,
		},
		{
			name:    "a resource rule does not cover a nonResourceURL",
			owner:   []rbacv1.PolicyRule{rule("", []string{"pods"}, []string{"get"}, nil)},
			servant: []rbacv1.PolicyRule{{NonResourceURLs: []string{"/healthz"}, Verbs: []string{"get"}}},
			want:    false,
		},
		{
			name:    "the host network permission is covered like any other rule",
			owner:   []rbacv1.PolicyRule{{APIGroups: []string{hostNetworkAPIGroup}, Resources: []string{hostNetworkResource}, Verbs: []string{hostNetworkVerb}}},
			servant: []rbacv1.PolicyRule{{APIGroups: []string{hostNetworkAPIGroup}, Resources: []string{hostNetworkResource}, Verbs: []string{hostNetworkVerb}}},
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := policyRulesCover(tc.owner, tc.servant); got != tc.want {
				t.Errorf("policyRulesCover() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestServiceAccountEscalationNamespacedRuleDoesNotCoverClusterRule pins that
// a rule the caller holds only in the namespace does not cover the same rule
// the ServiceAccount holds cluster-wide.
func TestServiceAccountEscalationNamespacedRuleDoesNotCoverClusterRule(t *testing.T) {
	env, _ := newHostAccessTestEnv(t)
	setupSAEscalationRBAC(t, env.srv)
	addRole(t, env.srv, "demo", "local-secrets",
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}})
	addRoleBinding(t, env.srv, "demo", "local-secrets-binding", "Role", "local-secrets",
		rbacv1.Subject{Kind: "User", Name: "bob"})
	bob := userInfo{Name: "bob", Groups: []string{"system:authenticated"}}
	missing := env.srv.missingServiceAccountPermissions(bob, "demo", "strong")
	if len(missing) != 1 || missing[0] != "list secrets (cluster-wide)" {
		t.Fatalf("missing = %v, want [list secrets (cluster-wide)]", missing)
	}

	addClusterRoleBinding(t, env.srv, "bob-secrets", "secret-lister", rbacv1.Subject{Kind: "User", Name: "bob"})
	if missing := env.srv.missingServiceAccountPermissions(bob, "demo", "strong"); len(missing) != 0 {
		t.Fatalf("missing = %v after a cluster-wide grant, want none", missing)
	}
}
