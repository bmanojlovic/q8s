package server

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
)

func selinuxTestPod(name, namespace string, opts *corev1.SELinuxOptions) *corev1.Pod {
	pod := hostAccessPod(name, namespace)
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{SELinuxOptions: opts}
	return pod
}

func TestSELinuxOptionsValidationWrites(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	createPodSecurityNamespace(t, env.st, "selinux-validation", nil)

	good := &corev1.SELinuxOptions{
		User:  "system_u",
		Role:  "object_r",
		Type:  "container_t",
		Level: "s0-s0:c0.c1023",
	}
	pod := selinuxTestPod("good", "selinux-validation", good)
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Type: "container_t", Level: "s0"},
	}
	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/selinux-validation/pods"), pod), http.StatusCreated)

	// Good values also work in Deployment, Job and CronJob pod templates.
	depPod := selinuxTestPod("good-dep", "selinux-validation", good)
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "good-dep", Namespace: "selinux-validation"},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "good-dep"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "good-dep"}},
				Spec:       depPod.Spec,
			},
		},
	}
	requireStatus(t, doAs(t, admin, http.MethodPost, env.URL("/apis/apps/v1/namespaces/selinux-validation/deployments"), dep), http.StatusCreated)

	badValues := []string{
		"bad value", "bad\nvalue", "bad=value", "bad\"value",
		"bad'value", "bad%value", "bad$value", `bad\value`,
		strings.Repeat("a", 257),
	}
	for i, value := range badValues {
		t.Run("bad container value", func(t *testing.T) {
			name := "bad-value-" + string(rune('a'+i))
			resp := doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/selinux-validation/pods"),
				selinuxTestPod(name, "selinux-validation", &corev1.SELinuxOptions{Type: value}))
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
			wantField := "spec.containers[0].securityContext.seLinuxOptions.type"
			if !strings.Contains(message, wantField) || !strings.Contains(message, "Invalid value") {
				t.Fatalf("message = %q, want field %q and Invalid value", message, wantField)
			}
		})
	}

	t.Run("bad pod-level value", func(t *testing.T) {
		pod := hostAccessPod("bad-pod-level", "selinux-validation")
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{
			SELinuxOptions: &corev1.SELinuxOptions{User: "bad user"},
		}
		resp := doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/selinux-validation/pods"), pod)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("status = %d, want 422: %s", resp.StatusCode, body)
		}
		body := statusBody(t, resp)
		message, _ := body["message"].(string)
		wantField := "spec.securityContext.seLinuxOptions.user"
		if !strings.Contains(message, wantField) || !strings.Contains(message, "Invalid value") {
			t.Fatalf("message = %q, want field %q and Invalid value", message, wantField)
		}
	})

	t.Run("bad init container value", func(t *testing.T) {
		pod := hostAccessPod("bad-init", "selinux-validation")
		pod.Spec.InitContainers = []corev1.Container{{
			Name:  "prepare",
			Image: "busybox:1.36",
			SecurityContext: &corev1.SecurityContext{
				SELinuxOptions: &corev1.SELinuxOptions{Level: "s0 bad"},
			},
		}}
		resp := doAs(t, admin, http.MethodPost, env.URL("/api/v1/namespaces/selinux-validation/pods"), pod)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("status = %d, want 422: %s", resp.StatusCode, body)
		}
		body := statusBody(t, resp)
		message, _ := body["message"].(string)
		wantField := "spec.initContainers[0].securityContext.seLinuxOptions.level"
		if !strings.Contains(message, wantField) || !strings.Contains(message, "Invalid value") {
			t.Fatalf("message = %q, want field %q and Invalid value", message, wantField)
		}
	})
}

func TestPodSecurityAdmissionSELinuxOptions(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))

	createPodSecurityNamespace(t, env.st, "selinux-baseline", nil)
	createPodSecurityNamespace(t, env.st, "selinux-privileged", map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
	})
	allowEdit(t, env.srv, "selinux-baseline", "alice")
	allowEdit(t, env.srv, "selinux-privileged", "alice")

	t.Run("baseline refuses container_logreader_t", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/selinux-baseline/pods"),
			selinuxTestPod("logreader-denied", "selinux-baseline", &corev1.SELinuxOptions{Type: "container_logreader_t"}))
		requirePodSecurityForbidden(t, resp, "pods", "logreader-denied")
		if _, err := env.st.GetPod("selinux-baseline", "logreader-denied"); err == nil {
			t.Fatal("pod with container_logreader_t was stored in a baseline namespace")
		}
	})

	t.Run("privileged accepts container_logreader_t", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/selinux-privileged/pods"),
			selinuxTestPod("logreader-ok", "selinux-privileged", &corev1.SELinuxOptions{Type: "container_logreader_t"})), http.StatusCreated)
		quadletPath := filepath.Join(env.quadletDir, names.Host(names.KindPodContainerFile, "selinux-privileged", "logreader-ok", ""))
		content, err := os.ReadFile(quadletPath)
		if err != nil {
			t.Fatalf("read rendered unit: %v", err)
		}
		if !strings.Contains(string(content), "SecurityLabelType=container_logreader_t\n") {
			t.Fatalf("rendered unit lacks container_logreader_t:\n%s", content)
		}
	})

	t.Run("baseline refuses user x", func(t *testing.T) {
		resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/selinux-baseline/pods"),
			selinuxTestPod("user-denied", "selinux-baseline", &corev1.SELinuxOptions{User: "x"}))
		requirePodSecurityForbidden(t, resp, "pods", "user-denied")
	})

	t.Run("privileged accepts user x", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/selinux-privileged/pods"),
			selinuxTestPod("user-ok", "selinux-privileged", &corev1.SELinuxOptions{User: "x"})), http.StatusCreated)
	})

	t.Run("baseline accepts container_init_t", func(t *testing.T) {
		requireStatus(t, doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/selinux-baseline/pods"),
			selinuxTestPod("init-ok", "selinux-baseline", &corev1.SELinuxOptions{Type: "container_init_t"})), http.StatusCreated)
	})
}

func TestEphemeralSELinuxOptions(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				SELinuxOptions: &corev1.SELinuxOptions{
					Type:  "container_t",
					Level: "s0",
					User:  "system_u",
				},
			},
			Containers: []corev1.Container{{Name: "web", Image: "nginx:latest"}},
		},
	}
	c := corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name:  "debugger",
		Image: "busybox:1.36",
		SecurityContext: &corev1.SecurityContext{
			SELinuxOptions: &corev1.SELinuxOptions{Type: "container_logreader_t"},
		},
	}}
	effective := ephemeralSELinuxOptions(pod.Spec, c)
	if effective == nil || effective.Type != "container_logreader_t" || effective.Level != "s0" || effective.User != "system_u" {
		t.Fatalf("effective SELinux options = %+v, want merged fields", effective)
	}
	args := strings.Join(ephemeralPodmanRunArgs(ephemeralRunOptions{
		PodmanName:      "default_web__debug_debugger",
		Container:       c,
		TargetContainer: "default_web",
		SELinuxOptions:  effective,
	}), " ")
	for _, want := range []string{
		"--security-opt label=type:container_logreader_t",
		"--security-opt label=level:s0",
		"--security-opt label=user:system_u",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("argv lacks %q: %s", want, args)
		}
	}

	// An ephemeral container without SELinux options keeps the old argv.
	plain := ephemeralPodmanRunArgs(ephemeralRunOptions{
		PodmanName:      "default_web__debug_debugger",
		Container:       corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"}},
		TargetContainer: "default_web",
	})
	if strings.Contains(strings.Join(plain, " "), "--security-opt") {
		t.Fatalf("plain ephemeral argv has unexpected --security-opt: %v", plain)
	}

	bad := c
	bad.SecurityContext = &corev1.SecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{Type: "bad value"},
	}
	err := validateNewEphemeralContainer(&pod.Spec, nil, 0, bad)
	if err == nil || !strings.Contains(err.Error(), "spec.ephemeralContainers[0].securityContext.seLinuxOptions.type") {
		t.Fatalf("validateNewEphemeralContainer err = %v, want SELinux field path", err)
	}
}
