package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func metricsTestPod(t *testing.T, st *store.Store, ns, name string) {
	t.Helper()
	_, err := st.CreatePod(&corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "web", Image: "nginx:1.25"},
				{Name: "metrics", Image: "busybox:1.36"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
}

func decodeMetrics(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode metrics response: %v (body %s)", err, rec.Body.String())
	}
	return body
}

func TestPodMetricsGetReturnsSingleObject(t *testing.T) {
	st := store.New()
	metricsTestPod(t, st, "default", "demo-app")
	s := &Server{config: Config{Store: st}}

	original := podMetricsStats
	podMetricsStats = func(string) (string, string) { return "250000000n", "1024Ki" }
	t.Cleanup(func() { podMetricsStats = original })

	rec := httptest.NewRecorder()
	s.handlePodMetrics(rec, httptest.NewRequest(http.MethodGet,
		"/apis/metrics.k8s.io/v1beta1/namespaces/default/pods/demo-app", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	body := decodeMetrics(t, rec)
	if body["kind"] != "PodMetrics" {
		t.Errorf("kind = %v, want PodMetrics", body["kind"])
	}
	if _, ok := body["items"]; ok {
		t.Errorf("single PodMetrics response has items: %v", body)
	}
	meta, _ := body["metadata"].(map[string]interface{})
	if meta["name"] != "demo-app" || meta["namespace"] != "default" {
		t.Errorf("metadata = %v, want default/demo-app", meta)
	}
	containers, _ := body["containers"].([]interface{})
	if len(containers) != 2 {
		t.Fatalf("containers = %v, want 2", body["containers"])
	}
	first, _ := containers[0].(map[string]interface{})
	usage, _ := first["usage"].(map[string]interface{})
	if first["name"] != "web" || usage["cpu"] != "250000000n" || usage["memory"] != "1024Ki" {
		t.Errorf("container metrics = %v", containers[0])
	}
}

func TestPodMetricsGetUnknownPodIsNotFound(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}

	rec := httptest.NewRecorder()
	s.handlePodMetrics(rec, httptest.NewRequest(http.MethodGet,
		"/apis/metrics.k8s.io/v1beta1/namespaces/default/pods/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
	var status metav1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode Status: %v", err)
	}
	if status.Kind != "Status" || status.Reason != metav1.StatusReasonNotFound || status.Code != http.StatusNotFound {
		t.Errorf("status = %+v, want Kubernetes NotFound", status)
	}
	if status.Message != `pods.metrics.k8s.io "missing" not found` {
		t.Errorf("message = %q", status.Message)
	}
}

func TestPodMetricsListUnchanged(t *testing.T) {
	st := store.New()
	metricsTestPod(t, st, "default", "demo-app")
	metricsTestPod(t, st, "other", "other-app")
	s := &Server{config: Config{Store: st}}

	original := podMetricsStats
	podMetricsStats = func(string) (string, string) { return "1n", "1Ki" }
	t.Cleanup(func() { podMetricsStats = original })

	for _, path := range []string{
		"/apis/metrics.k8s.io/v1beta1/pods",
		"/apis/metrics.k8s.io/v1beta1/namespaces/default/pods",
	} {
		rec := httptest.NewRecorder()
		s.handlePodMetrics(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", path, rec.Code)
		}
		body := decodeMetrics(t, rec)
		if body["kind"] != "PodMetricsList" {
			t.Errorf("%s: kind = %v, want PodMetricsList", path, body["kind"])
		}
		items, _ := body["items"].([]interface{})
		want := 2
		if path != "/apis/metrics.k8s.io/v1beta1/pods" {
			want = 1
		}
		if len(items) != want {
			t.Errorf("%s: %d items, want %d", path, len(items), want)
		}
	}
}

func TestNodeMetricsGetReturnsSingleObject(t *testing.T) {
	s := &Server{config: Config{Store: store.New()}}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}

	rec := httptest.NewRecorder()
	s.handleNodeMetrics(rec, httptest.NewRequest(http.MethodGet,
		"/apis/metrics.k8s.io/v1beta1/nodes/"+hostname, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	body := decodeMetrics(t, rec)
	if body["kind"] != "NodeMetrics" {
		t.Errorf("kind = %v, want NodeMetrics", body["kind"])
	}
	if _, ok := body["items"]; ok {
		t.Errorf("single NodeMetrics response has items: %v", body)
	}
	meta, _ := body["metadata"].(map[string]interface{})
	if meta["name"] != hostname {
		t.Errorf("metadata.name = %v, want %s", meta["name"], hostname)
	}
	if _, ok := body["usage"].(map[string]interface{}); !ok {
		t.Errorf("usage = %v", body["usage"])
	}
}

func TestNodeMetricsGetUnknownNodeIsNotFound(t *testing.T) {
	s := &Server{config: Config{Store: store.New()}}
	rec := httptest.NewRecorder()
	s.handleNodeMetrics(rec, httptest.NewRequest(http.MethodGet,
		"/apis/metrics.k8s.io/v1beta1/nodes/not-this-node", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
	var status metav1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode Status: %v", err)
	}
	if status.Kind != "Status" || status.Reason != metav1.StatusReasonNotFound {
		t.Errorf("status = %+v, want Kubernetes NotFound", status)
	}
	if status.Message != `nodes.metrics.k8s.io "not-this-node" not found` {
		t.Errorf("message = %q", status.Message)
	}
}

func TestNodeMetricsListStillHasOneItem(t *testing.T) {
	s := &Server{config: Config{Store: store.New()}}
	rec := httptest.NewRecorder()
	s.handleNodeMetrics(rec, httptest.NewRequest(http.MethodGet, "/apis/metrics.k8s.io/v1beta1/nodes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := decodeMetrics(t, rec)
	if body["kind"] != "NodeMetricsList" {
		t.Errorf("kind = %v, want NodeMetricsList", body["kind"])
	}
	items, _ := body["items"].([]interface{})
	if len(items) != 1 {
		t.Errorf("items = %v, want one", body["items"])
	}
}

func TestMetricsSingleObjectRoutesAreRegistered(t *testing.T) {
	_, ts, _ := newNetTestServer(t, store.New(), t.TempDir(), t.TempDir())

	for _, path := range []string{
		"/apis/metrics.k8s.io/v1beta1/nodes/not-this-node",
		"/apis/metrics.k8s.io/v1beta1/namespaces/default/pods/missing",
	} {
		resp := netTestRequest(t, http.MethodGet, ts.URL+path, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404 (body %s)", path, resp.StatusCode, body)
		}
	}
}
