package server

import (
	"net/http"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// hostNetworkGrantRule is the rule an administrator writes to delegate host
// network access: use hostnetworks.q8s.io, spelled out without wildcards.
func hostNetworkGrantRule() rbacv1.PolicyRule {
	return rbacv1.PolicyRule{
		APIGroups: []string{hostNetworkAPIGroup},
		Resources: []string{hostNetworkResource},
		Verbs:     []string{hostNetworkVerb},
	}
}

// addHostNetworkClusterRole stores the ClusterRole from the documented
// example, named per test so several grant shapes can coexist.
func addHostNetworkClusterRole(t *testing.T, s *Server, name string, rules ...rbacv1.PolicyRule) {
	t.Helper()
	if len(rules) == 0 {
		rules = []rbacv1.PolicyRule{hostNetworkGrantRule()}
	}
	addClusterRole(t, s, name, nil, rules...)
}

// allowEdit lets a user create and update workloads in namespace, the way the
// built-in edit ClusterRole does for the kinds used here.
func allowEdit(t *testing.T, s *Server, namespace, user string) {
	t.Helper()
	createRoleBindingForTest(t, s, namespace, user+"-edit", "ClusterRole", "edit", userSubject(user))
}

func hostNetworkDaemonSet(name, namespace string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					HostNetwork: true,
					Containers:  []corev1.Container{{Name: "main", Image: "nginx:1.25"}},
				},
			},
		},
	}
}

func hostNetworkDeployment(name, namespace string) *appsv1.Deployment {
	pod := hostNetworkPod(name, namespace)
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

func hostNetworkJob(name, namespace string) *batchv1.Job {
	pod := hostNetworkPod(name, namespace)
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: pod.Spec},
		},
	}
}

func hostNetworkCronJob(name, namespace string) *batchv1.CronJob {
	job := hostNetworkJob(name, namespace)
	return &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.CronJobSpec{
			Schedule:    "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: job.Spec},
		},
	}
}

// TestHostNetworkPodPermission covers the Pod create path: the permission
// comes only from an explicit ClusterRole rule bound in the object's
// namespace, while a namespaced Role or a wildcard rule grants nothing.
func TestHostNetworkPodPermission(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))

	for _, namespace := range []string{"team", "other", "rolens", "wild"} {
		allowEdit(t, env.srv, namespace, "alice")
	}
	allowEdit(t, env.srv, "other", "bob")

	// The documented grant: a ClusterRole with the explicit rule, bound in
	// the operator's namespace.
	addHostNetworkClusterRole(t, env.srv, "q8s-hostnetwork")
	createRoleBindingForTest(t, env.srv, "team", "alice-hostnetwork", "ClusterRole", "q8s-hostnetwork",
		userSubject("alice"))

	// The same rule in a namespaced Role must not count.
	createRoleForTest(t, env.srv, "rolens", "hostnetwork", hostNetworkGrantRule())
	createRoleBindingForTest(t, env.srv, "rolens", "alice-hostnetwork-role", "Role", "hostnetwork",
		userSubject("alice"))

	// A wildcard ClusterRole must not count either.
	addHostNetworkClusterRole(t, env.srv, "wildcard-hostnetwork",
		rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}})
	createRoleBindingForTest(t, env.srv, "wild", "alice-wildcard", "ClusterRole", "wildcard-hostnetwork",
		userSubject("alice"))

	t.Run("allowed in the granted namespace", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/team/pods"), hostNetworkPod("host-net", "team")), http.StatusCreated)
		stored, err := env.st.GetPod("team", "host-net")
		if err != nil {
			t.Fatalf("hostNetwork pod was not stored: %v", err)
		}
		if !stored.Spec.HostNetwork {
			t.Fatal("stored pod lost hostNetwork")
		}
	})

	t.Run("denied in another namespace without a grant", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/other/pods"), hostNetworkPod("host-net-other", "other"))
		requireHostNetworkForbidden(t, resp, "host-net-other", "other")
		if _, err := env.st.GetPod("other", "host-net-other"); err == nil {
			t.Fatal("denied create stored the pod")
		}
	})

	t.Run("clusterrolebinding grants every namespace", func(t *testing.T) {
		addClusterRoleBinding(t, env.srv, "bob-hostnetwork", "q8s-hostnetwork", userSubject("bob"))
		requireStatus(t, doAs(t, bob, http.MethodPost,
			env.URL("/api/v1/namespaces/other/pods"), hostNetworkPod("host-net-bob", "other")), http.StatusCreated)
	})

	t.Run("denied when the grant is a namespaced Role", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/rolens/pods"), hostNetworkPod("host-net-role", "rolens"))
		requireHostNetworkForbidden(t, resp, "host-net-role", "rolens")
	})

	t.Run("denied with a wildcard ClusterRole rule", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/wild/pods"), hostNetworkPod("host-net-wild", "wild"))
		requireHostNetworkForbidden(t, resp, "host-net-wild", "wild")
	})

	t.Run("dry-run follows the same decision", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/team/pods?dryRun=All"), hostNetworkPod("host-net-dry", "team")),
			http.StatusCreated)
		if _, err := env.st.GetPod("team", "host-net-dry"); err == nil {
			t.Fatal("allowed dry-run stored the pod")
		}
		resp := doAs(t, alice, http.MethodPost,
			env.URL("/api/v1/namespaces/other/pods?dryRun=All"), hostNetworkPod("host-net-dry-denied", "other"))
		requireHostNetworkForbidden(t, resp, "host-net-dry-denied", "other")
	})

	t.Run("hostNetwork with privileged stays administrator-only", func(t *testing.T) {
		pod := hostNetworkPod("host-net-privileged", "team")
		pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: boolPtr(true)}
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod)
		requireHostAccessForbidden(t, resp, "host-net-privileged", "spec.containers[0].securityContext.privileged")
	})
}

// TestHostNetworkPermissionWorkloadKinds covers Deployment, Job and CronJob,
// which check the same permission on their pod template.
func TestHostNetworkPermissionWorkloadKinds(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	allowEdit(t, env.srv, "team", "alice")
	allowEdit(t, env.srv, "team", "bob")
	addHostNetworkClusterRole(t, env.srv, "q8s-hostnetwork")
	createRoleBindingForTest(t, env.srv, "team", "alice-hostnetwork", "ClusterRole", "q8s-hostnetwork",
		userSubject("alice"))

	cases := []struct {
		name       string
		path       string
		body       func(string) interface{}
		wantStored func(string) error
	}{
		{
			name: "deployment",
			path: "/apis/apps/v1/namespaces/team/deployments",
			body: func(name string) interface{} { return hostNetworkDeployment(name, "team") },
			wantStored: func(name string) error {
				_, err := env.st.GetDeployment("team", name)
				return err
			},
		},
		{
			name: "daemonset",
			path: "/apis/apps/v1/namespaces/team/daemonsets",
			body: func(name string) interface{} { return hostNetworkDaemonSet(name, "team") },
			wantStored: func(name string) error {
				_, err := env.st.GetDeployment("team", name)
				return err
			},
		},
		{
			name: "job",
			path: "/apis/batch/v1/namespaces/team/jobs",
			body: func(name string) interface{} { return hostNetworkJob(name, "team") },
			wantStored: func(name string) error {
				_, err := env.st.GetJob("team", name)
				return err
			},
		},
		{
			name: "cronjob",
			path: "/apis/batch/v1/namespaces/team/cronjobs",
			body: func(name string) interface{} { return hostNetworkCronJob(name, "team") },
			wantStored: func(name string) error {
				_, err := env.st.GetCronJob("team", name)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run("allowed "+tc.name, func(t *testing.T) {
			name := "host-net-" + tc.name
			requireStatus(t, doAs(t, alice, http.MethodPost, env.URL(tc.path), tc.body(name)), http.StatusCreated)
			if err := tc.wantStored(name); err != nil {
				t.Fatalf("%s was not stored: %v", name, err)
			}
		})
		t.Run("denied "+tc.name, func(t *testing.T) {
			name := "host-net-denied-" + tc.name
			resp := doAs(t, bob, http.MethodPost, env.URL(tc.path), tc.body(name))
			requireHostNetworkForbidden(t, resp, name, "team")
			if err := tc.wantStored(name); err == nil {
				t.Fatalf("%s was stored without the permission", name)
			}
		})
	}
}

// TestHostNetworkPermissionUpdates covers update, patch and server-side apply:
// the permission is checked on the resulting object, so it can neither add
// hostNetwork without the grant nor keep an existing hostNetwork workload
// without it.
func TestHostNetworkPermissionUpdates(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	allowEdit(t, env.srv, "team", "alice")
	allowEdit(t, env.srv, "team", "bob")
	addHostNetworkClusterRole(t, env.srv, "q8s-hostnetwork")
	createRoleBindingForTest(t, env.srv, "team", "alice-hostnetwork", "ClusterRole", "q8s-hostnetwork",
		userSubject("alice"))

	podsURL := env.URL("/api/v1/namespaces/team/pods")
	requireStatus(t, doAs(t, admin, http.MethodPost, podsURL, hostAccessPod("plain", "team")), http.StatusCreated)

	t.Run("patch adding hostNetwork is denied without the grant", func(t *testing.T) {
		body := map[string]interface{}{"spec": map[string]interface{}{"hostNetwork": true}}
		resp := doAs(t, bob, http.MethodPatch, podsURL+"/plain", body)
		requireHostNetworkForbidden(t, resp, "plain", "team")
		pod, err := env.st.GetPod("team", "plain")
		if err != nil {
			t.Fatal(err)
		}
		if pod.Spec.HostNetwork {
			t.Fatal("denied patch set hostNetwork")
		}
	})

	t.Run("patch adding hostNetwork is allowed with the grant", func(t *testing.T) {
		body := map[string]interface{}{"spec": map[string]interface{}{"hostNetwork": true}}
		requireStatus(t, doAs(t, alice, http.MethodPatch, podsURL+"/plain", body), http.StatusOK)
		pod, err := env.st.GetPod("team", "plain")
		if err != nil {
			t.Fatal(err)
		}
		if !pod.Spec.HostNetwork {
			t.Fatal("allowed patch did not set hostNetwork")
		}
	})

	// Pods have no PUT in q8s; Deployments and Jobs do, and both keep the
	// host access check on update.
	deploymentsURL := env.URL("/apis/apps/v1/namespaces/team/deployments")
	jobsURL := env.URL("/apis/batch/v1/namespaces/team/jobs")
	requireStatus(t, doAs(t, admin, http.MethodPost, deploymentsURL, hostNetworkDeployment("already-hostnet", "team")),
		http.StatusCreated)
	requireStatus(t, doAs(t, admin, http.MethodPost, jobsURL, hostNetworkJob("already-hostnet", "team")),
		http.StatusCreated)

	t.Run("deployment update is denied without the grant", func(t *testing.T) {
		dep := hostNetworkDeployment("already-hostnet", "team")
		dep.Spec.Template.Spec.Containers[0].Image = "nginx:1.26"
		resp := doAs(t, bob, http.MethodPut, deploymentsURL+"/already-hostnet", dep)
		requireHostNetworkForbidden(t, resp, "already-hostnet", "team")
		stored, err := env.st.GetDeployment("team", "already-hostnet")
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.Spec.Template.Spec.Containers[0].Image; got != "nginx:1.25" {
			t.Fatalf("denied update changed the image to %q", got)
		}
	})

	t.Run("deployment update is allowed with the grant", func(t *testing.T) {
		dep := hostNetworkDeployment("already-hostnet", "team")
		dep.Spec.Template.Spec.Containers[0].Image = "nginx:1.27"
		requireStatus(t, doAs(t, alice, http.MethodPut, deploymentsURL+"/already-hostnet", dep), http.StatusOK)
		stored, err := env.st.GetDeployment("team", "already-hostnet")
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.Spec.Template.Spec.Containers[0].Image; got != "nginx:1.27" {
			t.Fatalf("allowed update left the image %q", got)
		}
	})

	t.Run("job update is denied without the grant", func(t *testing.T) {
		job := hostNetworkJob("already-hostnet", "team")
		job.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
		resp := doAs(t, bob, http.MethodPut, jobsURL+"/already-hostnet", job)
		requireHostNetworkForbidden(t, resp, "already-hostnet", "team")
		stored, err := env.st.GetJob("team", "already-hostnet")
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.Spec.Template.Spec.Containers[0].Image; got != "nginx:1.25" {
			t.Fatalf("denied update changed the image to %q", got)
		}
	})

	applyYAML := func(name string) string {
		return `apiVersion: v1
kind: Pod
metadata:
  name: ` + name + `
  namespace: team
spec:
  hostNetwork: true
  containers:
  - name: main
    image: nginx:1.25
`
	}

	t.Run("apply is denied without the grant", func(t *testing.T) {
		resp := doRawAs(t, bob, http.MethodPatch, podsURL+"/applied-hostnet",
			"application/apply-patch+yaml", applyYAML("applied-hostnet"))
		requireHostNetworkForbidden(t, resp, "applied-hostnet", "team")
		if _, err := env.st.GetPod("team", "applied-hostnet"); err == nil {
			t.Fatal("denied apply stored the pod")
		}
	})

	t.Run("apply is allowed with the grant", func(t *testing.T) {
		resp := doRawAs(t, alice, http.MethodPatch, podsURL+"/applied-hostnet",
			"application/apply-patch+yaml", applyYAML("applied-hostnet"))
		requireStatus(t, resp, http.StatusCreated)
		stored, err := env.st.GetPod("team", "applied-hostnet")
		if err != nil {
			t.Fatal(err)
		}
		if !stored.Spec.HostNetwork {
			t.Fatal("applied pod lost hostNetwork")
		}
	})

	t.Run("deployment patch adding hostNetwork", func(t *testing.T) {
		requireStatus(t, doAs(t, admin, http.MethodPost,
			env.URL("/apis/apps/v1/namespaces/team/deployments"), hostAccessPodTemplateDeployment("dep-plain", "team")),
			http.StatusCreated)
		body := map[string]interface{}{
			"spec": map[string]interface{}{
				"template": map[string]interface{}{
					"spec": map[string]interface{}{"hostNetwork": true},
				},
			},
		}
		resp := doAs(t, bob, http.MethodPatch,
			env.URL("/apis/apps/v1/namespaces/team/deployments/dep-plain"), body)
		requireHostNetworkForbidden(t, resp, "dep-plain", "team")
		requireStatus(t, doAs(t, alice, http.MethodPatch,
			env.URL("/apis/apps/v1/namespaces/team/deployments/dep-plain"), body), http.StatusOK)
		dep, err := env.st.GetDeployment("team", "dep-plain")
		if err != nil {
			t.Fatal(err)
		}
		if !dep.Spec.Template.Spec.HostNetwork {
			t.Fatal("allowed deployment patch did not set hostNetwork")
		}
	})
}

// hostAccessPodTemplateDeployment is a Deployment whose pod template uses no
// host access, so a patch can add hostNetwork to it.
func hostAccessPodTemplateDeployment(name, namespace string) *appsv1.Deployment {
	pod := hostAccessPod(name, namespace)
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

// TestHostNetworkPermissionCanI checks that the access reviews answer with the
// same rule the write paths enforce. The hostnetworks resource is virtual, so
// this is the discovery path kubectl auth can-i uses.
func TestHostNetworkPermissionCanI(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	carol := tlsClient(ca.issue(t, "carol", nil))
	dave := tlsClient(ca.issue(t, "dave", nil))

	addHostNetworkClusterRole(t, env.srv, "q8s-hostnetwork")
	createRoleBindingForTest(t, env.srv, "team", "alice-hostnetwork", "ClusterRole", "q8s-hostnetwork",
		userSubject("alice"))

	createRoleForTest(t, env.srv, "team", "hostnetwork", hostNetworkGrantRule())
	createRoleBindingForTest(t, env.srv, "team", "dave-hostnetwork-role", "Role", "hostnetwork",
		userSubject("dave"))

	addHostNetworkClusterRole(t, env.srv, "wildcard-hostnetwork",
		rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}})
	createRoleBindingForTest(t, env.srv, "team", "carol-wildcard", "ClusterRole", "wildcard-hostnetwork",
		userSubject("carol"))

	// The built-in cluster-admin role names the permission explicitly because
	// wildcards do not grant it; only an administrator can bind it.
	erin := tlsClient(ca.issue(t, "erin", nil))
	addClusterRoleBinding(t, env.srv, "erin-cluster-admin", "cluster-admin", userSubject("erin"))

	ssarURL := env.URL("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews")
	sarURL := env.URL("/apis/authorization.k8s.io/v1/subjectaccessreviews")

	t.Run("self review matches the grant", func(t *testing.T) {
		if !hostNetworkCanI(t, alice, ssarURL, "team") {
			t.Fatal("can-i use hostnetworks.q8s.io in the granted namespace = false, want true")
		}
		if hostNetworkCanI(t, alice, ssarURL, "other") {
			t.Fatal("can-i use hostnetworks.q8s.io in another namespace = true, want false")
		}
		if hostNetworkCanI(t, bob, ssarURL, "team") {
			t.Fatal("can-i without a grant = true, want false")
		}
		if hostNetworkCanI(t, dave, ssarURL, "team") {
			t.Fatal("can-i with only a namespaced Role = true, want false")
		}
		if hostNetworkCanI(t, carol, ssarURL, "team") {
			t.Fatal("can-i with a wildcard ClusterRole = true, want false")
		}
		if !hostNetworkCanI(t, erin, ssarURL, "team") {
			t.Fatal("can-i for a user bound to cluster-admin = false, want true")
		}
		requireStatus(t, doAs(t, erin, http.MethodPost,
			env.URL("/api/v1/namespaces/team/pods"), hostNetworkPod("host-net-admin", "team")), http.StatusCreated)
	})

	t.Run("subject access review matches the grant", func(t *testing.T) {
		if !hostNetworkCanIFor(t, admin, sarURL, "alice", "team") {
			t.Fatal("admin review of alice in the granted namespace = false, want true")
		}
		if hostNetworkCanIFor(t, admin, sarURL, "alice", "other") {
			t.Fatal("admin review of alice in another namespace = true, want false")
		}
		if hostNetworkCanIFor(t, admin, sarURL, "dave", "team") {
			t.Fatal("admin review of a Role grant = true, want false")
		}
		if hostNetworkCanIFor(t, admin, sarURL, "carol", "team") {
			t.Fatal("admin review of a wildcard grant = true, want false")
		}
		if !hostNetworkCanIFor(t, admin, sarURL, "erin", "team") {
			t.Fatal("admin review of a cluster-admin binding = false, want true")
		}
	})

	t.Run("ServiceAccount subject of a RoleBinding", func(t *testing.T) {
		createRoleBindingForTest(t, env.srv, "team", "operator-hostnetwork", "ClusterRole", "q8s-hostnetwork",
			rbacv1.Subject{Kind: "ServiceAccount", Namespace: "team", Name: "operator"})
		operator := userInfo{
			Name:   "system:serviceaccount:team:operator",
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:team", "system:authenticated"},
		}
		if !env.srv.hostNetworkPermitted(operator, "team") {
			t.Fatal("a ServiceAccount subject of a RoleBinding did not get the permission")
		}
		if env.srv.hostNetworkPermitted(operator, "other") {
			t.Fatal("the ServiceAccount got the permission in another namespace")
		}
	})
}

// hostNetworkCanI evaluates a SelfSubjectAccessReview for use on
// hostnetworks.q8s.io in namespace.
func hostNetworkCanI(t *testing.T, client *http.Client, ssarURL, namespace string) bool {
	t.Helper()
	resp := doAs(t, client, http.MethodPost, ssarURL, map[string]interface{}{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SelfSubjectAccessReview",
		"spec": map[string]interface{}{
			"resourceAttributes": hostNetworkAttributes(namespace),
		},
	})
	return reviewAllowed(t, resp)
}

// hostNetworkCanIFor evaluates a SubjectAccessReview that an administrator
// creates for user.
func hostNetworkCanIFor(t *testing.T, client *http.Client, sarURL, user, namespace string) bool {
	t.Helper()
	resp := doAs(t, client, http.MethodPost, sarURL, map[string]interface{}{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"spec": map[string]interface{}{
			"user":               user,
			"resourceAttributes": hostNetworkAttributes(namespace),
		},
	})
	return reviewAllowed(t, resp)
}

func hostNetworkAttributes(namespace string) map[string]interface{} {
	return map[string]interface{}{
		"namespace": namespace,
		"verb":      hostNetworkVerb,
		"group":     hostNetworkAPIGroup,
		"resource":  hostNetworkResource,
	}
}

func reviewAllowed(t *testing.T, resp *http.Response) bool {
	t.Helper()
	if resp.StatusCode != http.StatusCreated {
		body := statusBody(t, resp)
		t.Fatalf("access review status = %d, want 201: %v", resp.StatusCode, body)
	}
	status, ok := statusBody(t, resp)["status"].(map[string]interface{})
	if !ok {
		t.Fatal("access review has no status")
	}
	allowed, _ := status["allowed"].(bool)
	return allowed
}
