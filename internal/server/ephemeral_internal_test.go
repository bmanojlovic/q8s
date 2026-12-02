package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

// fakeEphemeralPodman records podman invocations and answers the inspect call
// the namespace joining needs. No real podman is ever reached.
type fakeEphemeralPodman struct {
	mu    sync.Mutex
	calls [][]string
	pid   string
}

func (f *fakeEphemeralPodman) command(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), args...))
	f.mu.Unlock()
	if len(args) > 0 && args[0] == "inspect" {
		return []byte(f.pid), nil
	}
	return []byte("container-id\n"), nil
}

func (f *fakeEphemeralPodman) recorded() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeEphemeralPodman) count(first string) int {
	n := 0
	for _, call := range f.recorded() {
		if len(call) > 0 && call[0] == first {
			n++
		}
	}
	return n
}

func newEphemeralTestServer(t *testing.T) (*Server, *httptest.Server, *store.Store, *fakeEphemeralPodman) {
	t.Helper()
	fake := &fakeEphemeralPodman{pid: "4321\n"}
	old := podmanCommand
	podmanCommand = fake.command
	t.Cleanup(func() { podmanCommand = old })

	st := store.New()
	srv := &Server{config: Config{Store: st}}
	srv.mux = http.NewServeMux()
	srv.setupRoutes()
	ts := httptest.NewServer(srv.mux)
	t.Cleanup(ts.Close)
	return srv, ts, st, fake
}

func createEphemeralTestPod(t *testing.T, st *store.Store, ns, name string, ephemeral ...corev1.EphemeralContainer) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			Containers:          []corev1.Container{{Name: "web", Image: "nginx:latest"}},
			EphemeralContainers: ephemeral,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return created
}

func ephemeralPatchRequest(t *testing.T, method, url, contentType string, body interface{}) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func decodePodResponse(t *testing.T, resp *http.Response) *corev1.Pod {
	t.Helper()
	defer resp.Body.Close()
	var pod corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&pod); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	return &pod
}

// TestEphemeralPodmanRunArgs pins the argv for every namespace joining case.
func TestEphemeralPodmanRunArgs(t *testing.T) {
	container := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:       "debugger",
			Image:      "busybox:1.36",
			Command:    []string{"sh", "-c"},
			Args:       []string{"sleep 600"},
			WorkingDir: "/tmp",
			Stdin:      true,
			TTY:        true,
			Env:        []corev1.EnvVar{{Name: "A", Value: "1"}},
		},
		TargetContainerName: "web",
	}
	labels := map[string]string{
		"io.kubernetes.pod.name":       "web",
		ephemeralContainerLabel:        "debugger",
		"app.kubernetes.io/managed-by": "q8s",
	}

	tests := []struct {
		name string
		opts ephemeralRunOptions
		want []string
	}{
		{
			name: "single container without target",
			opts: ephemeralRunOptions{
				PodmanName:      "default_web__debug_debugger",
				Container:       container,
				Labels:          labels,
				TargetContainer: "default_web",
			},
			want: []string{
				"run", "-d", "--replace", "--name", "default_web__debug_debugger",
				"--log-driver", "journald",
				"-i", "-t",
				"--entrypoint", `["sh","-c"]`,
				"--workdir", "/tmp",
				"--env", "A=1",
				"--label", "app.kubernetes.io/managed-by=q8s",
				"--label", "io.kubernetes.pod.name=web",
				"--label", ephemeralContainerLabel + "=debugger",
				"--network", "container:default_web",
				"--ipc", "container:default_web",
				"--uts", "container:default_web",
				"busybox:1.36",
				"sleep 600",
			},
		},
		{
			name: "single container with target",
			opts: ephemeralRunOptions{
				PodmanName:      "default_web__debug_debugger",
				Container:       container,
				Labels:          labels,
				TargetContainer: "default_web",
				JoinPID:         true,
			},
			want: []string{
				"run", "-d", "--replace", "--name", "default_web__debug_debugger",
				"--log-driver", "journald",
				"-i", "-t",
				"--entrypoint", `["sh","-c"]`,
				"--workdir", "/tmp",
				"--env", "A=1",
				"--label", "app.kubernetes.io/managed-by=q8s",
				"--label", "io.kubernetes.pod.name=web",
				"--label", ephemeralContainerLabel + "=debugger",
				"--network", "container:default_web",
				"--ipc", "container:default_web",
				"--uts", "container:default_web",
				"--pid", "container:default_web",
				"busybox:1.36",
				"sleep 600",
			},
		},
		{
			name: "rootful single container with user namespace",
			opts: ephemeralRunOptions{
				PodmanName:      "default_web__debug_debugger",
				Container:       container,
				Labels:          labels,
				TargetContainer: "default_web",
				UseUserNS:       true,
			},
			want: []string{
				"run", "-d", "--replace", "--name", "default_web__debug_debugger",
				"--log-driver", "journald",
				"-i", "-t",
				"--entrypoint", `["sh","-c"]`,
				"--workdir", "/tmp",
				"--env", "A=1",
				"--label", "app.kubernetes.io/managed-by=q8s",
				"--label", "io.kubernetes.pod.name=web",
				"--label", ephemeralContainerLabel + "=debugger",
				"--network", "container:default_web",
				"--ipc", "container:default_web",
				"--uts", "container:default_web",
				"--userns", "container:default_web",
				"busybox:1.36",
				"sleep 600",
			},
		},
		{
			name: "pod shape without target",
			opts: ephemeralRunOptions{
				PodmanName:      "default_web__debug_debugger",
				Container:       container,
				Labels:          labels,
				PodShape:        true,
				PodmanPodName:   "default_web",
				TargetContainer: "default_web",
			},
			want: []string{
				"run", "-d", "--replace", "--name", "default_web__debug_debugger",
				"--log-driver", "journald",
				"-i", "-t",
				"--entrypoint", `["sh","-c"]`,
				"--workdir", "/tmp",
				"--env", "A=1",
				"--label", "app.kubernetes.io/managed-by=q8s",
				"--label", "io.kubernetes.pod.name=web",
				"--label", ephemeralContainerLabel + "=debugger",
				"--pod", "default_web",
				"busybox:1.36",
				"sleep 600",
			},
		},
		{
			name: "pod shape with target",
			opts: ephemeralRunOptions{
				PodmanName:      "default_web__debug_debugger",
				Container:       container,
				Labels:          labels,
				PodShape:        true,
				PodmanPodName:   "default_web",
				TargetContainer: "default_web",
				JoinPID:         true,
			},
			want: []string{
				"run", "-d", "--replace", "--name", "default_web__debug_debugger",
				"--log-driver", "journald",
				"-i", "-t",
				"--entrypoint", `["sh","-c"]`,
				"--workdir", "/tmp",
				"--env", "A=1",
				"--label", "app.kubernetes.io/managed-by=q8s",
				"--label", "io.kubernetes.pod.name=web",
				"--label", ephemeralContainerLabel + "=debugger",
				"--pod", "default_web",
				"--pid", "container:default_web",
				"busybox:1.36",
				"sleep 600",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ephemeralPodmanRunArgs(tc.opts)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv =\n%q\nwant\n%q", got, tc.want)
			}
			// The sync loop removes a finished debug container itself;
			// --rm raced podman's own state save (see ephemeralPodmanRunArgs).
			for _, arg := range got {
				if arg == "--rm" {
					t.Fatal("ephemeral container argv must not contain --rm")
				}
			}
		})
	}
}

func TestEphemeralContainersPatchStartsAndReportsRunning(t *testing.T) {
	_, ts, st, fake := newEphemeralTestServer(t)
	createEphemeralTestPod(t, st, "default", "web")

	url := ts.URL + "/api/v1/namespaces/default/pods/web/ephemeralcontainers"
	resp := ephemeralPatchRequest(t, http.MethodPatch, url,
		"application/strategic-merge-patch+json", map[string]interface{}{
			"spec": map[string]interface{}{
				"ephemeralContainers": []interface{}{map[string]interface{}{
					"name":                "debugger",
					"image":               "busybox:1.36",
					"targetContainerName": "web",
					"stdin":               true,
					"tty":                 true,
				}},
			},
		})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("PATCH status = %d: %s", resp.StatusCode, body)
	}
	pod := decodePodResponse(t, resp)
	if len(pod.Spec.EphemeralContainers) != 1 || pod.Spec.EphemeralContainers[0].Name != "debugger" {
		t.Fatalf("stored ephemeral containers = %+v", pod.Spec.EphemeralContainers)
	}
	if len(pod.Status.EphemeralContainerStatuses) != 1 {
		t.Fatalf("ephemeral statuses = %+v", pod.Status.EphemeralContainerStatuses)
	}
	cs := pod.Status.EphemeralContainerStatuses[0]
	if cs.State.Running == nil {
		t.Fatalf("ephemeral status is not running: %+v", cs)
	}
	if cs.Ready {
		t.Fatal("ephemeral container must never be ready")
	}

	if fake.count("inspect") != 1 {
		t.Fatalf("inspect calls = %d, want 1: %v", fake.count("inspect"), fake.recorded())
	}
	if fake.count("run") != 1 {
		t.Fatalf("run calls = %d, want 1: %v", fake.count("run"), fake.recorded())
	}
	var run []string
	for _, call := range fake.recorded() {
		if call[0] == "run" {
			run = call
		}
	}
	if run[1] != "-d" {
		t.Fatalf("run argv = %q, want -d", run)
	}
	if !strings.Contains(strings.Join(run, " "), "--pid container:default_web") {
		t.Fatalf("run argv does not join the target pid namespace: %q", run)
	}

	// GET serves the same whole Pod, including the new status.
	getResp := ephemeralPatchRequest(t, http.MethodGet, url, "", nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", getResp.StatusCode)
	}
	got := decodePodResponse(t, getResp)
	if len(got.Spec.EphemeralContainers) != 1 || len(got.Status.EphemeralContainerStatuses) != 1 {
		t.Fatalf("GET pod lost the ephemeral container: %+v", got)
	}
}

func TestEphemeralContainersUpdateOnlyGrows(t *testing.T) {
	_, ts, st, fake := newEphemeralTestServer(t)
	original := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
	}
	createEphemeralTestPod(t, st, "default", "web", original)
	url := ts.URL + "/api/v1/namespaces/default/pods/web/ephemeralcontainers"

	resp := ephemeralPatchRequest(t, http.MethodPatch, url,
		"application/merge-patch+json", map[string]interface{}{
			"spec": map[string]interface{}{
				"ephemeralContainers": []interface{}{map[string]interface{}{
					"name":  "debugger",
					"image": "nginx:latest",
				}},
			},
		})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("changed entry status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
	if fake.count("run") != 0 {
		t.Fatal("a rejected update started a container")
	}

	resp = ephemeralPatchRequest(t, http.MethodPut, url,
		"application/json", map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]interface{}{"name": "web", "namespace": "default"},
			"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{"name": "web", "image": "nginx:latest"}},
			},
		})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("removed entry status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()
	if fake.count("run") != 0 {
		t.Fatal("a rejected removal started a container")
	}

	// Appending is accepted, and only the new entry is started.
	resp = ephemeralPatchRequest(t, http.MethodPatch, url,
		"application/merge-patch+json", map[string]interface{}{
			"spec": map[string]interface{}{
				"ephemeralContainers": []interface{}{
					map[string]interface{}{"name": "debugger", "image": "busybox:1.36"},
					map[string]interface{}{"name": "second", "image": "busybox:1.36"},
				},
			},
		})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("append status = %d: %s", resp.StatusCode, body)
	}
	pod := decodePodResponse(t, resp)
	if len(pod.Spec.EphemeralContainers) != 2 || len(pod.Status.EphemeralContainerStatuses) != 2 {
		t.Fatalf("append result: %+v", pod)
	}
	if fake.count("run") != 1 {
		t.Fatalf("append started %d containers, want 1", fake.count("run"))
	}
}

func TestRegularPodPatchKeepsEphemeralContainers(t *testing.T) {
	_, ts, st, _ := newEphemeralTestServer(t)
	original := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
	}
	createEphemeralTestPod(t, st, "default", "web", original)

	resp := ephemeralPatchRequest(t, http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/web",
		"application/strategic-merge-patch+json", map[string]interface{}{
			"spec": map[string]interface{}{
				"containers":          []interface{}{map[string]interface{}{"name": "web", "image": "nginx:2.0"}},
				"ephemeralContainers": []interface{}{},
			},
		})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("regular PATCH status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()

	stored, err := st.GetPod("default", "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Spec.EphemeralContainers) != 1 || stored.Spec.EphemeralContainers[0].Name != "debugger" {
		t.Fatalf("regular PATCH changed ephemeralContainers: %+v", stored.Spec.EphemeralContainers)
	}
	if stored.Spec.Containers[0].Image != "nginx:2.0" {
		t.Fatalf("regular PATCH did not update the image: %+v", stored.Spec.Containers[0])
	}
}

func TestEphemeralContainerSelectors(t *testing.T) {
	srv, _, st, _ := newEphemeralTestServer(t)
	pod := createEphemeralTestPod(t, st, "default", "web", corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
	})
	if err := validateRequestedContainer(pod, "debugger"); err != nil {
		t.Fatalf("validateRequestedContainer rejected an ephemeral container: %v", err)
	}
	if got, want := srv.podContainerName("default", "web", "debugger"), "default_web__debug_debugger"; got != want {
		t.Fatalf("podContainerName = %q, want %q", got, want)
	}
	unit, container := podLogUnit(pod, "debugger")
	if unit != "" || container != "default_web__debug_debugger" {
		t.Fatalf("podLogUnit = (%q, %q), want no unit and the debug container name", unit, container)
	}
}

func TestEphemeralContainerRemoveArgs(t *testing.T) {
	got := ephemeralRemoveArgs("default", "web")
	want := []string{
		"rm", "-f",
		"--filter", "label=io.kubernetes.pod.namespace=default",
		"--filter", "label=io.kubernetes.pod.name=web",
		"--filter", "label=" + ephemeralContainerLabel,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remove argv = %q, want %q", got, want)
	}
	ns := ephemeralNamespaceRemoveArgs("default")
	if ns[len(ns)-1] != "label="+ephemeralContainerLabel {
		t.Fatalf("namespace remove argv = %q", ns)
	}
}

// TestEphemeralContainersRBAC pins that the subresource needs its own rule: a
// user bound to edit is refused, while an administrator identity bypasses
// authorization. cluster-admin covers it through its wildcard rule.
func TestEphemeralContainersRBAC(t *testing.T) {
	st := store.New()
	srv := &Server{config: Config{Store: st}}
	if _, err := st.CreateRoleBinding(&rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-edit", Namespace: "default"},
		Subjects:   []rbacv1.Subject{{Kind: "User", Name: "alice"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacAPIGroup, Kind: "ClusterRole", Name: "edit"},
	}); err != nil {
		t.Fatalf("CreateRoleBinding: %v", err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/namespaces/default/pods/web/ephemeralcontainers", nil)
	attrs := parseRequestAttributes(req)
	if attrs.Resource != "pods" || attrs.Subresource != "ephemeralcontainers" || attrs.Verb != "patch" {
		t.Fatalf("request attributes = %+v", attrs)
	}
	alice := userInfo{Name: "alice", Groups: []string{"system:authenticated"}}
	if allowed, _ := srv.authorize(alice, attrs); allowed {
		t.Fatal("edit must not grant pods/ephemeralcontainers")
	}
	admin := userInfo{Name: "operator", Groups: []string{"q8s-user", "system:authenticated"}}
	if allowed, _ := srv.authorize(admin, attrs); !allowed {
		t.Fatal("an administrator identity must be allowed")
	}
	if _, err := st.CreateClusterRoleBinding(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bob-cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "User", Name: "bob"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacAPIGroup, Kind: "ClusterRole", Name: "cluster-admin"},
	}); err != nil {
		t.Fatalf("CreateClusterRoleBinding: %v", err)
	}
	bob := userInfo{Name: "bob", Groups: []string{"system:authenticated"}}
	if allowed, _ := srv.authorize(bob, attrs); !allowed {
		t.Fatal("cluster-admin must grant pods/ephemeralcontainers through its wildcard rule")
	}
}

func TestValidateNewEphemeralContainerRejectsUnsupportedFields(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx"}}}
	base := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
	}
	cases := []struct {
		name    string
		mutate  func(*corev1.EphemeralContainer)
		wantSub string
	}{
		{"ports", func(c *corev1.EphemeralContainer) { c.Ports = []corev1.ContainerPort{{ContainerPort: 80}} }, "ports"},
		{"probe", func(c *corev1.EphemeralContainer) { c.LivenessProbe = &corev1.Probe{} }, "livenessProbe"},
		{"resources", func(c *corev1.EphemeralContainer) {
			c.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
		}, "resources"},
		{"restartPolicy", func(c *corev1.EphemeralContainer) {
			p := corev1.ContainerRestartPolicyAlways
			c.RestartPolicy = &p
		}, "restartPolicy"},
		{"volumeMounts", func(c *corev1.EphemeralContainer) {
			c.VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
		}, "not supported by q8s"},
		{"envFrom", func(c *corev1.EphemeralContainer) {
			c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{}}}
		}, "not supported by q8s"},
		{"valueFrom", func(c *corev1.EphemeralContainer) {
			c.Env = []corev1.EnvVar{{Name: "A", ValueFrom: &corev1.EnvVarSource{}}}
		}, "valueFrom"},
		{"privileged", func(c *corev1.EphemeralContainer) {
			yes := true
			c.SecurityContext = &corev1.SecurityContext{Privileged: &yes}
		}, "not supported by q8s"},
		{"other capability", func(c *corev1.EphemeralContainer) {
			c.SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE", "NET_ADMIN"}}}
		}, "only SYS_PTRACE"},
		{"bad target", func(c *corev1.EphemeralContainer) { c.TargetContainerName = "missing" }, "targetContainerName"},
		{"duplicate name", func(c *corev1.EphemeralContainer) { c.Name = "web" }, "Duplicate value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mutate(&c)
			err := validateNewEphemeralContainer(spec, nil, 0, c)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not mention %q", err, tc.wantSub)
			}
		})
	}
}

// kubectl debug's default profile sends empty resources and adds SYS_PTRACE;
// a security context without capabilities must not crash validation.
func TestValidateNewEphemeralContainerAcceptsKubectlDebugDefaults(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx"}}}
	uid := int64(1000)
	for name, sc := range map[string]*corev1.SecurityContext{
		"sys_ptrace":      {Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE"}}},
		"no capabilities": {RunAsUser: &uid},
	} {
		t.Run(name, func(t *testing.T) {
			c := corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: "debugger", Image: "busybox:1.36", SecurityContext: sc,
			}, TargetContainerName: "web"}
			if err := validateNewEphemeralContainer(spec, nil, 0, c); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
	args := ephemeralPodmanRunArgs(ephemeralRunOptions{
		PodmanName: "default_web__debug_debugger",
		Container: corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debugger", Image: "busybox:1.36",
			SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE"}}},
		}},
		TargetContainer: "default_web",
	})
	if !strings.Contains(strings.Join(args, " "), "--cap-add SYS_PTRACE") {
		t.Fatalf("argv lacks --cap-add SYS_PTRACE: %v", args)
	}
}

func TestPodmanEnvDropsServiceVariables(t *testing.T) {
	got := podmanEnv([]string{"PATH=/usr/bin", "NOTIFY_SOCKET=/run/notify", "LISTEN_PID=1", "LISTEN_FDS=2", "LISTEN_FDNAMES=a:b", "LISTEN_PIDFDID=3", "HOME=/home/alice"})
	if strings.Join(got, " ") != "PATH=/usr/bin HOME=/home/alice" {
		t.Fatalf("podmanEnv = %v", got)
	}
}
