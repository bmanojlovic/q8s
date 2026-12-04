package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/store"
)

// downwardTestServer is a server with a canned namespace subnet, so a pod and
// a Deployment replica get a fixed address before their units are rendered.
func downwardTestServer(t *testing.T) (*Server, *httptest.Server, *store.Store, string, *fakeNetTestOps) {
	t.Helper()
	st := store.New()
	quadletDir := t.TempDir()
	srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"
	return srv, ts, st, quadletDir, fake
}

func downwardCreate(t *testing.T, ts *httptest.Server, path string, body interface{}) {
	t.Helper()
	resp := netTestRequest(t, http.MethodPost, ts.URL+path, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("create %s: status %d: %s", path, resp.StatusCode, raw)
	}
}

func downwardFieldEnv(name, fieldPath string) map[string]interface{} {
	return map[string]interface{}{
		"name": name,
		"valueFrom": map[string]interface{}{
			"fieldRef": map[string]interface{}{"fieldPath": fieldPath},
		},
	}
}

func downwardResourceEnv(name, resourceName, divisor, containerName string) map[string]interface{} {
	ref := map[string]interface{}{"resource": resourceName}
	if divisor != "" {
		ref["divisor"] = divisor
	}
	if containerName != "" {
		ref["containerName"] = containerName
	}
	return map[string]interface{}{
		"name": name,
		"valueFrom": map[string]interface{}{
			"resourceFieldRef": ref,
		},
	}
}

func downwardPodObject(name string, spec map[string]interface{}, labels, annotations map[string]interface{}) map[string]interface{} {
	metadata := map[string]interface{}{"name": name, "namespace": "default"}
	if labels != nil {
		metadata["labels"] = labels
	}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   metadata,
		"spec":       spec,
	}
}

func assertDownwardEnv(t *testing.T, content, name, value string) {
	t.Helper()
	line := "Environment=" + name + "=" + value
	if !strings.Contains(content, line+"\n") {
		t.Fatalf("missing %q in quadlet:\n%s", line, content)
	}
}

func TestDownwardAPIEnvRenderedForPod(t *testing.T) {
	_, ts, st, quadletDir, _ := downwardTestServer(t)

	labels := map[string]interface{}{"example.com/app.kubernetes": "demo-app"}
	annotations := map[string]interface{}{"example.com/build.version": "1.2.3"}
	env := []interface{}{
		downwardFieldEnv("POD_NAME", "metadata.name"),
		downwardFieldEnv("POD_NAMESPACE", "metadata.namespace"),
		downwardFieldEnv("POD_UID", "metadata.uid"),
		downwardFieldEnv("POD_LABEL", "metadata.labels['example.com/app.kubernetes']"),
		downwardFieldEnv("POD_ANNOTATION", "metadata.annotations['example.com/build.version']"),
		downwardFieldEnv("NODE_NAME", "spec.nodeName"),
		downwardFieldEnv("SERVICE_ACCOUNT", "spec.serviceAccountName"),
		downwardFieldEnv("HOST_IP", "status.hostIP"),
		downwardFieldEnv("HOST_IPS", "status.hostIPs"),
		downwardFieldEnv("POD_IP", "status.podIP"),
		downwardFieldEnv("POD_IPS", "status.podIPs"),
		downwardResourceEnv("CPU_CORES", "limits.cpu", "", ""),
		downwardResourceEnv("CPU_MILLI", "limits.cpu", "1m", ""),
		downwardResourceEnv("CPU_REQUEST_CORES", "requests.cpu", "", ""),
		downwardResourceEnv("CPU_REQUEST_MILLI", "requests.cpu", "1m", ""),
		downwardResourceEnv("MEMORY_BYTES", "limits.memory", "", ""),
		downwardResourceEnv("MEMORY_MI", "limits.memory", "1Mi", ""),
		downwardResourceEnv("MEMORY_REQUEST_MI", "requests.memory", "1Mi", ""),
		downwardResourceEnv("STORAGE_GI", "limits.ephemeral-storage", "1Gi", ""),
	}
	spec := map[string]interface{}{
		"containers": []interface{}{
			map[string]interface{}{
				"name":  "demo-app",
				"image": "busybox",
				"env":   env,
				"resources": map[string]interface{}{
					"limits": map[string]interface{}{
						"cpu":               "250m",
						"memory":            "512Mi",
						"ephemeral-storage": "1Gi",
					},
					"requests": map[string]interface{}{"cpu": "100m"},
				},
			},
			map[string]interface{}{
				"name":  "no-limits",
				"image": "busybox",
				"env": []interface{}{
					downwardResourceEnv("NODE_CPU", "limits.cpu", "", ""),
					downwardResourceEnv("NO_REQUEST_CPU", "requests.cpu", "1m", ""),
					downwardResourceEnv("OTHER_MEMORY_MI", "requests.memory", "1Mi", "demo-app"),
				},
			},
		},
	}
	downwardCreate(t, ts, "/api/v1/namespaces/default/pods", downwardPodObject("downward-pod", spec, labels, annotations))

	pod, err := st.GetPod("default", "downward-pod")
	if err != nil {
		t.Fatalf("get stored pod: %v", err)
	}
	if pod.Status.PodIP == "" {
		t.Fatal("expected the test server to assign a pod IP")
	}
	hostIP := pod.Status.HostIP
	if hostIP == "" {
		t.Fatal("expected status.hostIP on the stored pod")
	}

	main := netTestReadFile(t, filepath.Join(quadletDir, "default_downward-pod_demo-app.container"))
	assertDownwardEnv(t, main, "POD_NAME", "downward-pod")
	assertDownwardEnv(t, main, "POD_NAMESPACE", "default")
	assertDownwardEnv(t, main, "POD_UID", string(pod.UID))
	assertDownwardEnv(t, main, "POD_LABEL", "demo-app")
	assertDownwardEnv(t, main, "POD_ANNOTATION", "1.2.3")
	assertDownwardEnv(t, main, "NODE_NAME", pod.Spec.NodeName)
	assertDownwardEnv(t, main, "SERVICE_ACCOUNT", "default")
	assertDownwardEnv(t, main, "HOST_IP", hostIP)
	assertDownwardEnv(t, main, "HOST_IPS", hostIP)
	assertDownwardEnv(t, main, "POD_IP", pod.Status.PodIP)
	assertDownwardEnv(t, main, "POD_IPS", pod.Status.PodIPs[0].IP)
	assertDownwardEnv(t, main, "CPU_CORES", "1")
	assertDownwardEnv(t, main, "CPU_MILLI", "250")
	assertDownwardEnv(t, main, "CPU_REQUEST_CORES", "1")
	assertDownwardEnv(t, main, "CPU_REQUEST_MILLI", "100")
	assertDownwardEnv(t, main, "MEMORY_BYTES", "536870912")
	assertDownwardEnv(t, main, "MEMORY_MI", "512")
	assertDownwardEnv(t, main, "MEMORY_REQUEST_MI", "512")
	assertDownwardEnv(t, main, "STORAGE_GI", "1")

	second := netTestReadFile(t, filepath.Join(quadletDir, "default_downward-pod_no-limits.container"))
	assertDownwardEnv(t, second, "NODE_CPU", strconv.Itoa(runtime.NumCPU()))
	assertDownwardEnv(t, second, "NO_REQUEST_CPU", "0")
	assertDownwardEnv(t, second, "OTHER_MEMORY_MI", "512")
}

func TestDownwardAPIEnvRenderedForDeploymentReplica(t *testing.T) {
	_, ts, st, quadletDir, _ := downwardTestServer(t)

	env := []interface{}{
		downwardFieldEnv("POD_NAME", "metadata.name"),
		downwardFieldEnv("POD_NAMESPACE", "metadata.namespace"),
		downwardFieldEnv("POD_UID", "metadata.uid"),
		downwardFieldEnv("POD_IP", "status.podIP"),
	}
	body := map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": "web"}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "web"}},
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "demo-app", "image": "busybox", "env": env},
					},
				},
			},
		},
	}
	downwardCreate(t, ts, "/apis/apps/v1/namespaces/default/deployments", body)

	replica, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("get stored replica pod: %v", err)
	}
	if replica.Status.PodIP == "" {
		t.Fatal("expected the test server to assign the replica a pod IP")
	}
	content := netTestReadFile(t, filepath.Join(quadletDir, "default_web-0.container"))
	assertDownwardEnv(t, content, "POD_NAME", "web-0")
	assertDownwardEnv(t, content, "POD_NAMESPACE", "default")
	assertDownwardEnv(t, content, "POD_UID", string(replica.UID))
	assertDownwardEnv(t, content, "POD_IP", replica.Status.PodIP)
	if strings.Contains(content, "Environment=POD_NAME=web\n") {
		t.Fatalf("replica rendered the Deployment name instead of its own:\n%s", content)
	}
}

func TestDownwardAPIEnvHostNetworkPod(t *testing.T) {
	_, ts, st, quadletDir, _ := downwardTestServer(t)

	env := []interface{}{
		downwardFieldEnv("POD_IP", "status.podIP"),
		downwardFieldEnv("POD_IPS", "status.podIPs"),
		downwardFieldEnv("HOST_IP", "status.hostIP"),
	}
	spec := map[string]interface{}{
		"hostNetwork": true,
		"containers": []interface{}{
			map[string]interface{}{"name": "hostpod", "image": "busybox", "env": env},
		},
	}
	downwardCreate(t, ts, "/api/v1/namespaces/default/pods", downwardPodObject("hostpod", spec, nil, nil))

	pod, err := st.GetPod("default", "hostpod")
	if err != nil {
		t.Fatalf("get stored pod: %v", err)
	}
	if pod.Status.PodIP == "" || pod.Status.PodIP != pod.Status.HostIP {
		t.Fatalf("hostNetwork pod IP = %q, host IP = %q; want the node IP for both", pod.Status.PodIP, pod.Status.HostIP)
	}
	content := netTestReadFile(t, filepath.Join(quadletDir, "default_hostpod.container"))
	assertDownwardEnv(t, content, "POD_IP", pod.Status.PodIP)
	assertDownwardEnv(t, content, "POD_IPS", pod.Status.PodIP)
	assertDownwardEnv(t, content, "HOST_IP", pod.Status.HostIP)
}

func TestDownwardAPIEnvRenderedForJob(t *testing.T) {
	_, ts, st, quadletDir, _ := downwardTestServer(t)

	env := []interface{}{
		downwardFieldEnv("POD_NAME", "metadata.name"),
		downwardFieldEnv("POD_NAMESPACE", "metadata.namespace"),
		downwardFieldEnv("POD_UID", "metadata.uid"),
		downwardFieldEnv("POD_IP", "status.podIP"),
		downwardFieldEnv("NODE_NAME", "spec.nodeName"),
		downwardFieldEnv("SERVICE_ACCOUNT", "spec.serviceAccountName"),
		downwardFieldEnv("JOB_LABEL", "metadata.labels['job-name']"),
	}
	body := map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]interface{}{"name": "batch", "namespace": "default"},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "batch"}},
				"spec": map[string]interface{}{
					"restartPolicy": "Never",
					"containers": []interface{}{
						map[string]interface{}{"name": "worker", "image": "busybox", "env": env},
					},
				},
			},
		},
	}
	downwardCreate(t, ts, "/apis/batch/v1/namespaces/default/jobs", body)

	job, err := st.GetJob("default", "batch")
	if err != nil {
		t.Fatalf("get stored job: %v", err)
	}
	resp := netTestRequest(t, http.MethodGet, ts.URL+"/api/v1/namespaces/default/pods/batch-run", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("get derived job pod: status %d: %s", resp.StatusCode, raw)
	}
	var derivedPod map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&derivedPod); err != nil {
		t.Fatalf("decode derived job pod: %v", err)
	}
	metadata, _ := derivedPod["metadata"].(map[string]interface{})
	status, _ := derivedPod["status"].(map[string]interface{})
	podUID, _ := metadata["uid"].(string)
	podIP, _ := status["podIP"].(string)
	if podUID == "" || podIP == "" {
		t.Fatalf("derived job pod has uid %q and podIP %q", podUID, podIP)
	}

	content := netTestReadFile(t, filepath.Join(quadletDir, "default_batch__job.container"))
	assertDownwardEnv(t, content, "POD_NAME", "batch-run")
	assertDownwardEnv(t, content, "POD_NAMESPACE", "default")
	assertDownwardEnv(t, content, "POD_UID", podUID)
	assertDownwardEnv(t, content, "POD_IP", podIP)
	assertDownwardEnv(t, content, "NODE_NAME", nodeName())
	assertDownwardEnv(t, content, "SERVICE_ACCOUNT", "default")
	assertDownwardEnv(t, content, "JOB_LABEL", job.Name)
}

func TestDownwardAPIEnvRenderedForCronJob(t *testing.T) {
	_, ts, _, quadletDir, _ := downwardTestServer(t)

	env := []interface{}{
		downwardFieldEnv("POD_NAMESPACE", "metadata.namespace"),
		downwardFieldEnv("NODE_NAME", "spec.nodeName"),
		downwardFieldEnv("SERVICE_ACCOUNT", "spec.serviceAccountName"),
		downwardFieldEnv("POD_IP", "status.podIP"),
		downwardFieldEnv("HOST_IP", "status.hostIP"),
		downwardFieldEnv("CRON_LABEL", "metadata.labels['example.com/cron']"),
	}
	body := map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "CronJob",
		"metadata":   map[string]interface{}{"name": "nightly", "namespace": "default"},
		"spec": map[string]interface{}{
			"schedule": "0 * * * *",
			"jobTemplate": map[string]interface{}{
				"spec": map[string]interface{}{
					"template": map[string]interface{}{
						"metadata": map[string]interface{}{"labels": map[string]interface{}{"example.com/cron": "nightly"}},
						"spec": map[string]interface{}{
							"hostNetwork": true,
							"containers": []interface{}{
								map[string]interface{}{"name": "task", "image": "busybox", "env": env},
							},
						},
					},
				},
			},
		},
	}
	downwardCreate(t, ts, "/apis/batch/v1/namespaces/default/cronjobs", body)

	nodeIP := getInternalIP()
	content := netTestReadFile(t, filepath.Join(quadletDir, "default_nightly__cron.container"))
	assertDownwardEnv(t, content, "POD_NAMESPACE", "default")
	assertDownwardEnv(t, content, "NODE_NAME", nodeName())
	assertDownwardEnv(t, content, "SERVICE_ACCOUNT", "default")
	assertDownwardEnv(t, content, "POD_IP", nodeIP)
	assertDownwardEnv(t, content, "HOST_IP", nodeIP)
	assertDownwardEnv(t, content, "CRON_LABEL", "nightly")
}

func TestDownwardFieldRefJoinsLists(t *testing.T) {
	facts := downwardEnvFacts{
		hostIP:     "192.0.2.10",
		hostIPs:    []string{"192.0.2.10", "192.0.2.11"},
		podIP:      "192.0.2.20",
		podIPKnown: true,
		podIPs:     []string{"192.0.2.20", "192.0.2.21"},
		labels:     map[string]string{"example.com/app.kubernetes": "demo-app"},
	}
	cases := []struct {
		fieldPath string
		want      string
	}{
		{"status.hostIP", "192.0.2.10"},
		{"status.hostIPs", "192.0.2.10,192.0.2.11"},
		{"status.podIP", "192.0.2.20"},
		{"status.podIPs", "192.0.2.20,192.0.2.21"},
		{"metadata.labels['example.com/app.kubernetes']", "demo-app"},
		// A missing label key is an empty value in Kubernetes, not an error.
		{"metadata.labels['example.com/missing']", ""},
	}
	for _, tc := range cases {
		got, err := downwardFieldRefValue(facts, &corev1.ObjectFieldSelector{FieldPath: tc.fieldPath})
		if err != nil {
			t.Fatalf("%s: %v", tc.fieldPath, err)
		}
		if got != tc.want {
			t.Fatalf("%s = %q, want %q", tc.fieldPath, got, tc.want)
		}
	}

	// A CronJob run pod's name and UID are not known at render time; an object
	// stored before validation existed must fail instead of rendering "".
	for _, fieldPath := range []string{"metadata.name", "metadata.uid", "status.podIP", "status.podIPs"} {
		if _, err := downwardFieldRefValue(downwardEnvFacts{}, &corev1.ObjectFieldSelector{FieldPath: fieldPath}); err == nil {
			t.Fatalf("%s: expected an error for a value unknown at render time", fieldPath)
		}
	}
}
