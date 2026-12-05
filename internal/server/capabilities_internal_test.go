package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

func capabilitySet(add, drop []string) *corev1.Capabilities {
	caps := &corev1.Capabilities{}
	for _, value := range add {
		caps.Add = append(caps.Add, corev1.Capability(value))
	}
	for _, value := range drop {
		caps.Drop = append(caps.Drop, corev1.Capability(value))
	}
	return caps
}

func capabilityPod(name, namespace string, caps *corev1.Capabilities) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: caps}
	return pod
}

func capabilityDeployment(name, namespace string, caps *corev1.Capabilities) *appsv1.Deployment {
	pod := capabilityPod(name, namespace, caps)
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

func capabilityJob(name, namespace string, caps *corev1.Capabilities) *batchv1.Job {
	pod := capabilityPod(name, namespace, caps)
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: pod.Spec},
		},
	}
}

func capabilityCronJob(name, namespace string, caps *corev1.Capabilities) *batchv1.CronJob {
	job := capabilityJob(name, namespace, caps)
	return &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: batchv1.CronJobSpec{
			Schedule:    "* * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: job.Spec},
		},
	}
}

func TestCapabilityValidation(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))

	kinds := []struct {
		name   string
		path   string
		body   func(string, *corev1.Capabilities) interface{}
		exists func(*store.Store, string) bool
	}{
		{
			name: "pod",
			path: "/api/v1/namespaces/team/pods",
			body: func(name string, caps *corev1.Capabilities) interface{} {
				return capabilityPod(name, "team", caps)
			},
			exists: func(st *store.Store, name string) bool {
				_, err := st.GetPod("team", name)
				return err == nil
			},
		},
		{
			name: "deployment",
			path: "/apis/apps/v1/namespaces/team/deployments",
			body: func(name string, caps *corev1.Capabilities) interface{} {
				return capabilityDeployment(name, "team", caps)
			},
			exists: func(st *store.Store, name string) bool {
				_, err := st.GetDeployment("team", name)
				return err == nil
			},
		},
		{
			name: "job",
			path: "/apis/batch/v1/namespaces/team/jobs",
			body: func(name string, caps *corev1.Capabilities) interface{} {
				return capabilityJob(name, "team", caps)
			},
			exists: func(st *store.Store, name string) bool {
				_, err := st.GetJob("team", name)
				return err == nil
			},
		},
		{
			name: "cronjob",
			path: "/apis/batch/v1/namespaces/team/cronjobs",
			body: func(name string, caps *corev1.Capabilities) interface{} {
				return capabilityCronJob(name, "team", caps)
			},
			exists: func(st *store.Store, name string) bool {
				_, err := st.GetCronJob("team", name)
				return err == nil
			},
		},
	}

	invalid := []string{
		"NOT_A_CAPABILITY",
		"net_admin",
		"NET ADMIN",
		"NET\nADMIN",
		"NET=ADMIN",
	}
	for _, kind := range kinds {
		for _, field := range []string{"add", "drop"} {
			for i, value := range invalid {
				t.Run(fmt.Sprintf("%s %s %d", kind.name, field, i), func(t *testing.T) {
					caps := &corev1.Capabilities{}
					if field == "add" {
						caps.Add = []corev1.Capability{corev1.Capability(value)}
					} else {
						caps.Drop = []corev1.Capability{corev1.Capability(value)}
					}
					name := fmt.Sprintf("bad-%s-%s-%d", kind.name, field, i)
					resp := doAs(t, admin, http.MethodPost, env.URL(kind.path), kind.body(name, caps))
					if resp.StatusCode != http.StatusUnprocessableEntity {
						body, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						t.Fatalf("status = %d, want 422: %s", resp.StatusCode, body)
					}
					body := statusBody(t, resp)
					if body["reason"] != "Invalid" {
						t.Fatalf("reason = %v, want Invalid", body["reason"])
					}
					message, _ := body["message"].(string)
					wantField := "securityContext.capabilities." + field + "[0]"
					if !strings.Contains(message, wantField) {
						t.Fatalf("message = %q, want field %q", message, wantField)
					}
					if kind.exists(env.st, name) {
						t.Fatalf("%s was stored after an invalid capability", name)
					}
				})
			}
		}
	}
}

func TestHostAccessCapabilities(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	allowEdit(t, env.srv, "team", "alice")
	addHostNetworkClusterRole(t, env.srv, "q8s-hostnetwork")
	createRoleBindingForTest(t, env.srv, "team", "alice-hostnetwork", "ClusterRole", "q8s-hostnetwork",
		userSubject("alice"))

	t.Run("non-admin add NET_ADMIN is forbidden", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-net-admin", "team", capabilitySet([]string{"NET_ADMIN"}, nil)))
		requireHostAccessForbidden(t, resp, "cap-net-admin",
			"spec.containers[0].securityContext.capabilities.add[NET_ADMIN]")
		if _, err := env.st.GetPod("team", "cap-net-admin"); err == nil {
			t.Fatal("pod with NET_ADMIN was stored for a non-administrator")
		}
	})

	t.Run("non-admin add CAP_NET_ADMIN is forbidden", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-prefixed", "team", capabilitySet([]string{"CAP_NET_ADMIN"}, nil)))
		requireHostAccessForbidden(t, resp, "cap-prefixed",
			"spec.containers[0].securityContext.capabilities.add[CAP_NET_ADMIN]")
	})

	t.Run("non-admin add ALL is forbidden", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-all", "team", capabilitySet([]string{"ALL"}, nil)))
		requireHostAccessForbidden(t, resp, "cap-all",
			"spec.containers[0].securityContext.capabilities.add[ALL]")
	})

	t.Run("non-admin add baseline CHOWN is allowed", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-chown", "team", capabilitySet([]string{"CHOWN"}, nil))), http.StatusCreated)
	})

	t.Run("non-admin drop ALL is allowed", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-drop-all", "team", capabilitySet(nil, []string{"ALL"}))), http.StatusCreated)
	})

	t.Run("hostNetwork with NET_ADMIN is still administrator-only", func(t *testing.T) {
		pod := capabilityPod("cap-host-net", "team", capabilitySet([]string{"NET_ADMIN"}, nil))
		pod.Spec.HostNetwork = true
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod)
		requireHostAccessForbidden(t, resp, "cap-host-net",
			"spec.containers[0].securityContext.capabilities.add[NET_ADMIN]")
	})

	t.Run("hostNetwork alone stays delegated", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			hostNetworkPod("cap-host-net-only", "team")), http.StatusCreated)
	})

	t.Run("administrator may add NET_ADMIN", func(t *testing.T) {
		requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-admin", "team", capabilitySet([]string{"NET_ADMIN"}, nil))), http.StatusCreated)
	})

	t.Run("administrator may add ALL", func(t *testing.T) {
		requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"),
			capabilityPod("cap-admin-all", "team", capabilitySet([]string{"ALL"}, nil))), http.StatusCreated)
	})

	t.Run("hostNetwork with NET_ADMIN is allowed for an administrator", func(t *testing.T) {
		pod := capabilityPod("cap-admin-host-net", "team", capabilitySet([]string{"NET_ADMIN"}, nil))
		pod.Spec.HostNetwork = true
		requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod), http.StatusCreated)
	})

	t.Run("deployment template follow the same rule", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/apis/apps/v1/namespaces/team/deployments"),
			capabilityDeployment("cap-dep", "team", capabilitySet([]string{"NET_ADMIN"}, nil)))
		requireHostAccessForbidden(t, resp, "cap-dep",
			"spec.containers[0].securityContext.capabilities.add[NET_ADMIN]")
	})
}

// TestClusterAdminBindingIsAdministrator pins that a ClusterRoleBinding to
// cluster-admin makes the subject an administrator, host access included,
// while a RoleBinding to cluster-admin (namespaced) does not.
func TestClusterAdminBindingIsAdministrator(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	addClusterRoleBinding(t, env.srv, "alice-admin", "cluster-admin", userSubject("alice"))
	createRoleBindingForTest(t, env.srv, "team", "bob-admin", "ClusterRole", "cluster-admin", userSubject("bob"))

	pod := func(name string) *corev1.Pod {
		p := capabilityPod(name, "team", capabilitySet([]string{"NET_ADMIN", "NET_RAW"}, nil))
		p.Spec.HostNetwork = true
		return p
	}
	requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod("alice-otbr")),
		http.StatusCreated)
	requireHostAccessForbidden(t, doAs(t, bob, http.MethodPost, env.URL("/api/v1/namespaces/team/pods"), pod("bob-otbr")),
		"bob-otbr", "spec.containers[0].securityContext.capabilities.add[NET_ADMIN]")

	if !env.srv.isAdministrator(userInfo{Name: "alice"}) {
		t.Fatal("alice bound to cluster-admin by a ClusterRoleBinding is not an administrator")
	}
	if env.srv.isAdministrator(userInfo{Name: "bob"}) {
		t.Fatal("a RoleBinding to cluster-admin made bob an administrator")
	}
}
