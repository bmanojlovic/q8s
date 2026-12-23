package server_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/server"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

// --- test helpers ---

func genTestCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return
}

func newTestServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	st := store.New()
	srv, err := server.New(server.Config{
		Store:   st,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
		// CACert nil → auth disabled
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

func get(t *testing.T, url string) *http.Response {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func post(t *testing.T, url string, body interface{}) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func do(t *testing.T, method, url string, body interface{}) *http.Response {
	t.Helper()
	var rb io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rb = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rb)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

// strategicPatch sends body as a Kubernetes strategic merge patch, the way
// kubectl apply does.
func strategicPatch(t *testing.T, url string, body interface{}) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("PATCH %s: %v", url, err)
	}
	req.Header.Set("Content-Type", "application/strategic-merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH %s: %v", url, err)
	}
	return resp
}

func decodeBody(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	defer resp.Body.Close()
	var m map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return m
}

func assertStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("expected status %d, got %d: %s", want, resp.StatusCode, body)
	}
}

func assertKind(t *testing.T, m map[string]interface{}, want string) {
	t.Helper()
	if m["kind"] != want {
		t.Fatalf("expected kind=%q, got %v", want, m["kind"])
	}
}

// --- Discovery ---

func TestHealthz(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/healthz")
	assertStatus(t, resp, 200)
	resp.Body.Close()
}

func TestVersion(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/version")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	if m["major"] != "1" {
		t.Fatalf("expected major=1, got %v", m["major"])
	}
}

func TestAPIRoot(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIVersions")
}

func TestAPIV1(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIResourceList")
}

func TestAPIsRoot(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIGroupList")
}

func TestBatchRoot(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/batch")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIGroup")
}

func TestBatchV1(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/batch/v1")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIResourceList")
}

// --- Namespace ---

func nsBody(name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]interface{}{"name": name},
	}
}

func TestNamespaceList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/namespaces")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "NamespaceList")
}

func TestNamespaceCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces", nsBody("testing"))
	assertStatus(t, resp, 201)
	assertKind(t, decodeBody(t, resp), "Namespace")

	resp = get(t, ts.URL+"/api/v1/namespaces/testing")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/testing", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/testing")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestNamespaceDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces", nsBody("dup"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/api/v1/namespaces", nsBody("dup"))
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestNamespaceDeleteNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/nonexistent", nil)
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

// --- Pod ---

func podBody(ns, name, image string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"containers": []interface{}{
				map[string]interface{}{"name": name, "image": image},
			},
		},
	}
}

func TestPodCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "nginx", "nginx:latest"))
	assertStatus(t, resp, 201)
	assertKind(t, decodeBody(t, resp), "Pod")

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	assertKind(t, m, "PodList")
	items, _ := m["items"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("expected 1 pod in list, got %d", len(items))
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/nginx")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/nginx", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/nginx")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestPodDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := podBody("default", "dupe", "nginx")
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestPodBadJSON(t *testing.T) {
	ts, _ := newTestServer(t)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/namespaces/default/pods", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, 400)
	resp.Body.Close()
}

func TestNameValidationBlocksPathTraversal(t *testing.T) {
	ts, _ := newTestServer(t)

	// A ConfigMap whose namespace is a traversal string, submitted directly
	// to the server (bypassing kubectl's own client-side name validation,
	// which is not a server-side control) — this used to write files outside
	// ConfigDir via filepath.Join(ConfigDir, cm.Namespace, cm.Name).
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "x",
			"namespace": "../../../../../../tmp/q8s-test-should-not-exist",
		},
		"data": map[string]string{"proof": "should never be written"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", body)
	assertStatus(t, resp, 400)
	resp.Body.Close()

	// A data key containing a traversal sequence must also be rejected —
	// this can be introduced via PATCH on an otherwise-valid object, so it
	// needs its own check independent of namespace/name.
	resp = post(t, ts.URL+"/api/v1/namespaces/default/configmaps", map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "safe-name"},
		"data":       map[string]string{"../../evil": "value"},
	})
	assertStatus(t, resp, 400)
	resp.Body.Close()

	// A namespace/name starting with '-' must be rejected too (argument
	// injection into podman/systemctl command-line arguments built from
	// these values, e.g. "podman rm -f <ns>-<name>").
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("-flaglike", "x", "nginx:latest"))
	assertStatus(t, resp, 400)
	resp.Body.Close()

	// Sanity check: an ordinary, valid ConfigMap still works.
	resp = post(t, ts.URL+"/api/v1/namespaces/default/configmaps", map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "valid-name"},
		"data":       map[string]string{"key.yaml": "value"},
	})
	assertStatus(t, resp, 201)
	resp.Body.Close()
}

func TestPodNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods/missing")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestPodDeleteNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/ghost", nil)
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestPodWatch(t *testing.T) {
	ts, st := newTestServer(t)

	// Pre-existing pod: must NOT be replayed as an ADDED event once the watch starts.
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "seed", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/pods?watch=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	watchResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer watchResp.Body.Close()
	assertStatus(t, watchResp, 200)

	type event struct {
		Type   string
		Object map[string]interface{}
	}
	events := make(chan event, 10)
	go func() {
		dec := json.NewDecoder(watchResp.Body)
		for {
			var raw struct {
				Type   string                 `json:"type"`
				Object map[string]interface{} `json:"object"`
			}
			if err := dec.Decode(&raw); err != nil {
				close(events)
				return
			}
			events <- event{Type: raw.Type, Object: raw.Object}
		}
	}()

	// Let serveWatch take its initial snapshot before mutating, so "seed" is
	// guaranteed to be seen as pre-existing rather than racing an ADDED event.
	time.Sleep(150 * time.Millisecond)

	// Small gaps between mutations mirror realistic client cadence (separate
	// kubectl invocations, or a sync-loop tick between creation and a phase
	// change) and give the watch goroutine a chance to observe each
	// intermediate state — the diff-based watch has no event queue, so state
	// changes that all land between two wakeups would otherwise coalesce.
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "watched", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()
	time.Sleep(50 * time.Millisecond)

	st.UpdatePodPhase("default", "watched", corev1.PodRunning, "")
	time.Sleep(50 * time.Millisecond)

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/watched", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	seen := map[string]int{}
	deadline := time.After(4 * time.Second)
	for seen["ADDED"] == 0 || seen["MODIFIED"] == 0 || seen["DELETED"] == 0 {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("watch stream closed early; events so far: %v", seen)
			}
			meta, _ := ev.Object["metadata"].(map[string]interface{})
			name, _ := meta["name"].(string)
			if name == "seed" && ev.Type == "ADDED" {
				t.Fatalf("pre-existing pod %q must not be replayed as ADDED", name)
			}
			if name == "watched" {
				seen[ev.Type]++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for watch events; got %v", seen)
		}
	}
}

// watchTestEvent is one decoded event from a watch stream.
type watchTestEvent struct {
	Type   string
	Object map[string]interface{}
}

// startWatch opens a watch request and returns a channel of its events. The
// stream is closed and the request cancelled when the test finishes.
func startWatch(t *testing.T, url, accept string) <-chan watchTestEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("watch %s: %v", url, err)
	}
	assertStatus(t, resp, http.StatusOK)
	t.Cleanup(func() { resp.Body.Close() })

	events := make(chan watchTestEvent, 16)
	go func() {
		defer close(events)
		dec := json.NewDecoder(resp.Body)
		for {
			var raw struct {
				Type   string                 `json:"type"`
				Object map[string]interface{} `json:"object"`
			}
			if err := dec.Decode(&raw); err != nil {
				return
			}
			events <- watchTestEvent{Type: raw.Type, Object: raw.Object}
		}
	}()
	return events
}

func nextWatchEvent(t *testing.T, events <-chan watchTestEvent) watchTestEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("watch stream closed early")
		}
		return ev
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for a watch event")
	}
	return watchTestEvent{}
}

func tableColumnNames(t *testing.T, object map[string]interface{}) []string {
	t.Helper()
	defs, _ := object["columnDefinitions"].([]interface{})
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		m, _ := def.(map[string]interface{})
		name, _ := m["name"].(string)
		names = append(names, name)
	}
	return names
}

func TestPodWatchTable(t *testing.T) {
	ts, st := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "watched", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	events := startWatch(t, ts.URL+"/api/v1/pods?watch=true", "application/json;as=Table;g=meta.k8s.io;v=v1")
	// Let serveWatch take its initial snapshot so the pod is pre-existing and
	// the first event is the phase change, not an ADDED from creation.
	time.Sleep(150 * time.Millisecond)

	st.UpdatePodPhase("default", "watched", corev1.PodRunning, "")
	time.Sleep(100 * time.Millisecond)
	st.UpdatePodPhase("default", "watched", corev1.PodSucceeded, "")

	first := nextWatchEvent(t, events)
	if first.Type != "MODIFIED" {
		t.Fatalf("first event type = %q, want MODIFIED", first.Type)
	}
	if got := first.Object["kind"]; got != "Table" {
		t.Fatalf("first event kind = %v, want Table", got)
	}
	cols := tableColumnNames(t, first.Object)
	if len(cols) == 0 {
		t.Fatalf("first event has no columnDefinitions: %v", first.Object)
	}

	second := nextWatchEvent(t, events)
	if second.Type != "MODIFIED" {
		t.Fatalf("second event type = %q, want MODIFIED", second.Type)
	}
	if got := second.Object["kind"]; got != "Table" {
		t.Fatalf("second event kind = %v, want Table", got)
	}
	if defs, ok := second.Object["columnDefinitions"]; ok {
		t.Fatalf("second event must omit columnDefinitions, got %v", defs)
	}
	rows, _ := second.Object["rows"].([]interface{})
	if len(rows) != 1 {
		t.Fatalf("second event rows = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]interface{})
	cells, _ := row["cells"].([]interface{})
	if len(cells) != len(cols) {
		t.Fatalf("second event cells = %d, want %d (columns %v)", len(cells), len(cols), cols)
	}
	wantCols := map[string]bool{"Ready": false, "Status": false, "Restarts": false}
	for _, name := range cols {
		if _, ok := wantCols[name]; ok {
			wantCols[name] = true
		}
	}
	for name, found := range wantCols {
		if !found {
			t.Fatalf("table columns %v missing %q", cols, name)
		}
	}
	if got, _ := cells[1].(string); got == "" {
		t.Fatalf("Ready cell is empty: %v", cells)
	}
	if got, _ := cells[2].(string); got == "" {
		t.Fatalf("Status cell is empty: %v", cells)
	}
	if _, ok := cells[3].(string); !ok {
		t.Fatalf("Restarts cell is not a string: %v", cells[3])
	}
	if got := nested(nested(row, "object"), "metadata")["name"]; got != "watched" {
		t.Fatalf("row object name = %v, want watched", got)
	}
}

func TestPodWatchWithoutTableStaysRaw(t *testing.T) {
	ts, st := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "watched", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	events := startWatch(t, ts.URL+"/api/v1/pods?watch=true", "")
	time.Sleep(150 * time.Millisecond)
	st.UpdatePodPhase("default", "watched", corev1.PodRunning, "")

	ev := nextWatchEvent(t, events)
	if ev.Type != "MODIFIED" {
		t.Fatalf("event type = %q, want MODIFIED", ev.Type)
	}
	if got := ev.Object["kind"]; got != "Pod" {
		t.Fatalf("event kind = %v, want Pod", got)
	}
	meta, _ := ev.Object["metadata"].(map[string]interface{})
	if got := meta["name"]; got != "watched" {
		t.Fatalf("event object name = %v, want watched", got)
	}
}

func TestPodWatchTableDeleted(t *testing.T) {
	ts, st := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "gone", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	events := startWatch(t, ts.URL+"/api/v1/pods?watch=true", "application/json;as=Table;g=meta.k8s.io;v=v1")
	time.Sleep(150 * time.Millisecond)
	if err := st.DeletePod("default", "gone"); err != nil {
		t.Fatal(err)
	}

	ev := nextWatchEvent(t, events)
	if ev.Type != "DELETED" {
		t.Fatalf("event type = %q, want DELETED", ev.Type)
	}
	if got := ev.Object["kind"]; got != "Table" {
		t.Fatalf("event kind = %v, want Table", got)
	}
	rows, _ := ev.Object["rows"].([]interface{})
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]interface{})
	if got := nested(nested(row, "object"), "metadata")["name"]; got != "gone" {
		t.Fatalf("deleted row name = %v, want gone", got)
	}
}

// --- Service ---

func svcBody(ns, name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"ports": []interface{}{
				map[string]interface{}{"port": 80, "protocol": "TCP"},
			},
		},
	}
}

func TestServiceCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svcBody("default", "web"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/services")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "ServiceList")

	resp = get(t, ts.URL+"/api/v1/namespaces/default/services/web")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/services/web", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/services/web")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestServiceDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := svcBody("default", "dup")
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

// --- PVC ---

func pvcBody(ns, name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"accessModes": []interface{}{"ReadWriteOnce"},
		},
	}
}

func TestPVCCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims", pvcBody("default", "data"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "PersistentVolumeClaimList")

	resp = get(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims/data")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims/data", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims/data")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func newTestServerWithConfigDir(t *testing.T, st *store.Store, configDir string) *server.Server {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:     st,
		CertPEM:   certPEM,
		KeyPEM:    keyPEM,
		ConfigDir: configDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv
}

func newTestServerWithQuadletDir(t *testing.T, st *store.Store, quadletDir string) *server.Server {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		QuadletDir: quadletDir,
		// secretBaseDir() derives from ConfigDir's parent -- set so tests
		// that resolve Secret-sourced env vars into an EnvironmentFile
		// (TestEnvValueFromResolvedInQuadlet) have somewhere to write it.
		ConfigDir: filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv
}

func TestPVCCreateBindsAndWritesQuadlet(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/persistentvolumeclaims", pvcBody("default", "data"))
	assertStatus(t, resp, 201)
	body := decodeBody(t, resp)

	status := body["status"].(map[string]interface{})
	if status["phase"] != "Bound" {
		t.Fatalf("expected status.phase Bound, got %v", status["phase"])
	}
	spec := body["spec"].(map[string]interface{})
	if spec["storageClassName"] != "standard" {
		t.Fatalf("expected defaulted storageClassName standard, got %v", spec["storageClassName"])
	}
	meta := body["metadata"].(map[string]interface{})
	uid := meta["uid"].(string)
	volumeName := quadlet.PVCVolumeNameWithUID("default", "data", uid)
	if spec["volumeName"] != volumeName {
		t.Fatalf("expected volumeName %s, got %v", volumeName, spec["volumeName"])
	}

	content, err := os.ReadFile(filepath.Join(quadletDir, volumeName+".volume"))
	if err != nil {
		t.Fatalf("expected quadlet volume file: %v", err)
	}
	want := "[Unit]\nStartLimitIntervalSec=0\n\n[Volume]\nVolumeName=" + volumeName + "\n" + quadlet.ManagedByLabel + "\n" +
		"Label=" + quadlet.ClaimNamespaceLabel + "=default\n" +
		"Label=" + quadlet.ClaimNameLabel + "=data\n" +
		"Label=" + quadlet.ClaimUIDLabel + "=" + uid + "\n"
	if string(content) != want {
		t.Fatalf("unexpected volume file content:\n%s\nwant:\n%s", content, want)
	}

	events := st.AllEvents()
	if len(events) != 1 || events[0].Reason != "ProvisioningSucceeded" {
		t.Fatalf("expected 1 ProvisioningSucceeded event, got %+v", events)
	}
}

func TestReconcileQuadletsBindsExistingPVC(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()

	// Simulate a PVC created before binding existed: create through the
	// store, then revert it to the legacy empty-status shape.
	created, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	legacy := created.DeepCopy()
	legacy.Status = corev1.PersistentVolumeClaimStatus{}
	legacy.Spec.StorageClassName = nil
	legacy.Spec.VolumeName = ""
	if _, err := st.UpdatePVC(legacy); err != nil {
		t.Fatalf("UpdatePVC: %v", err)
	}

	// Pre-write the legacy <namespace>-<claim> volume file. An unbound
	// claim adopts it instead of switching to the new <namespace>_<claim>
	// volume, which would silently abandon the existing data.
	volFile := filepath.Join(quadletDir, "default-legacy.volume")
	if err := os.WriteFile(volFile, []byte("[Volume]\nVolumeName=default-legacy\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	srv.ReconcileQuadlets()

	got, err := st.GetPVC("default", "legacy")
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	if got.Status.Phase != corev1.ClaimBound {
		t.Fatalf("expected reconcile to bind legacy PVC, phase=%q", got.Status.Phase)
	}
	if got.Spec.StorageClassName == nil || *got.Spec.StorageClassName != "standard" {
		t.Fatalf("expected defaulted storageClassName, got %v", got.Spec.StorageClassName)
	}
	if got.Spec.VolumeName != "default-legacy" {
		t.Fatalf("expected volumeName default-legacy, got %q", got.Spec.VolumeName)
	}
	content, err := os.ReadFile(volFile)
	if err != nil {
		t.Fatalf("expected reconcile to write volume file: %v", err)
	}
	want := "[Unit]\nStartLimitIntervalSec=0\n\n[Volume]\nVolumeName=default-legacy\n" + quadlet.ManagedByLabel + "\n" +
		"Label=" + quadlet.ClaimNamespaceLabel + "=default\n" +
		"Label=" + quadlet.ClaimNameLabel + "=legacy\n" +
		"Label=" + quadlet.ClaimUIDLabel + "=" + string(got.UID) + "\n"
	if string(content) != want {
		t.Fatalf("expected reconcile to adopt the legacy volume file, got:\n%s\nwant:\n%s", content, want)
	}
}

// TestReconcileKeepsStoredLegacyVolumeName: the startup repair must not
// rewrite a legacy spec.volumeName to the new format, because that would point
// the claim at a new, empty volume.
func TestReconcileKeepsStoredLegacyVolumeName(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	created, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	legacy := created.DeepCopy()
	legacy.Spec.VolumeName = "default-data"
	if _, err := st.UpdatePVC(legacy); err != nil {
		t.Fatalf("UpdatePVC: %v", err)
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	srv.ReconcileQuadlets()

	got, err := st.GetPVC("default", "data")
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	if got.Spec.VolumeName != "default-data" {
		t.Fatalf("reconcile rewrote the legacy volumeName to %q", got.Spec.VolumeName)
	}
	content, err := os.ReadFile(filepath.Join(quadletDir, "default-data.volume"))
	if err != nil {
		t.Fatalf("legacy .volume file missing: %v", err)
	}
	want := "[Unit]\nStartLimitIntervalSec=0\n\n[Volume]\nVolumeName=default-data\n" + quadlet.ManagedByLabel + "\n" +
		"Label=" + quadlet.ClaimNamespaceLabel + "=default\n" +
		"Label=" + quadlet.ClaimNameLabel + "=data\n" +
		"Label=" + quadlet.ClaimUIDLabel + "=" + string(got.UID) + "\n"
	if string(content) != want {
		t.Fatalf("legacy volume file = %q, want %q", content, want)
	}
	if _, err := os.Stat(filepath.Join(quadletDir, "default_data.volume")); !os.IsNotExist(err) {
		t.Fatalf("reconcile wrote a new-format file for a legacy claim, stat err=%v", err)
	}
}

// TestReconcileRendersIdenticalFilesTwice: startup reconciliation must be
// byte-identical across restarts, otherwise every restart rewrites and
// restarts every workload.
func TestReconcileRendersIdenticalFilesTwice(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	if _, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx"}},
			Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
				},
			}},
		},
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if _, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "batch", Image: "busybox"}}},
		}},
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := st.CreateCronJob(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 3 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "nightly", Image: "busybox"}}},
				},
			}},
		},
	}); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	one := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	snapshot := func() map[string]string {
		t.Helper()
		entries, err := os.ReadDir(quadletDir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		files := make(map[string]string, len(entries))
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(quadletDir, entry.Name()))
			if err != nil {
				t.Fatalf("ReadFile %s: %v", entry.Name(), err)
			}
			files[entry.Name()] = string(data)
		}
		return files
	}
	srv.ReconcileQuadlets()
	first := snapshot()
	if len(first) == 0 {
		t.Fatal("reconcile wrote no files")
	}
	srv.ReconcileQuadlets()
	second := snapshot()
	if len(first) != len(second) {
		t.Fatalf("file set changed between reconciles: %d then %d", len(first), len(second))
	}
	for name, content := range first {
		if second[name] != content {
			t.Fatalf("%s changed between two reconciles:\nfirst:\n%s\nsecond:\n%s", name, content, second[name])
		}
	}
}

// TestReconcileSweepsOrphanedSockets pins tic-845d: a stale legacy per-port
// .socket file (which no current q8s writes) left in the quadlet dir is
// swept at startup, even with no Service to trigger the reactive cleanup —
// while unrelated quadlet files are left untouched.
func TestReconcileSweepsOrphanedSockets(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()

	orphan := filepath.Join(quadletDir, "demo-app-13131.socket")
	if err := os.WriteFile(orphan, []byte("[Socket]\nListenStream=13131\n"), 0644); err != nil {
		t.Fatalf("WriteFile socket: %v", err)
	}
	keep := filepath.Join(quadletDir, "default_web-0.container")
	if err := os.WriteFile(keep, []byte("[Container]\n"), 0644); err != nil {
		t.Fatalf("WriteFile container: %v", err)
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	srv.ReconcileQuadlets()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected orphaned .socket to be swept, stat err=%v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated quadlet file should survive the sweep: %v", err)
	}
}

// TestReconcileRerendersExistingPodUnits: after a q8s upgrade changes how a
// unit is rendered, startup rewrites the existing file of a stored workload
// (not only missing ones), so the files stay the current recovery source and
// the running pod can be restarted onto it. A file whose rendering did not
// change is left untouched.
func TestReconcileRerendersExistingPodUnits(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	replicas := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx:1.0"}}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	unit := filepath.Join(quadletDir, "default_web-0.container")
	stale := "[Container]\nImage=nginx:1.0\nHealthCmd=curl -fsS http://127.0.0.1/\n"
	if err := os.WriteFile(unit, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	srv.ReconcileQuadlets()

	got, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) == stale || !strings.Contains(string(got), "ContainerName=default_web-0") {
		t.Fatalf("stale unit was not re-rendered:\n%s", got)
	}

	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(unit, old, old); err != nil {
		t.Fatal(err)
	}
	srv.ReconcileQuadlets()
	fi, err := os.Stat(unit)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(old) {
		t.Fatalf("unchanged unit was rewritten (mtime %v)", fi.ModTime())
	}
}

// TestRestoreEnvFilesRerendersAfterWipe pins tic-1507: the per-pod
// Secret-derived _env/*.env files live on tmpfs and are wiped on a q8s-api
// restart, but the quadlet units' ExecStart --env-file depends on them.
// RestoreEnvFiles must re-render them on startup for stored workloads, even
// though the .container files already exist (so ReconcileQuadlets skips them).
func TestRestoreEnvFilesRerendersAfterWipe(t *testing.T) {
	certPEM, keyPEM := genTestCert(t)
	base := t.TempDir()
	st := store.New()
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(base, "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	if _, err := st.CreateSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "appsecret", Namespace: "default"},
		Data:       map[string][]byte{"API_KEY": []byte("s3cr3t")},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	replicas := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "envapp", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "envapp"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Env: []corev1.EnvVar{{
						Name: "API_KEY",
						ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "appsecret"},
							Key:                  "API_KEY",
						}},
					}},
				}}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	envPath := filepath.Join(base, "secrets", "default", "_env", "envapp-0.env")
	// Simulate the tmpfs wipe: ensure it's absent before restore.
	os.RemoveAll(filepath.Join(base, "secrets", "default", "_env"))

	srv.RestoreEnvFiles()

	got, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("env file not re-rendered on restore: %v", err)
	}
	if want := "API_KEY=s3cr3t\n"; string(got) != want {
		t.Errorf("env file = %q, want %q", got, want)
	}
}

// --- ConfigMap ---

func TestConfigMapCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "cfg", "namespace": "default"},
		"data":       map[string]interface{}{"key": "value"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/configmaps/cfg")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	data, _ := m["data"].(map[string]interface{})
	if data["key"] != "value" {
		t.Fatalf("expected key=value, got %v", data["key"])
	}

	// Update
	body["data"] = map[string]interface{}{"key": "updated"}
	resp = do(t, http.MethodPut, ts.URL+"/api/v1/namespaces/default/configmaps/cfg", body)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	data, _ = m["data"].(map[string]interface{})
	if data["key"] != "updated" {
		t.Fatalf("expected key=updated, got %v", data["key"])
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/configmaps")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "ConfigMapList")

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/configmaps/cfg", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/configmaps/cfg")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestConfigMapUpdateNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "missing", "namespace": "default"},
	}
	resp := do(t, http.MethodPut, ts.URL+"/api/v1/namespaces/default/configmaps/missing", body)
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestConfigMapSizeLimit(t *testing.T) {
	ts, _ := newTestServer(t)
	url := ts.URL + "/api/v1/namespaces/default/configmaps/sized"

	// Exactly 1 MiB in total, split between data and binaryData.
	const half = 512 << 10
	text := strings.Repeat("d", half)
	blob := bytes.Repeat([]byte("b"), half)
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "sized", "namespace": "default"},
		"data":       map[string]string{"text": text},
		"binaryData": map[string][]byte{"blob": blob},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// One byte over the limit on create.
	overBody := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "too-big", "namespace": "default"},
		"data":       map[string]string{"text": strings.Repeat("d", (1<<20)+1)},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/configmaps", overBody)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	// One byte over the limit on PUT.
	body["data"] = map[string]string{"text": text + "d"}
	resp = do(t, http.MethodPut, url, body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	status := decodeBody(t, resp)
	if status["reason"] != "Invalid" {
		t.Fatalf("reason = %v, want Invalid", status["reason"])
	}
	wantMessage := `ConfigMap "sized" is invalid: []: Too long: must have at most 1048576 bytes`
	if status["message"] != wantMessage {
		t.Fatalf("message = %q, want %q", status["message"], wantMessage)
	}

	// One byte over the limit on a merge patch. The stored object is still
	// the accepted 1 MiB version, so adding a one byte key crosses the limit.
	resp = strategicPatch(t, url, map[string]interface{}{"data": map[string]string{"extra": "x"}})
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}

// --- Secret ---

func TestSecretCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "mysecret", "namespace": "default"},
		"stringData": map[string]interface{}{"password": "s3cr3t"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/secrets")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "SecretList")

	resp = get(t, ts.URL+"/api/v1/namespaces/default/secrets/mysecret")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/secrets/mysecret", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/secrets/mysecret")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestSecretDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "s", "namespace": "default"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestSecretSizeLimit(t *testing.T) {
	ts, st := newTestServer(t)
	collection := ts.URL + "/api/v1/namespaces/default/secrets"
	overLimit := strings.Repeat("s", (1<<20)+1)

	// Over the limit on create.
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "too-big", "namespace": "default"},
		"stringData": map[string]string{"big": overLimit},
	}
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	status := decodeBody(t, resp)
	if status["reason"] != "Invalid" {
		t.Fatalf("reason = %v, want Invalid", status["reason"])
	}
	wantMessage := `Secret "too-big" is invalid: data: Too long: must have at most 1048576 bytes`
	if status["message"] != wantMessage {
		t.Fatalf("message = %q, want %q", status["message"], wantMessage)
	}
	if _, err := st.GetSecret("default", "too-big"); err == nil {
		t.Fatal("over-limit Secret was stored")
	}

	// Exactly 1 MiB is accepted.
	body = map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "exact", "namespace": "default"},
		"stringData": map[string]string{"value": strings.Repeat("s", 1<<20)},
	}
	resp = post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Over the limit on a merge patch.
	body = map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "bounded", "namespace": "default"},
		"stringData": map[string]string{"small": "x"},
	}
	resp = post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = strategicPatch(t, ts.URL+"/api/v1/namespaces/default/secrets/bounded", map[string]interface{}{
		"stringData": map[string]string{"big": overLimit},
	})
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	stored, err := st.GetSecret("default", "bounded")
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Data) != 1 || stored.Data["small"] == nil {
		t.Fatalf("rejected patch changed stored data: %v", stored.Data)
	}
	if _, ok := stored.Data["big"]; ok {
		t.Fatalf("rejected patch stored the oversized key: %v", stored.Data)
	}
}

func TestSecretStringDataCountsOnceForSize(t *testing.T) {
	ts, st := newTestServer(t)

	// Each map alone is under the limit, but a key present in both Data and
	// StringData counts once with the StringData value winning. A naive sum
	// would be 1.2 MB and reject the object.
	const valueLen = 600000
	dataValue := bytes.Repeat([]byte("d"), valueLen)
	stringValue := strings.Repeat("s", valueLen)
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "same-key", "namespace": "default"},
		"data":       map[string][]byte{"same": dataValue},
		"stringData": map[string]string{"same": stringValue},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	stored, err := st.GetSecret("default", "same-key")
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Data["same"]; string(got) != stringValue {
		t.Fatalf("stored value length = %d, want the StringData value of length %d", len(got), valueLen)
	}
}

func TestSecretJSONPatch(t *testing.T) {
	ts, st := newTestServer(t)

	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "creds", "namespace": "default"},
		"data":       map[string]interface{}{"user": "YWRtaW4=", "pass": "c2VjcmV0"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	jsonPatch := func(t *testing.T, ops []map[string]interface{}) *http.Response {
		t.Helper()
		b, err := json.Marshal(ops)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/secrets/creds", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json-patch+json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Terraform-style JSON Patch: replace one key, remove another, add a third.
	resp = jsonPatch(t, []map[string]interface{}{
		{"op": "replace", "path": "/data/pass", "value": "bjN3cGFzcw=="},
		{"op": "remove", "path": "/data/user"},
		{"op": "add", "path": "/data/token", "value": "dG9rZW4="},
	})
	assertStatus(t, resp, 200)
	patched := decodeBody(t, resp)
	data := patched["data"].(map[string]interface{})
	if len(data) != 2 || data["pass"] != "bjN3cGFzcw==" || data["token"] != "dG9rZW4=" {
		t.Fatalf("unexpected patched data: %v", data)
	}
	if _, ok := data["user"]; ok {
		t.Fatalf("user key should have been removed: %v", data)
	}

	// A failing patch must not mutate the stored secret (atomicity).
	resp = jsonPatch(t, []map[string]interface{}{
		{"op": "remove", "path": "/data/nonexistent"},
	})
	assertStatus(t, resp, 400)
	resp.Body.Close()

	got, err := st.GetSecret("default", "creds")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != 2 || got.Data["pass"] == nil || got.Data["token"] == nil {
		t.Fatalf("secret mutated by failed patch: %v", got.Data)
	}
}

func TestSecretJSONPatchRemovesStaleFiles(t *testing.T) {
	certPEM, keyPEM := genTestCert(t)
	st := store.New()
	cfgDir := t.TempDir()
	srv, err := server.New(server.Config{
		Store:     st,
		CertPEM:   certPEM,
		KeyPEM:    keyPEM,
		ConfigDir: filepath.Join(cfgDir, "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "creds", "namespace": "default"},
		"data":       map[string]interface{}{"user": "YWRtaW4=", "pass": "c2VjcmV0"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	secretDir := filepath.Join(cfgDir, "secrets", "default", "creds")
	if _, err := os.Stat(filepath.Join(secretDir, "user")); err != nil {
		t.Fatalf("expected user file after create: %v", err)
	}

	b, _ := json.Marshal([]map[string]interface{}{
		{"op": "remove", "path": "/data/user"},
		{"op": "replace", "path": "/data/pass", "value": "bjN3cGFzcw=="},
	})
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/secrets/creds", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, 200)
	resp.Body.Close()

	if _, err := os.Stat(filepath.Join(secretDir, "user")); !os.IsNotExist(err) {
		t.Fatalf("stale user file should have been removed, stat err: %v", err)
	}
	pass, err := os.ReadFile(filepath.Join(secretDir, "pass"))
	if err != nil {
		t.Fatalf("read pass file: %v", err)
	}
	if string(pass) != "n3wpass" {
		t.Fatalf("expected updated pass file, got %q", pass)
	}
}

// --- Job ---

func jobBody(ns, name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "worker", "image": "busybox"},
					},
					"restartPolicy": "Never",
				},
			},
		},
	}
}

func TestEnvValueFromResolvedInQuadlet(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	cmBody := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": "envsrc", "namespace": "default"},
		"data":       map[string]interface{}{"TOKEN": "cm-val"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", cmBody)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	secBody := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "envsec", "namespace": "default"},
		"stringData": map[string]interface{}{"PW": "sec-val"},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/secrets", secBody)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	env := []interface{}{
		map[string]interface{}{"name": "FROM_CM", "valueFrom": map[string]interface{}{"configMapKeyRef": map[string]interface{}{"name": "envsrc", "key": "TOKEN"}}},
		map[string]interface{}{"name": "FROM_SEC", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "envsec", "key": "PW"}}},
	}

	// Pod path
	podB := podBody("default", "envpod", "myimage")
	podB["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", podB)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	podOut := readTestFile(t, filepath.Join(quadletDir, "default_envpod.container"))
	if !strings.Contains(podOut, "Environment=FROM_CM=cm-val") {
		t.Fatalf("expected resolved ConfigMap env value in pod quadlet:\n%s", podOut)
	}
	// Secret-derived values must NOT land inline in the 0644 .container file
	// -- they go to a 0600 EnvironmentFile instead (see writeEnvFile).
	if strings.Contains(podOut, "sec-val") {
		t.Fatalf("secret value leaked into the world-readable quadlet file:\n%s", podOut)
	}
	envFileMatch := regexp.MustCompile(`EnvironmentFile=(\S+)`).FindStringSubmatch(podOut)
	if envFileMatch == nil {
		t.Fatalf("expected EnvironmentFile= line in pod quadlet:\n%s", podOut)
	}
	envFilePath := envFileMatch[1]
	info, err := os.Stat(envFilePath)
	if err != nil {
		t.Fatalf("stat env file %s: %v", envFilePath, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected env file mode 0600, got %o", perm)
	}
	envFileContent := readTestFile(t, envFilePath)
	if !strings.Contains(envFileContent, "FROM_SEC=sec-val") {
		t.Fatalf("expected FROM_SEC in env file:\n%s", envFileContent)
	}

	// The stored pod keeps the ValueFrom references, not the plaintext values.
	got, err := st.GetPod("default", "envpod")
	if err != nil {
		t.Fatal(err)
	}
	storedEnv := got.Spec.Containers[0].Env
	if len(storedEnv) != 2 || storedEnv[0].ValueFrom == nil || storedEnv[1].ValueFrom == nil {
		t.Fatalf("expected unresolved ValueFrom refs in stored pod, got %+v", storedEnv)
	}

	// Job path
	jobB := jobBody("default", "envjob")
	jobB["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobB)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	jobOut := readTestFile(t, filepath.Join(quadletDir, "default_envjob__job.container"))
	if !strings.Contains(jobOut, "Environment=FROM_CM=cm-val") {
		t.Fatalf("expected resolved ConfigMap env value in job quadlet:\n%s", jobOut)
	}
	if strings.Contains(jobOut, "sec-val") {
		t.Fatalf("secret value leaked into the world-readable quadlet file:\n%s", jobOut)
	}
	if !strings.Contains(jobOut, "EnvironmentFile=") {
		t.Fatalf("expected EnvironmentFile= line in job quadlet:\n%s", jobOut)
	}
}

// TestEnvValueFromMissingRefNotSilentlyBlank verifies that a non-optional
// secretKeyRef/configMapKeyRef pointing at something that doesn't exist
// stops quadlet generation instead of rendering as an empty Environment=
// line -- matching real Kubernetes, which never starts such a pod
// (CreateContainerConfigError) rather than running it with a blank value
// (confirmed live 2026-08-29: this exact gap left APP_VIEW_TOKEN empty
// and the app exited 0 looking "successful").
func TestEnvValueFromMissingRefNotSilentlyBlank(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	env := []interface{}{
		map[string]interface{}{"name": "MISSING", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "no-such-secret", "key": "PW"}}},
	}
	podB := podBody("default", "missingrefpod", "myimage")
	podB["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podB)
	// The pod object itself is still allowed to be stored (matches real k8s:
	// the Pod resource creates fine, it just never gets a running container).
	assertStatus(t, resp, 201)
	resp.Body.Close()

	if _, err := os.Stat(filepath.Join(quadletDir, "default_missingrefpod.container")); !os.IsNotExist(err) {
		t.Fatalf("expected no quadlet file to be written for a pod with an unresolvable required secretKeyRef, err=%v", err)
	}

	// Optional refs, by contrast, must not block generation.
	optEnv := []interface{}{
		map[string]interface{}{"name": "MISSING_OPT", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "no-such-secret", "key": "PW", "optional": true}}},
	}
	podB2 := podBody("default", "optionalrefpod", "myimage")
	podB2["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"] = optEnv
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", podB2)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	if _, err := os.Stat(filepath.Join(quadletDir, "default_optionalrefpod.container")); err != nil {
		t.Fatalf("expected quadlet file for a pod with only an optional unresolvable ref, err=%v", err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestJobCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobBody("default", "myjob"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "JobList")

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs/myjob")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/batch/v1/namespaces/default/jobs/myjob", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs/myjob")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestJobDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := jobBody("default", "dup")
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestJobNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs/ghost")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestJobUpdatePutLabels(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobBody("default", "label-job"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	body := jobBody("default", "label-job")
	body["metadata"].(map[string]interface{})["labels"] = map[string]interface{}{"app": "demo-app"}
	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/jobs/label-job", body)
	assertStatus(t, resp, http.StatusOK)
	m := decodeBody(t, resp)
	assertKind(t, m, "Job")
	meta, _ := m["metadata"].(map[string]interface{})
	labels, _ := meta["labels"].(map[string]interface{})
	if labels["app"] != "demo-app" {
		t.Fatalf("expected label app=demo-app in PUT response, got %v", labels)
	}

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs/label-job")
	assertStatus(t, resp, http.StatusOK)
	m = decodeBody(t, resp)
	meta, _ = m["metadata"].(map[string]interface{})
	labels, _ = meta["labels"].(map[string]interface{})
	if labels["app"] != "demo-app" {
		t.Fatalf("expected persisted label app=demo-app, got %v", labels)
	}
}

func TestJobUpdatePutTemplateImmutable(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobBody("default", "immutable-job"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	body := jobBody("default", "immutable-job")
	jobContainer(body)["image"] = "busybox:1.36"
	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/jobs/immutable-job", body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	m := decodeBody(t, resp)
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "job spec.template: field is immutable") {
		t.Fatalf("expected immutable template message, got %q", msg)
	}

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs/immutable-job")
	assertStatus(t, resp, http.StatusOK)
	m = decodeBody(t, resp)
	if img := jobContainer(m)["image"]; img != "busybox" {
		t.Fatalf("rejected PUT changed the stored image to %v", img)
	}
}

// --- CronJob ---

func cronJobBody(ns, name, schedule string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "batch/v1",
		"kind":       "CronJob",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"schedule": schedule,
			"jobTemplate": map[string]interface{}{
				"spec": map[string]interface{}{
					"template": map[string]interface{}{
						"spec": map[string]interface{}{
							"containers": []interface{}{
								map[string]interface{}{"name": "task", "image": "alpine"},
							},
						},
					},
				},
			},
		},
	}
}

func TestCronJobCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cronJobBody("default", "mycron", "0 * * * *"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "CronJobList")

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/mycron")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/mycron", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/mycron")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestCronJobDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := cronJobBody("default", "dup", "*/5 * * * *")
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestCronJobUpdatePut(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := cronJobBody("default", "upd-cron", "0 * * * *")
	cronJobContainer(body)["env"] = []interface{}{
		map[string]interface{}{"name": "MODE", "value": "old"},
	}
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	containerPath := filepath.Join(quadletDir, "default_upd-cron__cron.container")
	timerPath := filepath.Join(quadletDir, "default_upd-cron__cron.timer")
	if got := readTestFile(t, containerPath); !strings.Contains(got, "Environment=MODE=old") {
		t.Fatalf("created container unit missing old env:\n%s", got)
	}
	oldTimer := readTestFile(t, timerPath)

	body = cronJobBody("default", "upd-cron", "*/5 * * * *")
	cronJobContainer(body)["env"] = []interface{}{
		map[string]interface{}{"name": "MODE", "value": "new"},
	}
	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/upd-cron", body)
	assertStatus(t, resp, http.StatusOK)
	m := decodeBody(t, resp)
	assertKind(t, m, "CronJob")

	resp = get(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/upd-cron")
	assertStatus(t, resp, http.StatusOK)
	m = decodeBody(t, resp)
	spec, _ := m["spec"].(map[string]interface{})
	if spec["schedule"] != "*/5 * * * *" {
		t.Fatalf("expected persisted schedule=*/5 * * * *, got %v", spec["schedule"])
	}
	jt, _ := spec["jobTemplate"].(map[string]interface{})
	jts, _ := jt["spec"].(map[string]interface{})
	tmpl, _ := jts["template"].(map[string]interface{})
	podSpec, _ := tmpl["spec"].(map[string]interface{})
	containers, _ := podSpec["containers"].([]interface{})
	c, _ := containers[0].(map[string]interface{})
	env, _ := c["env"].([]interface{})
	first, _ := env[0].(map[string]interface{})
	if first["value"] != "new" {
		t.Fatalf("expected persisted env MODE=new, got %v", first["value"])
	}

	if got := readTestFile(t, containerPath); !strings.Contains(got, "Environment=MODE=new") {
		t.Fatalf("updated container unit missing new env:\n%s", got)
	}
	newTimer := readTestFile(t, timerPath)
	if !strings.Contains(newTimer, "OnCalendar=*-*-* *:0/5:00") {
		t.Fatalf("updated timer unit missing new schedule:\n%s", newTimer)
	}
	if newTimer == oldTimer {
		t.Fatal("timer unit did not change after a schedule update")
	}
}

func TestCronJobUpdatePutPreservesServerFields(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cronJobBody("default", "preserved-cron", "0 * * * *"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	before, err := st.GetCronJob("default", "preserved-cron")
	if err != nil {
		t.Fatalf("get created cronjob: %v", err)
	}
	uid := before.UID
	created := before.CreationTimestamp
	scheduled := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	before.Status.LastScheduleTime = &scheduled
	if _, err := st.UpdateCronJob(before); err != nil {
		t.Fatalf("set stored status: %v", err)
	}

	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/preserved-cron", cronJobBody("default", "preserved-cron", "*/10 * * * *"))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	after, err := st.GetCronJob("default", "preserved-cron")
	if err != nil {
		t.Fatalf("get updated cronjob: %v", err)
	}
	if after.UID != uid {
		t.Errorf("uid changed from %q to %q", uid, after.UID)
	}
	if !after.CreationTimestamp.Equal(&created) {
		t.Errorf("creationTimestamp changed from %v to %v", created, after.CreationTimestamp)
	}
	if after.Status.LastScheduleTime == nil || !after.Status.LastScheduleTime.Equal(&scheduled) {
		t.Errorf("status was not preserved through PUT: %+v", after.Status)
	}
}

func TestCronJobUpdatePutNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/missing", cronJobBody("default", "missing", "0 * * * *"))
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestCronJobUpdatePutNameMismatch(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cronJobBody("default", "origin-cron", "0 * * * *"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/origin-cron", cronJobBody("default", "other-cron", "0 * * * *"))
	assertStatus(t, resp, http.StatusBadRequest)
	m := decodeBody(t, resp)
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "the name of the object (other-cron) does not match the name on the URL (origin-cron)") {
		t.Fatalf("expected name mismatch message, got %q", msg)
	}
}

func TestCronJobUpdatePutValidation(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cronJobBody("default", "invalid-cron", "0 * * * *"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	sidecar := cronJobBody("default", "invalid-cron", "0 * * * *")
	jt := sidecar["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})
	tmpl := jt["spec"].(map[string]interface{})["template"].(map[string]interface{})
	appendContainer(tmpl["spec"].(map[string]interface{}), "sidecar")

	patchSidecar, err := json.Marshal(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/invalid-cron", bytes.NewReader(patchSidecar))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH cronjob: %v", err)
	}
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/invalid-cron", sidecar)
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	probe := cronJobBody("default", "invalid-cron", "0 * * * *")
	cronJobContainer(probe)["livenessProbe"] = map[string]interface{}{
		"grpc": map[string]interface{}{"port": 50051},
	}
	patchProbe, err := json.Marshal(probe)
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPatch, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/invalid-cron", bytes.NewReader(patchProbe))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH cronjob: %v", err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	resp = do(t, http.MethodPut, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/invalid-cron", probe)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}

// TestCronJobTimeZoneValidation422 checks spec.timeZone on create, update,
// patch and server-side apply. Every path must reject an invalid zone with
// 422 before the object is stored.
func TestCronJobTimeZoneValidation422(t *testing.T) {
	ts, st := newTestServer(t)
	collection := ts.URL + "/apis/batch/v1/namespaces/default/cronjobs"
	objectURL := collection + "/zoned"

	withZone := func(name, zone string) map[string]interface{} {
		body := cronJobBody("default", name, "34 0 * * *")
		body["spec"].(map[string]interface{})["timeZone"] = zone
		return body
	}

	resp := post(t, collection, withZone("zoned", "Europe/Belgrade"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	for _, zone := range []string{"Mars/Phobos", "Local", "Europe/Belgrade\nX", "../etc"} {
		t.Run(zone, func(t *testing.T) {
			// Create under a name that is never stored, so this is a
			// validation failure and not an AlreadyExists conflict.
			resp := post(t, collection, withZone("invalid-zoned", zone))
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
			if _, err := st.GetCronJob("default", "invalid-zoned"); err == nil {
				t.Fatal("invalid timeZone was stored on create")
			}

			resp = do(t, http.MethodPut, objectURL, withZone("zoned", zone))
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()

			resp = strategicPatch(t, objectURL, map[string]interface{}{
				"spec": map[string]interface{}{"timeZone": zone},
			})
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()

			applied, err := json.Marshal(withZone("zoned", zone))
			if err != nil {
				t.Fatal(err)
			}
			resp = applyPatch(t, objectURL, string(applied))
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()

			cj, err := st.GetCronJob("default", "zoned")
			if err != nil {
				t.Fatalf("get stored CronJob: %v", err)
			}
			if cj.Spec.TimeZone == nil || *cj.Spec.TimeZone != "Europe/Belgrade" {
				t.Fatalf("stored timeZone changed after rejected writes: %v", cj.Spec.TimeZone)
			}
		})
	}
}

// TestCronJobTimeZoneRendersTimer checks that a valid zone is stored and
// reaches every generated OnCalendar= line.
func TestCronJobTimeZoneRendersTimer(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := cronJobBody("default", "zoned", "34 0 * * *")
	body["spec"].(map[string]interface{})["timeZone"] = "Europe/Belgrade"
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cj, err := st.GetCronJob("default", "zoned")
	if err != nil {
		t.Fatalf("created CronJob not persisted: %v", err)
	}
	if cj.Spec.TimeZone == nil || *cj.Spec.TimeZone != "Europe/Belgrade" {
		t.Fatalf("stored timeZone = %v, want Europe/Belgrade", cj.Spec.TimeZone)
	}

	timer := readTestFile(t, filepath.Join(quadletDir, "default_zoned__cron.timer"))
	if !strings.Contains(timer, "OnCalendar=*-*-* 0:34:00 Europe/Belgrade\n") {
		t.Fatalf("timer missing zoned OnCalendar line:\n%s", timer)
	}
}

// --- Ingress ---

func ingressBody(ns, name, host, svcName string, svcPort int) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"rules": []interface{}{
				map[string]interface{}{
					"host": host,
					"http": map[string]interface{}{
						"paths": []interface{}{
							map[string]interface{}{
								"path":     "/",
								"pathType": "Prefix",
								"backend": map[string]interface{}{
									"service": map[string]interface{}{
										"name": svcName,
										"port": map[string]interface{}{"number": svcPort},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func TestIngressCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", ingressBody("default", "myingress", "example.com", "myservice", 80))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "IngressList")

	resp = get(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/myingress")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/myingress", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/myingress")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestIngressUpdate(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", ingressBody("default", "upd", "old.example.com", "myservice", 80))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = do(t, http.MethodPut, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/upd", ingressBody("default", "upd", "new.example.com", "myservice", 80))
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	spec, _ := m["spec"].(map[string]interface{})
	rules, _ := spec["rules"].([]interface{})
	rule, _ := rules[0].(map[string]interface{})
	if rule["host"] != "new.example.com" {
		t.Fatalf("expected host=new.example.com, got %v", rule["host"])
	}

	resp = get(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/upd")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	spec, _ = m["spec"].(map[string]interface{})
	rules, _ = spec["rules"].([]interface{})
	rule, _ = rules[0].(map[string]interface{})
	if rule["host"] != "new.example.com" {
		t.Fatalf("expected persisted host=new.example.com, got %v", rule["host"])
	}
}

func TestIngressUpdateNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPut, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/missing", ingressBody("default", "missing", "example.com", "myservice", 80))
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestIngressDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "dup", "example.com", "myservice", 80)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestIngressRejectsInvalidHost(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "badhost", "not a host!", "myservice", 80)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 400)
	resp.Body.Close()
}

func TestIngressAcceptsWildcardHost(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "wildcard", "*.example.com", "myservice", 80)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()
}

func TestIngressRejectsPathTraversal(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "badpath", "example.com", "myservice", 80)
	spec := body["spec"].(map[string]interface{})
	rules := spec["rules"].([]interface{})
	rule := rules[0].(map[string]interface{})
	httpVal := rule["http"].(map[string]interface{})
	paths := httpVal["paths"].([]interface{})
	p := paths[0].(map[string]interface{})
	p["path"] = "/../../etc"

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 400)
	resp.Body.Close()
}

func TestIngressRejectsNewlineInHost(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "badnewline", "example.com\n\n[extra]\nrouter=evil", "myservice", 80)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 400)
	resp.Body.Close()
}

func TestIngressRejectsInvalidPort(t *testing.T) {
	ts, _ := newTestServer(t)
	body := ingressBody("default", "badport", "example.com", "myservice", 70000)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, 400)
	resp.Body.Close()
}

// --- Deployment ---

func deployBody(ns, name, image string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"app": name},
			},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": name, "image": image},
					},
				},
			},
		},
	}
}

func TestDeploymentCRUD(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "myapp", "nginx:latest"))
	assertStatus(t, resp, 201)
	assertKind(t, decodeBody(t, resp), "Deployment")

	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "DeploymentList")

	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/myapp")
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/apps/v1/namespaces/default/deployments/myapp", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/myapp")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func deploymentImage(t *testing.T, m map[string]interface{}) string {
	t.Helper()
	spec, _ := m["spec"].(map[string]interface{})
	tmpl, _ := spec["template"].(map[string]interface{})
	podSpec, _ := tmpl["spec"].(map[string]interface{})
	containers, _ := podSpec["containers"].([]interface{})
	c, _ := containers[0].(map[string]interface{})
	image, _ := c["image"].(string)
	return image
}

func TestDeploymentUpdatePut(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "upd", "nginx:1.0"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	// Full-resource replace via PUT (client-go Update()).
	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/upd", deployBody("default", "upd", "nginx:2.0"))
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	assertKind(t, m, "Deployment")
	if img := deploymentImage(t, m); img != "nginx:2.0" {
		t.Fatalf("expected image=nginx:2.0, got %v", img)
	}

	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/upd")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	if img := deploymentImage(t, m); img != "nginx:2.0" {
		t.Fatalf("expected persisted image=nginx:2.0, got %v", img)
	}
}

// TestDeploymentUpdateSyncsInstancePodMetadata pins tic-d0fc: a template
// annotation and label change on PUT must reach the already stored replica
// pod without replacing its UID.
func TestDeploymentUpdateSyncsInstancePodMetadata(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "synced", "nginx:latest"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	podURL := ts.URL + "/api/v1/namespaces/default/pods/synced-0"
	resp = get(t, podURL)
	assertStatus(t, resp, http.StatusOK)
	var before corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	resp.Body.Close()

	body := deployBody("default", "synced", "nginx:latest")
	tmpl := body["spec"].(map[string]interface{})["template"].(map[string]interface{})
	meta := tmpl["metadata"].(map[string]interface{})
	meta["annotations"] = map[string]interface{}{"q8s.io/attach-all-networks": "true"}
	meta["labels"] = map[string]interface{}{"app": "synced", "tier": "edge"}
	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/synced", body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, podURL)
	assertStatus(t, resp, http.StatusOK)
	var after corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&after); err != nil {
		t.Fatalf("decode updated pod: %v", err)
	}
	resp.Body.Close()

	if after.UID != before.UID {
		t.Errorf("pod UID changed from %q to %q", before.UID, after.UID)
	}
	if got := after.Annotations["q8s.io/attach-all-networks"]; got != "true" {
		t.Errorf("pod annotation = %q, want true", got)
	}
	if got := after.Labels["tier"]; got != "edge" {
		t.Errorf("pod label tier = %q, want edge", got)
	}
	if got := after.Labels["app"]; got != "synced" {
		t.Errorf("pod label app = %q, want synced", got)
	}
}

// TestDeploymentUpdateSyncsInstancePodHostNetwork pins the spec half of
// tic-d0fc: turning hostNetwork off in the template must reach the stored
// replica pod.
func TestDeploymentUpdateSyncsInstancePodHostNetwork(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := deployBody("default", "hostmode", "nginx:latest")
	body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostNetwork"] = true
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	podURL := ts.URL + "/api/v1/namespaces/default/pods/hostmode-0"
	resp = get(t, podURL)
	assertStatus(t, resp, http.StatusOK)
	var before corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	resp.Body.Close()
	if !before.Spec.HostNetwork {
		t.Fatal("stored pod should start with hostNetwork true")
	}

	body = deployBody("default", "hostmode", "nginx:latest")
	body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostNetwork"] = false
	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/hostmode", body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, podURL)
	assertStatus(t, resp, http.StatusOK)
	var after corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&after); err != nil {
		t.Fatalf("decode updated pod: %v", err)
	}
	resp.Body.Close()
	if after.Spec.HostNetwork {
		t.Error("stored pod spec still has hostNetwork true after template update")
	}
}

func TestDeploymentUpdatePutNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/missing", deployBody("default", "missing", "nginx"))
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestDeploymentDuplicate(t *testing.T) {
	ts, _ := newTestServer(t)
	body := deployBody("default", "dup", "nginx")
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

func TestDeploymentNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/ghost")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

func TestDeploymentReplicas(t *testing.T) {
	ts, _ := newTestServer(t)

	// Create with 3 replicas
	body := deployBody("default", "scaled", "nginx:latest")
	body["spec"].(map[string]interface{})["replicas"] = 3
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, 201)
	m := decodeBody(t, resp)
	spec := m["spec"].(map[string]interface{})
	if spec["replicas"] != float64(3) {
		t.Fatalf("expected replicas=3, got %v", spec["replicas"])
	}
	resp.Body.Close()

	// Scale down via /scale subresource
	scaleBody := map[string]interface{}{
		"apiVersion": "autoscaling/v1",
		"kind":       "Scale",
		"spec":       map[string]interface{}{"replicas": 1},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled/scale", scaleBody)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	scaleSpec := m["spec"].(map[string]interface{})
	if scaleSpec["replicas"] != float64(1) {
		t.Fatalf("expected replicas=1 after scale down, got %v", scaleSpec["replicas"])
	}

	// GET /scale
	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled/scale")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	if m["kind"] != "Scale" {
		t.Fatalf("expected kind=Scale, got %v", m["kind"])
	}

	// PATCH replicas on deployment directly
	patchBody := map[string]interface{}{
		"spec": map[string]interface{}{"replicas": 2},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled", patchBody)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	spec = m["spec"].(map[string]interface{})
	if spec["replicas"] != float64(2) {
		t.Fatalf("expected replicas=2 after patch, got %v", spec["replicas"])
	}

	// Explicit 0 is a real desired state (scale to zero) and must survive,
	// not be floored to the 1-replica default.
	patchBody = map[string]interface{}{
		"spec": map[string]interface{}{"replicas": 0},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled", patchBody)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	spec = m["spec"].(map[string]interface{})
	if spec["replicas"] != float64(0) {
		t.Fatalf("expected replicas=0 after patch, got %v", spec["replicas"])
	}

	// Scale back up from zero via the /scale subresource.
	scaleBody = map[string]interface{}{
		"apiVersion": "autoscaling/v1",
		"kind":       "Scale",
		"spec":       map[string]interface{}{"replicas": 2},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/scaled/scale", scaleBody)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	scaleSpec = m["spec"].(map[string]interface{})
	if scaleSpec["replicas"] != float64(2) {
		t.Fatalf("expected replicas=2 after scale-up from zero, got %v", scaleSpec["replicas"])
	}
}

// TestDeploymentStatusForRollout pins tic-773b: a Deployment GET must carry
// metadata.generation and status.observedGeneration (>= generation) plus ready
// counts derived from live pods, or `kubectl rollout status` hangs forever on
// "Waiting for deployment spec update to be observed". Also: a spec-changing
// patch must bump generation; a non-spec change must not.
func TestDeploymentStatusForRollout(t *testing.T) {
	ts, st := newTestServer(t)

	body := deployBody("default", "roll", "nginx:latest")
	body["spec"].(map[string]interface{})["replicas"] = 2
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, 201)
	m := decodeBody(t, resp)
	resp.Body.Close()
	meta := m["metadata"].(map[string]interface{})
	if meta["generation"] != float64(1) {
		t.Fatalf("expected generation=1 on create, got %v", meta["generation"])
	}

	// Two matching pods, both Running, as reconcilePodmanPods would import.
	dep, err := st.GetDeployment("default", "roll")
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}
	for i := 0; i < 2; i++ {
		name := fmt.Sprintf("roll-%d", i)
		if _, err := st.CreatePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					Kind: "Deployment", Name: dep.Name, UID: dep.UID,
				}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx"}}},
		}); err != nil {
			t.Fatalf("CreatePod %s: %v", name, err)
		}
		st.UpdatePodPhase("default", name, corev1.PodRunning, "")
	}

	// GET must show observedGeneration == generation and ready == desired,
	// which is exactly what lets rollout status terminate.
	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/roll")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	resp.Body.Close()
	status := m["status"].(map[string]interface{})
	gen := m["metadata"].(map[string]interface{})["generation"]
	if status["observedGeneration"] != gen {
		t.Fatalf("observedGeneration %v != generation %v — rollout status would hang", status["observedGeneration"], gen)
	}
	if status["readyReplicas"] != float64(2) {
		t.Fatalf("expected readyReplicas=2 from Running pods, got %v", status["readyReplicas"])
	}

	// A spec-changing patch (rollout restart-style annotation on the template)
	// must bump generation.
	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"annotations": map[string]interface{}{"kubectl.kubernetes.io/restartedAt": "2026-09-20T00:00:00Z"},
				},
			},
		},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/roll", patch)
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	resp.Body.Close()
	if g := m["metadata"].(map[string]interface{})["generation"]; g != float64(2) {
		t.Fatalf("expected generation bumped to 2 after spec-changing patch, got %v", g)
	}

	// And the subsequent GET re-observes the new generation (no permanent lag).
	resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/roll")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	resp.Body.Close()
	status = m["status"].(map[string]interface{})
	if status["observedGeneration"] != float64(2) {
		t.Fatalf("observedGeneration did not catch up to gen 2: %v", status["observedGeneration"])
	}
}

// TestDeploymentTemplateAnnotationRollsQuadlet pins that a template-only
// annotation change (kubectl rollout restart) actually changes the rendered
// container unit: without Annotation= lines the file was byte-identical and
// nothing restarted.
func TestDeploymentTemplateAnnotationRollsQuadlet(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "rollpatch", "nginx:latest"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	containerFile := filepath.Join(quadletDir, "default_rollpatch-0.container")
	before, err := os.ReadFile(containerFile)
	if err != nil {
		t.Fatalf("read generated container unit: %v", err)
	}
	if strings.Contains(string(before), "Annotation=") {
		t.Fatalf("deployment without template annotations should have no Annotation= line:\n%s", before)
	}

	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"annotations": map[string]interface{}{"kubectl.kubernetes.io/restartedAt": "2026-09-20T00:00:00Z"},
				},
			},
		},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/rollpatch", patch)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	after, err := os.ReadFile(containerFile)
	if err != nil {
		t.Fatalf("read regenerated container unit: %v", err)
	}
	if string(after) == string(before) {
		t.Fatalf("template annotation change left the container unit byte-identical:\n%s", after)
	}
	want := "Annotation=kubectl.kubernetes.io/restartedAt=2026-09-20T00:00:00Z"
	if !strings.Contains(string(after), want) {
		t.Fatalf("regenerated container unit is missing %q:\n%s", want, after)
	}
}

func TestAppsDiscovery(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := get(t, ts.URL+"/apis/apps")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIGroup")

	resp = get(t, ts.URL+"/apis/apps/v1")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "APIResourceList")
}

func TestClusterDeploymentList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "d1", "nginx"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/apps/v1/deployments")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "DeploymentList")
}

// --- Cluster-scoped lists ---

func TestClusterPodList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "a", "img"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/pods")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "PodList")
}

func TestPodListLabelSelector(t *testing.T) {
	ts, _ := newTestServer(t)

	mkPod := func(name string, labels map[string]string) {
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]interface{}{"name": name, "labels": labels},
			"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{"name": name, "image": "img"}},
			},
		})
		assertStatus(t, resp, 201)
		resp.Body.Close()
	}
	mkPod("web-1", map[string]string{"app": "web", "tier": "frontend"})
	mkPod("web-2", map[string]string{"app": "web", "tier": "frontend"})
	mkPod("db-1", map[string]string{"app": "db", "tier": "backend"})

	names := func(resp *http.Response) []string {
		m := decodeBody(t, resp)
		items, _ := m["items"].([]interface{})
		var got []string
		for _, it := range items {
			obj, _ := it.(map[string]interface{})
			meta, _ := obj["metadata"].(map[string]interface{})
			got = append(got, meta["name"].(string))
		}
		return got
	}

	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods?labelSelector=app%3Dweb")
	assertStatus(t, resp, 200)
	got := names(resp)
	if len(got) != 2 {
		t.Fatalf("expected 2 pods matching app=web, got %v", got)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods?labelSelector=app%3Ddb")
	assertStatus(t, resp, 200)
	got = names(resp)
	if len(got) != 1 || got[0] != "db-1" {
		t.Fatalf("expected only db-1 matching app=db, got %v", got)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods?labelSelector=app!%3Dweb")
	assertStatus(t, resp, 200)
	got = names(resp)
	if len(got) != 1 || got[0] != "db-1" {
		t.Fatalf("expected only db-1 matching app!=web, got %v", got)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods?labelSelector=nonexistent%3Dvalue")
	assertStatus(t, resp, 200)
	if got := names(resp); len(got) != 0 {
		t.Fatalf("expected no matches for nonexistent label, got %v", got)
	}
}

func TestClusterServiceList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/services")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "ServiceList")
}

func TestClusterPVCList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/persistentvolumeclaims")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "PersistentVolumeClaimList")
}

func TestClusterConfigMapList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/configmaps")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "ConfigMapList")
}

func TestClusterSecretList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/secrets")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "SecretList")
}

func TestClusterJobList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobBody("default", "j1"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	resp = get(t, ts.URL+"/apis/batch/v1/jobs")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "JobList")
}

func TestClusterCronJobList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/batch/v1/cronjobs")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "CronJobList")
}

// --- Stub resources (statefulsets/replicasets) ---

func TestAppsStubResources(t *testing.T) {
	ts, _ := newTestServer(t)
	cases := []struct {
		resource string
		kind     string
	}{
		{"statefulsets", "StatefulSetList"},
		{"replicasets", "ReplicaSetList"},
	}
	for _, c := range cases {
		resp := get(t, ts.URL+"/apis/apps/v1/"+c.resource)
		assertStatus(t, resp, 200)
		m := decodeBody(t, resp)
		assertKind(t, m, c.kind)
		if items, _ := m["items"].([]interface{}); len(items) != 0 {
			t.Fatalf("%s: expected 0 items, got %d", c.resource, len(items))
		}

		resp = get(t, ts.URL+"/apis/apps/v1/namespaces/default/"+c.resource)
		assertStatus(t, resp, 200)
		assertKind(t, decodeBody(t, resp), c.kind)

		resp = do(t, http.MethodPost, ts.URL+"/apis/apps/v1/namespaces/default/"+c.resource, map[string]string{})
		assertStatus(t, resp, 405)
		resp.Body.Close()
	}
}

// --- Events ---

func TestClusterEventList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/events")
	assertStatus(t, resp, 200)
	assertKind(t, decodeBody(t, resp), "EventList")
}

func TestEventGeneration(t *testing.T) {
	ts, st := newTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "evented", "nginx:latest"))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	st.UpdatePodPhase("default", "evented", corev1.PodRunning, "")

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/evented", nil)
	assertStatus(t, resp, 200)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/events")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	assertKind(t, m, "EventList")
	items, _ := m["items"].([]interface{})
	if len(items) != 3 {
		t.Fatalf("expected 3 events (Created/Started/Deleted), got %d: %v", len(items), items)
	}
	wantReasons := []string{"Created", "Started", "Deleted"}
	for i, want := range wantReasons {
		ev, _ := items[i].(map[string]interface{})
		if ev["reason"] != want {
			t.Fatalf("event %d: expected reason %q, got %v", i, want, ev["reason"])
		}
		obj, _ := ev["involvedObject"].(map[string]interface{})
		if obj["name"] != "evented" || obj["kind"] != "Pod" {
			t.Fatalf("event %d: unexpected involvedObject: %v", i, obj)
		}
	}

	// A different pod's events must not leak into a namespace that never had one.
	resp = get(t, ts.URL+"/api/v1/namespaces/other/events")
	assertStatus(t, resp, 200)
	m = decodeBody(t, resp)
	if items, _ := m["items"].([]interface{}); len(items) != 0 {
		t.Fatalf("expected 0 events in unrelated namespace, got %d", len(items))
	}

	// PATCH/DELETE aren't valid for a synthetic resource.
	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/events", nil)
	assertStatus(t, resp, 405)
	resp.Body.Close()
}

// --- Method not allowed ---

func TestPodMethodNotAllowed(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPut, ts.URL+"/api/v1/namespaces/default/pods", nil)
	assertStatus(t, resp, 405)
	resp.Body.Close()
}

func TestClusterListMethodNotAllowed(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+"/api/v1/pods", nil)
	assertStatus(t, resp, 405)
	resp.Body.Close()
}

func TestBatchClusterListMethodNotAllowed(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodDelete, ts.URL+"/apis/batch/v1/jobs", nil)
	assertStatus(t, resp, 405)
	resp.Body.Close()
}

// --- Unknown resource ---

func TestUnknownResource(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/api/v1/namespaces/default/widgets")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

// --- StorageClasses ---

func TestStorageClassList(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/storage.k8s.io/v1/storageclasses")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	assertKind(t, m, "StorageClassList")

	items := m["items"].([]interface{})
	if len(items) != 3 {
		t.Fatalf("expected 3 storage classes, got %d", len(items))
	}

	names := make(map[string]bool)
	for _, item := range items {
		sc := item.(map[string]interface{})
		meta := sc["metadata"].(map[string]interface{})
		names[meta["name"].(string)] = true
	}
	for _, want := range []string{"standard", "standard-shared", "hostpath"} {
		if !names[want] {
			t.Errorf("missing storage class %q", want)
		}
	}
}

func TestStorageClassGet(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/storage.k8s.io/v1/storageclasses/standard")
	assertStatus(t, resp, 200)
	m := decodeBody(t, resp)
	if m["kind"] != "StorageClass" {
		t.Fatalf("expected kind=StorageClass, got %v", m["kind"])
	}
	meta := m["metadata"].(map[string]interface{})
	if meta["name"] != "standard" {
		t.Fatalf("expected name=standard, got %v", meta["name"])
	}
}

func TestStorageClassGetNotFound(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/storage.k8s.io/v1/storageclasses/nonexistent")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

// TestIngressRejectsBacktickAndQuoteInPath pins the charset fix: the path is
// spliced into a Traefik PathPrefix(`...`) rule and a YAML double-quoted
// scalar, so a backtick or quote breaks out of its enclosing context and
// injects rule/config syntax.
func TestIngressRejectsBacktickAndQuoteInPath(t *testing.T) {
	for _, bad := range []string{"/x` || Host(`evil.example`)", `/x" && anything`} {
		ts, _ := newTestServer(t)
		body := ingressBody("default", "badpath", "example.com", "myservice", 80)
		spec := body["spec"].(map[string]interface{})
		rule := spec["rules"].([]interface{})[0].(map[string]interface{})
		p := rule["http"].(map[string]interface{})["paths"].([]interface{})[0].(map[string]interface{})
		p["path"] = bad

		resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
		assertStatus(t, resp, 400)
		resp.Body.Close()
		ts.Close()
	}
}

// TestIngressNilBackendSkippedInTraefikConfig pins the nil-backend guard: an
// Ingress path without a Service backend used to panic inside
// generateTraefikConfig after the object was stored, leaving the client with
// a dropped connection and a half-created Ingress.
func TestIngressNilBackendSkippedInTraefikConfig(t *testing.T) {
	traefikDir := t.TempDir()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      store.New(),
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		TraefikDir: traefikDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// One rule with a valid path and one with no backend at all.
	body := map[string]interface{}{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata":   map[string]interface{}{"name": "mixed", "namespace": "default"},
		"spec": map[string]interface{}{
			"rules": []interface{}{
				map[string]interface{}{
					"host": "example.com",
					"http": map[string]interface{}{
						"paths": []interface{}{
							map[string]interface{}{
								"path":     "/valid",
								"pathType": "Prefix",
								"backend":  map[string]interface{}{},
							},
							map[string]interface{}{
								"path":     "/real",
								"pathType": "Prefix",
								"backend": map[string]interface{}{
									"service": map[string]interface{}{
										"name": "svc",
										"port": map[string]interface{}{"number": 80},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg, err := os.ReadFile(filepath.Join(traefikDir, "default_mixed.yaml"))
	if err != nil {
		t.Fatalf("traefik config not written: %v", err)
	}
	if strings.Contains(string(cfg), "/valid") {
		t.Errorf("nil-backend path leaked into traefik config:\n%s", cfg)
	}
	if !strings.Contains(string(cfg), "/real") {
		t.Errorf("valid path missing from traefik config:\n%s", cfg)
	}
}

// TestIngressRouterAnnotationCertResolver pins the fix for a router-level tls
// block replacing the entrypoint's http.tls defaults: the annotation's
// certResolver must be repeated on the router, with or without spec.tls.
func TestIngressRouterAnnotationCertResolver(t *testing.T) {
	for _, tc := range []struct {
		name    string
		specTLS bool
	}{
		{"with-spec-tls", true},
		{"without-spec-tls", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, traefikDir := ingressTestServer(t)
			body := ingressBody("default", tc.name, "example.com", "myservice", 80)
			body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
				"traefik.ingress.kubernetes.io/router.tls.certresolver": "le",
			}
			if tc.specTLS {
				body["spec"].(map[string]interface{})["tls"] = []interface{}{
					map[string]interface{}{"hosts": []interface{}{"example.com"}},
				}
			}

			resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
			assertStatus(t, resp, http.StatusCreated)
			resp.Body.Close()

			cfg := readTraefikConfig(t, traefikDir, "default", tc.name)
			if !strings.Contains(cfg, "      tls:\n        certResolver: \"le\"\n") {
				t.Errorf("router is missing certResolver:\n%s", cfg)
			}
			if strings.Contains(cfg, "tls: {}") {
				t.Errorf("router still has an empty tls block next to certResolver:\n%s", cfg)
			}
		})
	}
}

// TestIngressRouterAnnotationMiddlewares pins verbatim, ordered middleware
// refs with spaces trimmed and empty items dropped.
func TestIngressRouterAnnotationMiddlewares(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "mw", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.middlewares": " a@file , b@file ",
	}

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "mw")
	if !strings.Contains(cfg, `      middlewares: ["a@file", "b@file"]`) {
		t.Errorf("middlewares annotation not rendered verbatim:\n%s", cfg)
	}
}

func TestIngressRouterAnnotationEntryPoints(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "eps", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.entrypoints": "websecure",
	}

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "eps")
	if !strings.Contains(cfg, `      entryPoints: ["websecure"]`) {
		t.Errorf("entrypoints annotation not rendered:\n%s", cfg)
	}
}

// TestIngressRouterAnnotationTLSAndPriority pins router.tls="true" adding a
// tls block without spec.tls, and the integer priority field.
func TestIngressRouterAnnotationTLSAndPriority(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "tlsandprio", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.tls":      "true",
		"traefik.ingress.kubernetes.io/router.priority": "10",
	}

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "tlsandprio")
	if !strings.Contains(cfg, "      tls: {}\n") {
		t.Errorf("router.tls=true did not add a tls block:\n%s", cfg)
	}
	if !strings.Contains(cfg, "      priority: 10\n") {
		t.Errorf("priority annotation not rendered:\n%s", cfg)
	}
}

// TestIngressRouterAnnotationTLSFalse pins that router.tls="false" without
// spec.tls and without a certresolver leaves the router without a tls block.
func TestIngressRouterAnnotationTLSFalse(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "notls", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.tls": "false",
	}

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "notls")
	if strings.Contains(cfg, "tls:") {
		t.Errorf("router.tls=false still produced a tls block:\n%s", cfg)
	}
}

// TestIngressWithoutRouterAnnotationsUnchanged pins byte-for-byte output for
// an Ingress without any router annotation: no new keys may appear.
func TestIngressWithoutRouterAnnotationsUnchanged(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "plain", "example.com", "myservice", 80)

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	want := "http:\n" +
		"  routers:\n" +
		"    default_plain_0:\n" +
		"      rule: \"Host(`example.com`)\"\n" +
		"      service: default_plain_0\n" +
		"  services:\n" +
		"    default_plain_0:\n" +
		"      loadBalancer:\n" +
		"        servers:\n" +
		"          - url: \"http://localhost:80\"\n"
	if cfg := readTraefikConfig(t, traefikDir, "default", "plain"); cfg != want {
		t.Errorf("traefik config changed for an Ingress without annotations:\ngot:\n%s\nwant:\n%s", cfg, want)
	}
}

// TestIngressRouterAnnotationValidationRejects pins the API-boundary check:
// annotation values are spliced into the YAML file Traefik loads, so anything
// that could break out of its scalar is a 400 on POST, PUT and PATCH.
func TestIngressRouterAnnotationValidationRejects(t *testing.T) {
	bad := []struct {
		annotation string
		value      string
	}{
		{"traefik.ingress.kubernetes.io/router.middlewares", "evil\"\n  x: y"},
		{"traefik.ingress.kubernetes.io/router.tls.certresolver", "a b"},
		{"traefik.ingress.kubernetes.io/router.tls", "maybe"},
		{"traefik.ingress.kubernetes.io/router.priority", "-1"},
	}
	url := "/apis/networking.k8s.io/v1/namespaces/default/ingresses"
	for _, tc := range bad {
		t.Run(tc.annotation, func(t *testing.T) {
			ts, _ := ingressTestServer(t)
			body := ingressBody("default", "bad", "example.com", "myservice", 80)
			body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
				tc.annotation: tc.value,
			}
			resp := post(t, ts.URL+url, body)
			assertStatus(t, resp, http.StatusBadRequest)
			resp.Body.Close()
		})
	}

	// PUT and PATCH of an existing Ingress must reject the same values.
	ts, _ := ingressTestServer(t)
	valid := ingressBody("default", "later", "example.com", "myservice", 80)
	resp := post(t, ts.URL+url, valid)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	put := ingressBody("default", "later", "example.com", "myservice", 80)
	put["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.middlewares": "evil\"\n  x: y",
	}
	resp = do(t, http.MethodPut, ts.URL+url+"/later", put)
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				"traefik.ingress.kubernetes.io/router.tls": "maybe",
			},
		},
	}
	resp = strategicPatch(t, ts.URL+url+"/later", patch)
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

// TestIngressRouterAnnotationGeneratorDefense pins the generator-side check:
// an Ingress stored without validation (an object written by an older q8s)
// must not be able to inject config into the rendered YAML.
func TestIngressRouterAnnotationGeneratorDefense(t *testing.T) {
	traefikDir := t.TempDir()
	st := store.New()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		TraefikDir: traefikDir,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	prefix := networkingv1.PathTypePrefix
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "tampered",
			Annotations: map[string]string{
				"traefik.ingress.kubernetes.io/router.middlewares": "evil\"\n  rule: Host(`pwned`)@file",
				"traefik.ingress.kubernetes.io/router.entrypoints": "web\n        rule: Host(`pwned`)",
			},
		},
		Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{
				Host: "example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     "/",
							PathType: &prefix,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "myservice",
									Port: networkingv1.ServiceBackendPort{Number: 80},
								},
							},
						}},
					},
				},
			}},
		},
	}
	if _, err := st.CreateIngress(ing); err != nil {
		t.Fatalf("store ingress: %v", err)
	}

	// Any pod churn in the namespace regenerates every Ingress config.
	postPodWithPort(t, ts.URL, "default", "trigger", nil, 8080, 20001)

	cfg := readTraefikConfig(t, traefikDir, "default", "tampered")
	if strings.Contains(cfg, "evil") || strings.Contains(cfg, "pwned") {
		t.Errorf("invalid annotation leaked into traefik config:\n%s", cfg)
	}
	if !strings.Contains(cfg, "      rule: \"Host(`example.com`)\"\n") {
		t.Errorf("valid router settings were dropped:\n%s", cfg)
	}
}

// --- auth ---

// TestServerRejectsUnparseableCA pins fail-closed auth: a corrupt CA PEM must
// abort server startup, not silently disable client-cert verification.
func TestServerRejectsUnparseableCA(t *testing.T) {
	certPEM, keyPEM := genTestCert(t)
	_, err := server.New(server.Config{
		Store:   store.New(),
		CACert:  []byte("this is not a certificate"),
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
	})
	if err == nil {
		t.Fatal("expected error for unparseable CA PEM, got none")
	}
	if !strings.Contains(err.Error(), "CA certificate") {
		t.Errorf("error should mention the CA certificate, got: %v", err)
	}
}

// TestPatchCannotRenameAcrossNamespace pins the PATCH identity check: a
// merge patch that changes metadata.namespace (or name) must be rejected
// instead of silently re-keying the stored object — or, when a same-named
// object exists at the target identity, overwriting that other object.
func TestPatchCannotRenameAcrossNamespace(t *testing.T) {
	ts, _ := newTestServer(t)

	// Create configmaps: default/steal-me and other/innocent.
	for _, name := range []string{"steal-me", "innocent"} {
		ns := "default"
		if name == "innocent" {
			ns = "other"
		}
		body := map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": name, "namespace": ns},
			"data":     map[string]interface{}{"k": "v"},
		}
		resp := post(t, ts.URL+"/api/v1/namespaces/"+ns+"/configmaps", body)
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}

	// PATCH default/steal-me to claim other/innocent's identity.
	patch := []byte(`{"metadata":{"namespace":"other","name":"innocent"}}`)
	req, _ := http.NewRequest(http.MethodPatch,
		ts.URL+"/api/v1/namespaces/default/configmaps/steal-me", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()

	// other/innocent must be untouched and default/steal-me must still exist.
	for _, check := range []struct{ url, name string }{
		{ts.URL + "/api/v1/namespaces/other/configmaps/innocent", "innocent"},
		{ts.URL + "/api/v1/namespaces/default/configmaps/steal-me", "steal-me"},
	} {
		resp, err := http.Get(check.url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		assertStatus(t, resp, http.StatusOK)
		var cm corev1.ConfigMap
		if err := json.NewDecoder(resp.Body).Decode(&cm); err != nil {
			t.Fatal(err)
		}
		if cm.Name != check.name {
			t.Errorf("object at %s was renamed to %q", check.url, cm.Name)
		}
	}
}

// --- Ingress selector-based endpoints ---

// ingressTestServer builds a server with a TraefikDir and returns its URL.
func ingressTestServer(t *testing.T) (*httptest.Server, string) {
	ts, traefikDir, _, _ := ingressTestEnv(t)
	return ts, traefikDir
}

// ingressTestEnv is ingressTestServer plus the store and server, for tests
// that write pod status directly and then trigger the sync loop's ingress
// regeneration.
func ingressTestEnv(t *testing.T) (*httptest.Server, string, *store.Store, *server.Server) {
	t.Helper()
	traefikDir := t.TempDir()
	// QuadletDir must be set: deployment instance pods are only
	// materialized when quadlet generation runs.
	quadletDir := t.TempDir()
	certPEM, keyPEM := genTestCert(t)
	st := store.New()
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		TraefikDir: traefikDir,
		QuadletDir: quadletDir,
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
		// A hostNetwork backend is dialed at the host endpoint address.
		// Rootless with a documentation address keeps the tests off this
		// machine's own IP.
		Mode:          systemd.ModeRootless,
		HostGatewayIP: "192.0.2.10",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, traefikDir, st, srv
}

func postPodWithPort(t *testing.T, url, ns, name string, labels map[string]string, containerPort, hostPort int32) {
	t.Helper()
	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": labels},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{
				"name":  "c",
				"image": "nginx",
				"ports": []interface{}{map[string]interface{}{
					"containerPort": containerPort,
					"hostPort":      hostPort,
				}},
			}},
		},
	}
	resp := post(t, url+"/api/v1/namespaces/"+ns+"/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func readTraefikConfig(t *testing.T, dir, ns, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, names.Host(names.KindIngressFile, ns, name)))
	if err != nil {
		t.Fatalf("read traefik config: %v", err)
	}
	return string(b)
}

// TestIngressEndpointsFromSelectorPods: a Service selector resolves to every
// matching pod, each contributing its own container port address. The
// distinct hostPorts are ignored on pods that are not hostNetwork, exactly
// like k8s Endpoints.
func TestIngressEndpointsFromSelectorPods(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	// Three standalone pods, same labels, distinct hostPorts to be ignored.
	for i, hp := range []int32{20001, 20002, 20003} {
		postPodWithPort(t, ts.URL, "default", fmt.Sprintf("web-%d", i),
			map[string]string{"app": "web"}, 8080, hp)
	}

	// Service selecting them, with a targetPort.
	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// The sync loop marks pods ready as they start, then regenerates.
	for i := 0; i < 3; i++ {
		markPodReady(t, st, "default", fmt.Sprintf("web-%d", i))
	}
	srv.RegenerateIngressConfigs("default")

	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	for _, want := range []string{
		`- url: "http://web-0.default:8080"`,
		`- url: "http://web-1.default:8080"`,
		`- url: "http://web-2.default:8080"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("missing server %s in:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "localhost") {
		t.Errorf("fallback localhost URL leaked into selector-resolved config:\n%s", cfg)
	}
	if strings.Contains(cfg, "127.0.0.1") {
		t.Errorf("host publish leaked into selector-resolved config:\n%s", cfg)
	}
}

// TestIngressHostNetworkPodWithoutHostPortGetsDefault: a hostNetwork pod's
// port with no hostPort is defaulted to hostPort = containerPort, as in
// Kubernetes, so the pod is a backend on the host address. A non-hostNetwork
// pod is addressed by DNS.
func TestIngressHostNetworkPodWithoutHostPortGetsDefault(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	postPodWithPort(t, ts.URL, "default", "pub", map[string]string{"app": "web"}, 8080, 20010)
	// containerPort only — no hostPort.
	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": "dark", "namespace": "default", "labels": map[string]string{"app": "web"}},
		"spec": map[string]interface{}{
			"hostNetwork": true,
			"containers": []interface{}{map[string]interface{}{
				"name": "c", "image": "nginx",
				"ports": []interface{}{map[string]interface{}{"containerPort": 8080}},
			}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	markPodReadyAndRegenerate(t, srv, st, "default", "pub")
	markPodReadyAndRegenerate(t, srv, st, "default", "dark")

	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	if !strings.Contains(cfg, `http://pub.default:8080`) {
		t.Errorf("non-hostNetwork pod missing from config:\n%s", cfg)
	}
	if strings.Contains(cfg, "127.0.0.1:20010") {
		t.Errorf("hostPort leaked into non-hostNetwork backend:\n%s", cfg)
	}
	if !strings.Contains(cfg, `- url: "http://192.0.2.10:8080"`) {
		t.Errorf("hostNetwork pod missing from config:\n%s", cfg)
	}
	if got := strings.Count(cfg, "- url:"); got != 2 {
		t.Errorf("expected exactly 2 servers, got %d:\n%s", got, cfg)
	}
}

// TestIngressFallbackWithoutService: no Service (or none with reachable
// pods) falls back to the ingress-declared port on localhost.
func TestIngressFallbackWithoutService(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "lonely", "example.com", "nosuch", 8080))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "lonely")
	if !strings.Contains(cfg, `- url: "http://localhost:8080"`) {
		t.Errorf("fallback URL missing:\n%s", cfg)
	}
}

// TestIngressRegeneratesOnPodChurn: creating a selector-matching pod (or
// deleting one) rewrites the Traefik config, so the servers list tracks
// reality the way Endpoints do.
func TestIngressRegeneratesOnPodChurn(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Before any pod: fallback.
	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	if !strings.Contains(cfg, "localhost:80") {
		t.Errorf("expected fallback before pods exist:\n%s", cfg)
	}

	// Create a matching pod and mark it ready as the sync loop would -> config
	// picks up its DNS backend.
	postPodWithPort(t, ts.URL, "default", "web-0", map[string]string{"app": "web"}, 8080, 20077)
	markPodReadyAndRegenerate(t, srv, st, "default", "web-0")
	cfg = readTraefikConfig(t, traefikDir, "default", "web")
	if !strings.Contains(cfg, "http://web-0.default:8080") {
		t.Errorf("pod ready did not regenerate config:\n%s", cfg)
	}
	if strings.Contains(cfg, "127.0.0.1:20077") {
		t.Errorf("hostPort leaked into backend after pod create:\n%s", cfg)
	}

	// Delete it -> back to fallback. The delete handler regenerates on its own.
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/web-0", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	cfg = readTraefikConfig(t, traefikDir, "default", "web")
	if strings.Contains(cfg, "http://web-0.default:8080") {
		t.Errorf("pod delete did not regenerate config:\n%s", cfg)
	}
	if !strings.Contains(cfg, "localhost:80") {
		t.Errorf("expected fallback after pod delete:\n%s", cfg)
	}
}

// TestIngressBackendRequiresReadyCondition: the Ingress backend rule is the
// same as the Endpoints rule, not just "a pod exists". A Running pod whose
// Ready condition is False (its container exited and waits to restart) is not
// a backend; it becomes one again when Ready flips back to True.
func TestIngressBackendRequiresReadyCondition(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	postPodWithPort(t, ts.URL, "default", "web-0", map[string]string{"app": "web"}, 8080, 0)
	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Running but not Ready: no backend, so the fallback stays.
	setPodReady(t, st, "default", "web-0", false)
	srv.RegenerateIngressConfigs("default")
	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	if strings.Contains(cfg, "://web-0") {
		t.Errorf("Running pod with Ready=False used as backend:\n%s", cfg)
	}
	if !strings.Contains(cfg, "localhost:80") {
		t.Errorf("expected fallback while the pod is not ready:\n%s", cfg)
	}

	// Ready again: the pod is a backend.
	setPodReady(t, st, "default", "web-0", true)
	srv.RegenerateIngressConfigs("default")
	cfg = readTraefikConfig(t, traefikDir, "default", "web")
	if !strings.Contains(cfg, `- url: "http://web-0.default:8080"`) {
		t.Errorf("Ready pod missing from backends:\n%s", cfg)
	}
}

// TestIngressNamedTargetPort: a string targetPort resolves through the
// container port name, not just numbers.
func TestIngressNamedTargetPort(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": "named", "namespace": "default", "labels": map[string]string{"app": "web"}},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{
				"name":  "c",
				"image": "nginx",
				"ports": []interface{}{map[string]interface{}{
					"name": "http", "containerPort": 8080, "hostPort": 20090,
				}},
			}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": "http"}},
		},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	markPodReadyAndRegenerate(t, srv, st, "default", "named")

	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	if !strings.Contains(cfg, "http://named.default:8080") {
		t.Errorf("named targetPort not resolved:\n%s", cfg)
	}
}

// --- Deployment backends through Traefik (kube-proxy emulation) ---

func postDeployment(t *testing.T, url, ns, name string, replicas int, labels map[string]string) {
	t.Helper()
	n := int32(replicas)
	body := map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"replicas": n,
			"selector": map[string]interface{}{"matchLabels": labels},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": labels},
				"spec": map[string]interface{}{
					"containers": []interface{}{map[string]interface{}{
						"name": "c", "image": "nginx",
						"ports": []interface{}{map[string]interface{}{"containerPort": 8080}},
					}},
				},
			},
		},
	}
	resp := post(t, url+"/apis/apps/v1/namespaces/"+ns+"/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func patchDeploymentScale(t *testing.T, url, ns, name string, replicas int) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	req, _ := http.NewRequest(http.MethodPatch,
		url+"/apis/apps/v1/namespaces/"+ns+"/deployments/"+name+"/scale", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scale patch: %s", resp.Status)
	}
}

func countTraefikServers(t *testing.T, dir, ns, name string) (int, []string) {
	t.Helper()
	cfg := readTraefikConfig(t, dir, ns, name)
	var urls []string
	for _, line := range strings.Split(cfg, "\n") {
		if strings.Contains(line, "- url:") {
			urls = append(urls, strings.TrimSpace(line))
		}
	}
	return len(urls), urls
}

// TestDeploymentReplicasLoadBalancedThroughTraefik is the full
// kube-proxy-emulation scenario: one Deployment, N replicas, one Service,
// one Ingress, and a Traefik servers list with one DNS URL per replica,
// <pod>.<ns>:<containerPort>, with no host publish involved.
func TestDeploymentReplicasLoadBalancedThroughTraefik(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	postDeployment(t, ts.URL, "default", "web", 3, map[string]string{"app": "web"})

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "web", "example.com", "web", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	markDeploymentPodsReady(t, st, srv, "default", "web", 3)

	n, urls := countTraefikServers(t, traefikDir, "default", "web")
	if n != 3 {
		t.Fatalf("expected 3 servers (one per replica), got %d:\n%s", n, urls)
	}
	want := map[string]bool{
		`- url: "http://web-0.default:8080"`: true,
		`- url: "http://web-1.default:8080"`: true,
		`- url: "http://web-2.default:8080"`: true,
	}
	for _, u := range urls {
		if !want[u] {
			t.Errorf("unexpected server %s", u)
		}
		delete(want, u)
	}
	for u := range want {
		t.Errorf("missing server %s", u)
	}

	// Scale down to 1: the servers list shrinks.
	patchDeploymentScale(t, ts.URL, "default", "web", 1)
	n, _ = countTraefikServers(t, traefikDir, "default", "web")
	if n != 1 {
		t.Fatalf("expected 1 server after scale-down, got %d", n)
	}

	// Scale back to 3: the new replicas become backends once they are ready.
	patchDeploymentScale(t, ts.URL, "default", "web", 3)
	markDeploymentPodsReady(t, st, srv, "default", "web", 3)
	n, urls = countTraefikServers(t, traefikDir, "default", "web")
	if n != 3 {
		t.Fatalf("expected 3 servers after scale-up, got %d: %v", n, urls)
	}

	// Delete the deployment: back to the localhost fallback.
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/apis/apps/v1/namespaces/default/deployments/web", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "web")
	if strings.Contains(cfg, "://web-") {
		t.Errorf("deployment backends still present after delete:\n%s", cfg)
	}
	if !strings.Contains(cfg, "localhost:80") {
		t.Errorf("expected fallback after deployment delete:\n%s", cfg)
	}
}

// TestServiceCRUDWritesNoUnitFiles pins the removal of the dead Service
// ".socket" feature: Service ports are a port map (DNS aliases + ingress
// backends), never a host binding. Creating, patching, or deleting a
// Service must not leave any unit file behind.
func TestServiceCRUDWritesNoUnitFiles(t *testing.T) {
	quadletDir := t.TempDir()
	st := store.New()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		QuadletDir: quadletDir,
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "web", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "web"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	patch := []byte(`{"spec":{"ports":[{"port":8081,"targetPort":8080}]}}`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/services/web", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	entries, err := os.ReadDir(quadletDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		for _, e := range entries {
			t.Errorf("Service CRUD wrote unexpected file: %s", e.Name())
		}
	}

	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/namespaces/default/services/web", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

// --- hardening: body limit + WS frame cap ---

// TestRequestBodyLimitRejects413: a body over the cap must get a clean 413
// Status, not an OOM or a hung connection.
func TestRequestBodyLimitRejects413(t *testing.T) {
	ts, _ := newTestServer(t)

	// ~4MB of ConfigMap data.
	big := strings.Repeat("x", (4<<20)+16)
	body, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "big", "namespace": "default"},
		"data":     map[string]string{"k": big},
	})
	resp, err := http.Post(ts.URL+"/api/v1/namespaces/default/configmaps", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %s", resp.Status)
	}

	// Same via PATCH (readBody path). First create a small configmap.
	small, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "small", "namespace": "default"},
		"data":     map[string]string{"a": "b"},
	})
	resp2, err := http.Post(ts.URL+"/api/v1/namespaces/default/configmaps", "application/json", bytes.NewReader(small))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()

	patchBody := bytes.Repeat([]byte("x"), (4<<20)+16)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/configmaps/small", bytes.NewReader(patchBody))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("PATCH: expected 413, got %s", resp3.Status)
	}
}

// --- pod PATCH dry-run + materialization events ---

// TestPodPatchRejectsUnrenderableSpec: a patch that would corrupt the
// generated unit file must 400, not 200-while-runtime-keeps-old-spec.
func TestPodPatchRejectsUnrenderableSpec(t *testing.T) {
	ts, _ := newTestServer(t)

	// Valid pod.
	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": "p1", "namespace": "default"},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{"name": "c", "image": "nginx:latest"}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Patch the image to one that breaks unit-file rendering.
	patch := []byte(`{"spec":{"containers":[{"name":"c","image":"nginx\n[Service]\nExecStartPre=evil"}]}}`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/p1", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unrenderable patch, got %s", resp.Status)
	}
}

// TestPodMaterializationFailureRecordsEvent: a pod whose env references a
// missing secret is accepted (k8s allows creating pod before its secret) and
// waits with the CreateContainerConfigError status a kubelet reports, instead
// of disappearing with only a server log line.
func TestPodMaterializationFailureRecordsEvent(t *testing.T) {
	quadletDir := t.TempDir()
	st := store.New()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		QuadletDir: quadletDir,
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": "needsec", "namespace": "default"},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{
				"name": "c", "image": "nginx:latest",
				"env": []interface{}{map[string]interface{}{
					"name": "PW",
					"valueFrom": map[string]interface{}{
						"secretKeyRef": map[string]interface{}{"name": "no-such", "key": "pw"},
					},
				}},
			}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// The status must carry the waiting reason and the Kubernetes message.
	resp, err = http.Get(ts.URL + "/api/v1/namespaces/default/pods/needsec")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "CreateContainerConfigError") {
		t.Errorf("expected CreateContainerConfigError status, got:\n%s", raw)
	}
	if !strings.Contains(string(raw), `secret \"no-such\" not found`) {
		t.Errorf("status should mention the missing secret, got:\n%s", raw)
	}
}

// --- deletecollection ---

// TestDeleteCollectionPodsAndDeployments pins the deletecollection verb
// discovery advertises: DELETE on the collection path removes every object
// in the namespace (kubectl delete pods --all / deployments --all).
func TestDeleteCollectionPodsAndDeployments(t *testing.T) {
	quadletDir := t.TempDir()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:      store.New(),
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		QuadletDir: quadletDir,
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// Two pods + two deployments.
	for i := 0; i < 2; i++ {
		body := map[string]interface{}{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]interface{}{"name": fmt.Sprintf("p%d", i), "namespace": "default"},
			"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{"name": "c", "image": "nginx:latest"}},
			},
		}
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		postDeployment(t, ts.URL, "default", fmt.Sprintf("d%d", i), 1, map[string]string{"app": "d"})
	}

	// Collection-delete pods. The two bare pods are gone, but the Deployment
	// replicas are recreated by the same request, because q8s has no
	// ReplicaSet controller.
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp, _ = http.Get(ts.URL + "/api/v1/namespaces/default/pods")
	var list corev1.PodList
	json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	gotPods := make(map[string]bool, len(list.Items))
	for _, pod := range list.Items {
		gotPods[pod.Name] = true
	}
	if len(gotPods) != 2 || !gotPods["d0-0"] || !gotPods["d1-0"] {
		t.Errorf("expected only the recreated Deployment replicas d0-0 and d1-0 after collection delete, got %v", gotPods)
	}

	// Collection-delete deployments.
	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/apis/apps/v1/namespaces/default/deployments", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp, _ = http.Get(ts.URL + "/apis/apps/v1/namespaces/default/deployments")
	var deps appsv1.DeploymentList
	json.NewDecoder(resp.Body).Decode(&deps)
	resp.Body.Close()
	if len(deps.Items) != 0 {
		t.Errorf("expected 0 deployments after collection delete, got %d", len(deps.Items))
	}
}

// --- NodePort services ---

// nodePortSvcBody builds a type: NodePort service body; nodePort 0 means
// "let q8s allocate".
func nodePortSvcBody(ns, name string, port, nodePort int) map[string]interface{} {
	p := map[string]interface{}{"port": port, "protocol": "TCP", "targetPort": port}
	if nodePort != 0 {
		p["nodePort"] = nodePort
	}
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"type":     "NodePort",
			"selector": map[string]interface{}{"app": name},
			"ports":    []interface{}{p},
		},
	}
}

// svcNodePort pulls spec.ports[0].nodePort out of a decoded service body.
func svcNodePort(t *testing.T, m map[string]interface{}) int {
	t.Helper()
	spec, ok := m["spec"].(map[string]interface{})
	if !ok {
		t.Fatalf("no spec in service: %v", m)
	}
	ports, ok := spec["ports"].([]interface{})
	if !ok || len(ports) == 0 {
		t.Fatalf("no ports in service spec: %v", spec)
	}
	p0 := ports[0].(map[string]interface{})
	np, ok := p0["nodePort"].(float64)
	if !ok {
		t.Fatalf("no nodePort in port[0]: %v", p0)
	}
	return int(np)
}

// svcWithPortBody builds a Service with an explicit type, selector and
// single port; tests use it to cover non-NodePort Services.
func svcWithPortBody(ns, name, svcType string, port int, selector map[string]string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec": map[string]interface{}{
			"type":     svcType,
			"selector": selector,
			"ports": []interface{}{
				map[string]interface{}{"port": port, "targetPort": port, "protocol": "TCP"},
			},
		},
	}
}

// TestNodePortAutoAllocated: a NodePort service with no explicit nodePort
// gets one assigned in range and returned in the created object.
func TestNodePortAutoAllocated(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "web", 80, 0))
	assertStatus(t, resp, 201)
	np := svcNodePort(t, decodeBody(t, resp))
	if np < store.NodePortMin || np > store.NodePortMax {
		t.Fatalf("auto-allocated nodePort %d out of range %d-%d", np, store.NodePortMin, store.NodePortMax)
	}
}

// TestNodePortExplicitHonored: an in-range explicit nodePort is kept.
func TestNodePortExplicitHonored(t *testing.T) {
	ts, _ := newTestServer(t)
	want := store.NodePortMin + 100
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "web", 80, want))
	assertStatus(t, resp, 201)
	if np := svcNodePort(t, decodeBody(t, resp)); np != want {
		t.Fatalf("explicit nodePort not honored: got %d want %d", np, want)
	}
}

// TestNodePortOutOfRangeRejected: an explicit nodePort below the range is a 409.
func TestNodePortOutOfRangeRejected(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "web", 80, 8080))
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

// TestNodePortDuplicateRejected: two services can't claim the same nodePort.
func TestNodePortDuplicateRejected(t *testing.T) {
	ts, _ := newTestServer(t)
	want := store.NodePortMin + 200
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "a", 80, want))
	assertStatus(t, resp, 201)
	resp.Body.Close()
	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "b", 80, want))
	assertStatus(t, resp, 409)
	resp.Body.Close()
}

// TestPodHostPortAllowsClusterIPServicePort: a ClusterIP Service binds
// nothing on the host, so a matching pod may use the same number as hostPort.
func TestPodHostPortAllowsClusterIPServicePort(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services",
		svcWithPortBody("default", "web", "ClusterIP", 8080, map[string]string{"app": "x"}))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	postPodWithPort(t, ts.URL, "default", "p1", map[string]string{"app": "x"}, 8080, 8080)
}

// TestClusterIPServicePortAllowsPodHostPort: the reverse order is fine too.
func TestClusterIPServicePortAllowsPodHostPort(t *testing.T) {
	ts, _ := newTestServer(t)
	postPodWithPort(t, ts.URL, "default", "p1", map[string]string{"app": "x"}, 8080, 8080)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services",
		svcWithPortBody("default", "web", "ClusterIP", 8080, map[string]string{"app": "x"}))
	assertStatus(t, resp, 201)
	resp.Body.Close()
}

// TestPodHostPortConflictsWithNodePortOfUnselectedService: a nodePort binds
// 0.0.0.0, so even an unselected pod with the same hostPort collides.
func TestPodHostPortConflictsWithNodePortOfUnselectedService(t *testing.T) {
	ts, _ := newTestServer(t)
	want := store.NodePortMin + 300
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "np", 80, want))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	body := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{
			"name": "p1", "namespace": "default",
			"labels": map[string]string{"app": "other"},
		},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{
				"name":  "c",
				"image": "nginx",
				"ports": []interface{}{map[string]interface{}{
					"containerPort": 8080,
					"hostPort":      want,
				}},
			}},
		},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, 409)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), "collides with nodePort") {
		t.Errorf("expected a nodePort collision message, got: %s", raw)
	}
}

// TestNodePortConflictsWithPodHostPort: the Service side rejects a nodePort
// that a pod already publishes, and the failed Service is not left stored.
func TestNodePortConflictsWithPodHostPort(t *testing.T) {
	ts, _ := newTestServer(t)
	want := store.NodePortMin + 400
	postPodWithPort(t, ts.URL, "default", "p1", map[string]string{"app": "x"}, 8080, int32(want))

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "np", 80, want))
	assertStatus(t, resp, 409)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), "collides with hostPort") {
		t.Errorf("expected a hostPort collision message, got: %s", raw)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/services/np")
	assertStatus(t, resp, 404)
	resp.Body.Close()
}

// TestNodePortComparesNodePortNotServicePort: only nodePort binds the host;
// the Service port matching a pod hostPort is not a collision.
func TestNodePortComparesNodePortNotServicePort(t *testing.T) {
	ts, _ := newTestServer(t)
	want := store.NodePortMin + 500
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", nodePortSvcBody("default", "np", 8080, want))
	assertStatus(t, resp, 201)
	resp.Body.Close()

	// Matching labels, but only the nodePort binds 0.0.0.0; the service
	// port 8080 does not collide with hostPort 8080.
	postPodWithPort(t, ts.URL, "default", "p1", map[string]string{"app": "np"}, 8080, 8080)
}

// TestSecretStringDataFoldedToData is the regression test for tic-b31a: a
// Secret created with only stringData must be stored with its content in
// Data (StringData cleared), so it survives a restart where restoreSecretFiles
// rewrites the on-disk files from Data alone. Before the fix, content lived
// only in StringData, the store persisted it, but restore wrote empty files.
func TestSecretStringDataFoldedToData(t *testing.T) {
	ts, st := newTestServer(t)
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "tls", "namespace": "default"},
		"stringData": map[string]interface{}{"cert.pem": "PEMDATA", "key.pem": "KEYDATA"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	sec, err := st.GetSecret("default", "tls")
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if len(sec.StringData) != 0 {
		t.Errorf("StringData should be cleared after folding, got %v", sec.StringData)
	}
	if got := string(sec.Data["cert.pem"]); got != "PEMDATA" {
		t.Errorf("cert.pem not folded into Data: got %q", got)
	}
	if got := string(sec.Data["key.pem"]); got != "KEYDATA" {
		t.Errorf("key.pem not folded into Data: got %q", got)
	}
}

// TestSecretStringDataWinsOnConflict: when both data and stringData carry the
// same key, stringData wins — matching the Kubernetes API server.
func TestSecretStringDataWinsOnConflict(t *testing.T) {
	ts, st := newTestServer(t)
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": "both", "namespace": "default"},
		// data is base64("old"), stringData is raw "new" — stringData should win
		"data":       map[string]interface{}{"k": "b2xk"},
		"stringData": map[string]interface{}{"k": "new"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", body)
	assertStatus(t, resp, 201)
	resp.Body.Close()

	sec, err := st.GetSecret("default", "both")
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if got := string(sec.Data["k"]); got != "new" {
		t.Errorf("stringData should win on conflict: got %q want %q", got, "new")
	}
	if len(sec.StringData) != 0 {
		t.Errorf("StringData should be cleared, got %v", sec.StringData)
	}
}

// --- multi-container validation and materialization ---

func appendContainer(spec map[string]interface{}, name string) {
	spec["containers"] = append(spec["containers"].([]interface{}),
		map[string]interface{}{"name": name, "image": "busybox"})
}

// Jobs and CronJobs still render exactly one unit from containers[0], so a
// sidecar there must be refused before the object is stored or any unit file
// is written.
func TestCreateRejectsSidecarsInJobsAndCronJobs(t *testing.T) {
	tests := []struct {
		name string
		path string
		body func() map[string]interface{}
		list func(*store.Store) int
	}{
		{
			name: "job",
			path: "/apis/batch/v1/namespaces/default/jobs",
			body: func() map[string]interface{} {
				b := jobBody("default", "sidecar-job")
				tmpl := b["spec"].(map[string]interface{})["template"].(map[string]interface{})
				appendContainer(tmpl["spec"].(map[string]interface{}), "sidecar")
				return b
			},
			list: func(st *store.Store) int { return len(st.Jobs("default")) },
		},
		{
			name: "cronjob",
			path: "/apis/batch/v1/namespaces/default/cronjobs",
			body: func() map[string]interface{} {
				b := cronJobBody("default", "sidecar-cron", "0 * * * *")
				jt := b["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})
				tmpl := jt["spec"].(map[string]interface{})["template"].(map[string]interface{})
				appendContainer(tmpl["spec"].(map[string]interface{}), "sidecar")
				return b
			},
			list: func(st *store.Store) int { return len(st.CronJobs("default")) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := store.New()
			quadletDir := t.TempDir()
			srv := newTestServerWithQuadletDir(t, st, quadletDir)
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			resp := post(t, ts.URL+tt.path, tt.body())
			assertStatus(t, resp, http.StatusBadRequest)
			m := decodeBody(t, resp)
			msg, _ := m["message"].(string)
			if !strings.Contains(msg, "sidecars in Jobs/CronJobs must be native sidecars (initContainers with restartPolicy: Always)") {
				t.Fatalf("expected sidecar error, got %q", msg)
			}
			if n := tt.list(st); n != 0 {
				t.Fatalf("rejected object was stored: %d entries", n)
			}
			entries, err := os.ReadDir(quadletDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("rejected object wrote %d quadlet file(s)", len(entries))
			}
		})
	}
}

func TestPodWithInitContainerRendersPodShape(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := podBody("default", "initpod", "nginx")
	body["spec"].(map[string]interface{})["initContainers"] = []interface{}{
		map[string]interface{}{"name": "init", "image": "busybox"},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	if n := len(st.Pods("default")); n != 1 {
		t.Fatalf("accepted pod was not stored: %d entries", n)
	}
	for _, name := range []string{
		"default_initpod.pod",
		"default_initpod_init.container",
		"default_initpod_initpod.container",
	} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Errorf("missing quadlet file %s: %v", name, err)
		}
	}
}

// annotate adds an annotation to a top-level object body.
func annotate(body map[string]interface{}, key, value string) {
	meta := body["metadata"].(map[string]interface{})
	ann, ok := meta["annotations"].(map[string]interface{})
	if !ok {
		ann = map[string]interface{}{}
		meta["annotations"] = ann
	}
	ann[key] = value
}

// annotateDeploymentTemplate adds an annotation to a Deployment pod template.
func annotateDeploymentTemplate(body map[string]interface{}, key, value string) {
	tmpl := body["spec"].(map[string]interface{})["template"].(map[string]interface{})
	meta := tmpl["metadata"].(map[string]interface{})
	ann, ok := meta["annotations"].(map[string]interface{})
	if !ok {
		ann = map[string]interface{}{}
		meta["annotations"] = ann
	}
	ann[key] = value
}

// TestAnnotationValidation422 covers the section 4 rules: socket activation
// must parse and fit the shape, attach-all-networks must be a boolean and
// single-container only.
func TestAnnotationValidation422(t *testing.T) {
	tests := []struct {
		name string
		path string
		body func() map[string]interface{}
		list func(*store.Store) int
	}{
		{
			name: "pod invalid socket activation",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "bad-socket", "traefik:v3")
				annotate(b, quadlet.AnnotationSocketActivation, "web")
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "pod socket port collides with hostPort",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "collide", "traefik:v3")
				annotate(b, quadlet.AnnotationSocketActivation, "web=80")
				spec := b["spec"].(map[string]interface{})
				spec["containers"] = []interface{}{map[string]interface{}{
					"name": "traefik", "image": "traefik:v3",
					"ports": []interface{}{map[string]interface{}{"containerPort": 80, "hostPort": 80}},
				}}
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "pod socket activation with sidecar",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "socket-sidecar", "traefik:v3")
				annotate(b, quadlet.AnnotationSocketActivation, "web=80")
				appendContainer(b["spec"].(map[string]interface{}), "sidecar")
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "pod attach-all-networks not a bool",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "bad-attach", "nginx")
				annotate(b, "q8s.io/attach-all-networks", "sometimes")
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "pod attach-all-networks true with sidecar",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "attach-sidecar", "nginx")
				annotate(b, "q8s.io/attach-all-networks", "true")
				appendContainer(b["spec"].(map[string]interface{}), "sidecar")
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "deployment invalid socket activation",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBody("default", "bad-socket", "traefik:v3")
				annotateDeploymentTemplate(b, quadlet.AnnotationSocketActivation, "web=example.com:80")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
		{
			name: "deployment socket activation with replicas 2",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBody("default", "two-replicas", "traefik:v3")
				b["spec"].(map[string]interface{})["replicas"] = 2
				annotateDeploymentTemplate(b, quadlet.AnnotationSocketActivation, "web=80")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
		{
			name: "deployment attach-all-networks with replicas 2",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBody("default", "two-attached", "traefik:v3")
				b["spec"].(map[string]interface{})["replicas"] = 2
				annotateDeploymentTemplate(b, "q8s.io/attach-all-networks", "true")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
		{
			name: "deployment socket activation with sidecar",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBodyWithContainers("default", "socket-duo", "traefik", "sidecar")
				annotateDeploymentTemplate(b, quadlet.AnnotationSocketActivation, "web=80")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
		{
			name: "deployment attach-all-networks true with sidecar",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBodyWithContainers("default", "attach-duo", "web", "sidecar")
				annotateDeploymentTemplate(b, "q8s.io/attach-all-networks", "1")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := store.New()
			srv := newTestServerWithQuadletDir(t, st, t.TempDir())
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			resp := post(t, ts.URL+tt.path, tt.body())
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
			if n := tt.list(st); n != 0 {
				t.Fatalf("rejected object was stored: %d entries", n)
			}
		})
	}
}

// TestUserNSSizeAnnotationValidation422 checks that a malformed
// q8s.io/userns-size value is rejected for every workload kind and never
// stored. Pods and Deployments read it from pod metadata, Jobs and CronJobs
// from the pod template metadata.
func TestUserNSSizeAnnotationValidation422(t *testing.T) {
	annotateTemplate := func(tmpl map[string]interface{}, key, value string) {
		meta, ok := tmpl["metadata"].(map[string]interface{})
		if !ok {
			meta = map[string]interface{}{}
			tmpl["metadata"] = meta
		}
		ann, ok := meta["annotations"].(map[string]interface{})
		if !ok {
			ann = map[string]interface{}{}
			meta["annotations"] = ann
		}
		ann[key] = value
	}

	annotateCronJobTemplate := func(body map[string]interface{}, key, value string) {
		jobTemplate := body["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})
		tmpl := jobTemplate["spec"].(map[string]interface{})["template"].(map[string]interface{})
		annotateTemplate(tmpl, key, value)
	}

	tests := []struct {
		name string
		path string
		body func() map[string]interface{}
		list func(*store.Store) int
	}{
		{
			name: "pod invalid userns size",
			path: "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} {
				b := podBody("default", "bad-userns", "nginx")
				annotate(b, quadlet.AnnotationUserNSSize, "1023")
				return b
			},
			list: func(st *store.Store) int { return len(st.Pods("default")) },
		},
		{
			name: "deployment invalid userns size",
			path: "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} {
				b := deployBody("default", "bad-userns", "nginx")
				annotateTemplate(b["spec"].(map[string]interface{})["template"].(map[string]interface{}), quadlet.AnnotationUserNSSize, "abc")
				return b
			},
			list: func(st *store.Store) int { return len(st.Deployments("default")) },
		},
		{
			name: "job invalid userns size",
			path: "/apis/batch/v1/namespaces/default/jobs",
			body: func() map[string]interface{} {
				b := jobBody("default", "bad-userns")
				annotateTemplate(b["spec"].(map[string]interface{})["template"].(map[string]interface{}), quadlet.AnnotationUserNSSize, "0")
				return b
			},
			list: func(st *store.Store) int { return len(st.Jobs("default")) },
		},
		{
			name: "cronjob invalid userns size",
			path: "/apis/batch/v1/namespaces/default/cronjobs",
			body: func() map[string]interface{} {
				b := cronJobBody("default", "bad-userns", "* * * * *")
				annotateCronJobTemplate(b, quadlet.AnnotationUserNSSize, "16777217")
				return b
			},
			list: func(st *store.Store) int { return len(st.CronJobs("default")) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := store.New()
			srv := newTestServerWithQuadletDir(t, st, t.TempDir())
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)

			resp := post(t, ts.URL+tt.path, tt.body())
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
			if n := tt.list(st); n != 0 {
				t.Fatalf("rejected object was stored: %d entries", n)
			}
		})
	}
}

func TestPodPatchRejectsInvalidSocketActivation(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "traefik", "traefik:v3"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	patch := []byte(`{"metadata":{"annotations":{"` + quadlet.AnnotationSocketActivation + `":"web=0"}}}`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/traefik", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	pod, err := st.GetPod("default", "traefik")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pod.Annotations[quadlet.AnnotationSocketActivation]; ok {
		t.Error("invalid annotation was persisted by the patch")
	}
}

func TestDeploymentUpdateRejectsInvalidAnnotations(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "edge", "traefik:v3"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// PUT with an unparseable attach-all-networks value.
	putBody := deployBody("default", "edge", "traefik:v3")
	annotateDeploymentTemplate(putBody, "q8s.io/attach-all-networks", "maybe")
	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/edge", putBody)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	// PATCH with an invalid socket activation entry.
	patch := []byte(`{"spec":{"template":{"metadata":{"annotations":{"` + quadlet.AnnotationSocketActivation + `":"web=80,web=81"}}}}}`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/edge", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	dep, err := st.GetDeployment("default", "edge")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := dep.Spec.Template.Annotations[quadlet.AnnotationSocketActivation]; ok {
		t.Error("invalid annotation was persisted by the patch")
	}
}

// TestDeploymentScaleRejectsSocketActivationReplicas: two instances cannot
// own the same listen socket, so scaling a socket-activated Deployment above
// one replica must fail and leave the stored replica count alone.
func TestDeploymentScaleRejectsSocketActivationReplicas(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := deployBody("default", "traefik", "traefik:v3")
	body["spec"].(map[string]interface{})["replicas"] = 1
	annotateDeploymentTemplate(body, quadlet.AnnotationSocketActivation, "web=80")
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	scale := []byte(`{"spec":{"replicas":2}}`)
	req, _ := http.NewRequest(http.MethodPatch,
		ts.URL+"/apis/apps/v1/namespaces/default/deployments/traefik/scale", bytes.NewReader(scale))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	dep, err := st.GetDeployment("default", "traefik")
	if err != nil {
		t.Fatal(err)
	}
	if got := *dep.Spec.Replicas; got != 1 {
		t.Fatalf("replica count changed to %d after a rejected scale", got)
	}
}

// multiContainerPodBody builds a two-container Pod. The app container
// publishes a hostPort, which must move to the .pod file.
func multiContainerPodBody(ns, name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns, "labels": map[string]interface{}{"app": name}},
		"spec": map[string]interface{}{
			"containers": []interface{}{
				map[string]interface{}{
					"name":  "web",
					"image": "nginx",
					"ports": []interface{}{map[string]interface{}{"containerPort": 80, "hostPort": 8080}},
					"env":   []interface{}{map[string]interface{}{"name": "ROLE", "value": "web"}},
				},
				map[string]interface{}{
					"name":  "sidecar",
					"image": "busybox",
					"env":   []interface{}{map[string]interface{}{"name": "ROLE", "value": "sidecar"}},
				},
			},
		},
	}
}

func TestPodWithTwoContainersWritesPodFiles(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", multiContainerPodBody("default", "multi"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	podOut := readTestFile(t, filepath.Join(quadletDir, "default_multi.pod"))
	for _, want := range []string{"[Pod]", "PodName=default_multi", "Network=q8s-default.network", "PublishPort=8080:80/tcp", "PodmanArgs=--label=io.kubernetes.pod.name=multi", "PodmanArgs=--label=app=multi"} {
		if !strings.Contains(podOut, want) {
			t.Fatalf("pod file missing %q:\n%s", want, podOut)
		}
	}

	webOut := readTestFile(t, filepath.Join(quadletDir, "default_multi_web.container"))
	for _, want := range []string{"Image=nginx", "ContainerName=default_multi_web", "Pod=default_multi.pod", "Environment=ROLE=web", "Label=io.kubernetes.container.name=web"} {
		if !strings.Contains(webOut, want) {
			t.Fatalf("web container missing %q:\n%s", want, webOut)
		}
	}
	for _, unwanted := range []string{"Network=", "NetworkAlias=", "PublishPort=", "ShmSize="} {
		if strings.Contains(webOut, unwanted) {
			t.Fatalf("web container must not carry pod-level key %q:\n%s", unwanted, webOut)
		}
	}

	sidecarOut := readTestFile(t, filepath.Join(quadletDir, "default_multi_sidecar.container"))
	for _, want := range []string{"Image=busybox", "ContainerName=default_multi_sidecar", "Pod=default_multi.pod", "Environment=ROLE=sidecar", "Label=io.kubernetes.container.name=sidecar"} {
		if !strings.Contains(sidecarOut, want) {
			t.Fatalf("sidecar container missing %q:\n%s", want, sidecarOut)
		}
	}

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/multi", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	for _, name := range []string{"default_multi.pod", "default_multi_web.container", "default_multi_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed on delete, stat err=%v", name, err)
		}
	}
}

func TestDeploymentWithTwoContainersWritesPodFiles(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := deployBody("default", "multi-dep", "nginx")
	tmpl := body["spec"].(map[string]interface{})["template"].(map[string]interface{})
	tmplSpec := tmpl["spec"].(map[string]interface{})
	tmplSpec["containers"].([]interface{})[0].(map[string]interface{})["name"] = "web"
	tmplSpec["containers"].([]interface{})[0].(map[string]interface{})["ports"] = []interface{}{
		map[string]interface{}{"containerPort": 80},
	}
	appendContainer(tmplSpec, "sidecar")

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	podOut := readTestFile(t, filepath.Join(quadletDir, "default_multi-dep-0.pod"))
	for _, want := range []string{"PodName=default_multi-dep-0", "Network=q8s-default.network", "PodmanArgs=--label=io.kubernetes.pod.deployment=multi-dep"} {
		if !strings.Contains(podOut, want) {
			t.Fatalf("deployment pod file missing %q:\n%s", want, podOut)
		}
	}
	webOut := readTestFile(t, filepath.Join(quadletDir, "default_multi-dep-0_web.container"))
	if !strings.Contains(webOut, "Pod=default_multi-dep-0.pod") {
		t.Fatalf("deployment web container missing Pod=:\n%s", webOut)
	}
	sidecarOut := readTestFile(t, filepath.Join(quadletDir, "default_multi-dep-0_sidecar.container"))
	if !strings.Contains(sidecarOut, "Image=busybox") {
		t.Fatalf("deployment sidecar container missing image:\n%s", sidecarOut)
	}

	resp = do(t, http.MethodDelete, ts.URL+"/apis/apps/v1/namespaces/default/deployments/multi-dep", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	for _, name := range []string{"default_multi-dep-0.pod", "default_multi-dep-0_web.container", "default_multi-dep-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed on delete, stat err=%v", name, err)
		}
	}
}

// TestDeploymentPatchAcceptsSecondContainer keeps patch coverage for the new
// behavior: a PATCH that merges a sidecar into a Deployment is now accepted
// and renders all three files.
func TestDeploymentPatchAcceptsSecondContainer(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "patched", "nginx:1.0"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "patched", "image": "nginx:1.0"},
						map[string]interface{}{"name": "sidecar", "image": "busybox"},
					},
				},
			},
		},
	}
	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/patched", patch)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	for _, name := range []string{"default_patched-0.pod", "default_patched-0_patched.container", "default_patched-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Fatalf("expected patched deployment to render %s: %v", name, err)
		}
	}
}

// TestDeploymentStrategicPatchRemovesSidecar: kubectl apply of a one-container
// Deployment over a two-container one sends $patch/$setElementOrder directives;
// the stored spec and the rendered quadlets must lose the sidecar.
func TestDeploymentStrategicPatchRemovesSidecar(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBodyWithContainers("default", "duo", "web", "sidecar"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	for _, name := range []string{"default_duo-0.pod", "default_duo-0_web.container", "default_duo-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Fatalf("expected %s after create: %v", name, err)
		}
	}

	// The exact body kubectl apply sends when removing the sidecar container.
	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"$setElementOrder/containers": []interface{}{map[string]interface{}{"name": "web"}},
					"containers":                  []interface{}{map[string]interface{}{"$patch": "delete", "name": "sidecar"}},
				},
			},
		},
	}
	resp = strategicPatch(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/duo", patch)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	body := decodeBody(t, get(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments/duo"))
	spec := body["spec"].(map[string]interface{})
	tmplSpec := spec["template"].(map[string]interface{})["spec"].(map[string]interface{})
	containers := tmplSpec["containers"].([]interface{})
	if len(containers) != 1 {
		t.Fatalf("expected 1 container after patch, got %d: %v", len(containers), containers)
	}
	if name := containers[0].(map[string]interface{})["name"]; name != "web" {
		t.Fatalf("expected remaining container web, got %v", name)
	}

	for _, name := range []string{"default_duo-0.pod", "default_duo-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed, stat err=%v", name, err)
		}
	}
	single := readTestFile(t, filepath.Join(quadletDir, "default_duo-0.container"))
	if !strings.Contains(single, "Image=nginx") || strings.Contains(single, "Pod=") {
		t.Fatalf("expected a standalone single-container unit, got:\n%s", single)
	}
}

// deployBodyWithContainers builds a Deployment with the given container names,
// in that order, at one replica.
func deployBodyWithContainers(ns, name string, containers ...string) map[string]interface{} {
	body := deployBody(ns, name, "nginx")
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	list := make([]interface{}, 0, len(containers))
	for _, c := range containers {
		list = append(list, map[string]interface{}{"name": c, "image": "nginx"})
	}
	spec["containers"] = list
	return body
}

// TestDeploymentShrinkRemovesStalePodUnits: 2 containers -> 1 must remove the
// old .pod and both member .container files, while a hand-written quadlet in
// the same directory survives.
func TestDeploymentShrinkRemovesStalePodUnits(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBodyWithContainers("default", "duo", "web", "sidecar"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	for _, name := range []string{"default_duo-0.pod", "default_duo-0_web.container", "default_duo-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Fatalf("expected %s after create: %v", name, err)
		}
	}

	// A hand-written unit for the same pod. It has the io.kubernetes labels
	// but no managed-by marker, so q8s must never touch it.
	handWritten := "[Container]\nImage=nginx\n" +
		"Label=io.kubernetes.pod.namespace=default\n" +
		"Label=io.kubernetes.pod.name=duo-0\n"
	maya := filepath.Join(quadletDir, "maya.container")
	if err := os.WriteFile(maya, []byte(handWritten), 0644); err != nil {
		t.Fatalf("write hand-written unit: %v", err)
	}

	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/duo", deployBodyWithContainers("default", "duo", "web"))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	for _, name := range []string{"default_duo-0.pod", "default_duo-0_web.container", "default_duo-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed, stat err=%v", name, err)
		}
	}
	single := readTestFile(t, filepath.Join(quadletDir, "default_duo-0.container"))
	if !strings.Contains(single, "Image=nginx") || strings.Contains(single, "Pod=") {
		t.Fatalf("expected a standalone single-container unit, got:\n%s", single)
	}
	if got := readTestFile(t, maya); got != handWritten {
		t.Fatalf("hand-written quadlet was modified:\ngot:\n%s\nwant:\n%s", got, handWritten)
	}
}

// TestDeploymentGrowRemovesStaleSingleContainer: 1 -> 2 must remove the old
// single .container now that the pod shape replaces it.
func TestDeploymentGrowRemovesStaleSingleContainer(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBodyWithContainers("default", "uni", "web"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	old := filepath.Join(quadletDir, "default_uni-0.container")
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("expected single-container unit after create: %v", err)
	}

	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/uni", deployBodyWithContainers("default", "uni", "web", "sidecar"))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expected old single-container unit to be removed, stat err=%v", err)
	}
	for _, name := range []string{"default_uni-0.pod", "default_uni-0_web.container", "default_uni-0_sidecar.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Fatalf("expected %s after grow: %v", name, err)
		}
	}
}

// TestUnchangedDeploymentReapplyDoesNotRewrite checks that re-applying an
// identical spec leaves the quadlet file (mtime) alone. Chtimes first so the
// assertion cannot pass just because both writes landed in the same clock tick.
func TestUnchangedDeploymentReapplyDoesNotRewrite(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	body := deployBodyWithContainers("default", "same", "web")
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	path := filepath.Join(quadletDir, "default_same-0.container")
	before := readTestFile(t, path)
	old := time.Unix(1000000, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/same", body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after re-apply: %v", err)
	}
	if !info.ModTime().Equal(old) {
		t.Fatalf("unchanged re-apply rewrote the file (mtime %v, want %v)", info.ModTime(), old)
	}
	if got := readTestFile(t, path); got != before {
		t.Fatalf("unchanged re-apply changed the content:\ngot:\n%s\nwant:\n%s", got, before)
	}
}

// TestIngressBackendHonorsHostIPOnlyOnHostNetwork: a hostNetwork pod that
// pins its publish to its own loopback address (hostIP 127.25.0.1) is only
// listening there, so Traefik must dial that address on the real port, not
// 127.0.0.1. Wildcard hostIPs still resolve to 127.0.0.1. A non-hostNetwork
// pod with the same hostIP and hostPort is dialed by its cluster DNS name
// instead (tic-090e).
func TestIngressBackendHonorsHostIPOnlyOnHostNetwork(t *testing.T) {
	ts, traefikDir, st, srv := ingressTestEnv(t)

	for _, p := range []struct {
		name        string
		hostNetwork bool
		hostIP      string
		hostPort    int32
	}{
		{"own-ip", true, "127.25.0.1", 8080},
		{"wildcard", true, "0.0.0.0", 8080},
		{"podnet", false, "127.25.0.1", 8080},
	} {
		body := map[string]interface{}{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]interface{}{"name": p.name, "namespace": "default", "labels": map[string]string{"app": "mail"}},
			"spec": map[string]interface{}{
				"hostNetwork": p.hostNetwork,
				"containers": []interface{}{map[string]interface{}{
					"name": "c", "image": "nginx",
					"ports": []interface{}{map[string]interface{}{
						"containerPort": 8080, "hostPort": p.hostPort, "hostIP": p.hostIP,
					}},
				}},
			},
		}
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}

	svc := map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "mail", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "mail"},
			"ports":    []interface{}{map[string]interface{}{"port": 80, "targetPort": 8080}},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", svc)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses",
		ingressBody("default", "mail", "mail.example.com", "mail", 80))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	for _, name := range []string{"own-ip", "wildcard", "podnet"} {
		markPodReady(t, st, "default", name)
	}
	srv.RegenerateIngressConfigs("default")

	cfg := readTraefikConfig(t, traefikDir, "default", "mail")
	for _, want := range []string{
		`- url: "http://127.25.0.1:8080"`,
		`- url: "http://192.0.2.10:8080"`,
		`- url: "http://podnet.default:8080"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("missing server %s in:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "0.0.0.0") {
		t.Errorf("wildcard hostIP leaked into backend URL:\n%s", cfg)
	}
	for _, unexpected := range []string{"http://own-ip.default", "http://wildcard.default"} {
		if strings.Contains(cfg, unexpected) {
			t.Errorf("hostNetwork pod dialed at %s:\n%s", unexpected, cfg)
		}
	}
}

// podContainer and deploymentContainer reach the first container of a body
// built by podBody/deployBody, for tests that mutate one container field.
func podContainer(body map[string]interface{}) map[string]interface{} {
	spec := body["spec"].(map[string]interface{})
	return spec["containers"].([]interface{})[0].(map[string]interface{})
}

func deploymentContainer(body map[string]interface{}) map[string]interface{} {
	tmpl := body["spec"].(map[string]interface{})["template"].(map[string]interface{})
	spec := tmpl["spec"].(map[string]interface{})
	return spec["containers"].([]interface{})[0].(map[string]interface{})
}

func jobContainer(body map[string]interface{}) map[string]interface{} {
	tmpl := body["spec"].(map[string]interface{})["template"].(map[string]interface{})
	spec := tmpl["spec"].(map[string]interface{})
	return spec["containers"].([]interface{})[0].(map[string]interface{})
}

func cronJobContainer(body map[string]interface{}) map[string]interface{} {
	jt := body["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})
	tmpl := jt["spec"].(map[string]interface{})["template"].(map[string]interface{})
	spec := tmpl["spec"].(map[string]interface{})
	return spec["containers"].([]interface{})[0].(map[string]interface{})
}

// TestProbeValidation422: every probe shape q8s cannot translate is rejected
// at create time for both Pods and Deployments, so a manifest is never
// accepted and then half-applied.
func TestProbeValidation422(t *testing.T) {
	tests := []struct {
		name  string
		field string
		probe map[string]interface{}
	}{
		{
			name:  "tcpSocket",
			field: "livenessProbe",
			probe: map[string]interface{}{"tcpSocket": map[string]interface{}{"port": 80}},
		},
		{
			name:  "grpc",
			field: "livenessProbe",
			probe: map[string]interface{}{"grpc": map[string]interface{}{"port": 50051}},
		},
		{
			name:  "unresolved named port",
			field: "readinessProbe",
			probe: map[string]interface{}{"httpGet": map[string]interface{}{"path": "/ready", "port": "missing"}},
		},
		{
			name:  "invalid header name",
			field: "livenessProbe",
			probe: map[string]interface{}{"httpGet": map[string]interface{}{
				"port":        80,
				"httpHeaders": []interface{}{map[string]interface{}{"name": "Bad Header", "value": "x"}},
			}},
		},
		{
			name:  "header value with newline",
			field: "livenessProbe",
			probe: map[string]interface{}{"httpGet": map[string]interface{}{
				"port":        80,
				"httpHeaders": []interface{}{map[string]interface{}{"name": "X-Test", "value": "a\r\nInjected: yes"}},
			}},
		},
		{
			name:  "hostname host",
			field: "livenessProbe",
			probe: map[string]interface{}{"httpGet": map[string]interface{}{"port": 80, "host": "example.com"}},
		},
		{
			name:  "startup alone",
			field: "startupProbe",
			probe: map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"true"}}},
		},
		{
			name:  "empty exec command",
			field: "livenessProbe",
			probe: map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{}}},
		},
	}
	for _, tt := range tests {
		for _, kind := range []string{"pod", "deployment"} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				st := store.New()
				srv := newTestServerWithQuadletDir(t, st, t.TempDir())
				ts := httptest.NewServer(srv)
				t.Cleanup(ts.Close)

				var path string
				var body map[string]interface{}
				var stored func() int
				if kind == "pod" {
					path = "/api/v1/namespaces/default/pods"
					body = podBody("default", "probe-check", "nginx")
					podContainer(body)[tt.field] = tt.probe
					stored = func() int { return len(st.Pods("default")) }
				} else {
					path = "/apis/apps/v1/namespaces/default/deployments"
					body = deployBody("default", "probe-check", "nginx")
					deploymentContainer(body)[tt.field] = tt.probe
					stored = func() int { return len(st.Deployments("default")) }
				}

				resp := post(t, ts.URL+path, body)
				assertStatus(t, resp, http.StatusUnprocessableEntity)
				resp.Body.Close()
				if n := stored(); n != 0 {
					t.Fatalf("rejected object was stored: %d entries", n)
				}
			})
		}
	}
}

func TestPodPatchRejectsUnsupportedProbe(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", podBody("default", "probe-patch", "nginx"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	patch := []byte(`[{"op":"add","path":"/spec/containers/0/livenessProbe","value":{"tcpSocket":{"port":80}}}]`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/probe-patch", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	pod, err := st.GetPod("default", "probe-patch")
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.Containers[0].LivenessProbe != nil {
		t.Error("unsupported probe was persisted by the patch")
	}
}

func TestDeploymentUpdateRejectsUnsupportedProbe(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "probe-edge", "nginx"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// PUT (full replace) with a grpc probe.
	putBody := deployBody("default", "probe-edge", "nginx")
	deploymentContainer(putBody)["livenessProbe"] = map[string]interface{}{
		"grpc": map[string]interface{}{"port": 50051},
	}
	resp = do(t, http.MethodPut, ts.URL+"/apis/apps/v1/namespaces/default/deployments/probe-edge", putBody)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	// PATCH with a hostname host in an httpGet probe.
	patch := []byte(`[{"op":"add","path":"/spec/template/spec/containers/0/readinessProbe","value":{"httpGet":{"port":80,"host":"example.com"}}}]`)
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/probe-edge", bytes.NewReader(patch))
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	dep, err := st.GetDeployment("default", "probe-edge")
	if err != nil {
		t.Fatal(err)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.LivenessProbe != nil || c.ReadinessProbe != nil {
		t.Error("unsupported probe was persisted by the update")
	}
}

// TestReconcileRerendersExistingCronJobAndJobUnits: like pod units, an
// existing CronJob or Job unit is re-rendered at startup, so an upgrade that
// changes rendering (for example the user namespace size) reaches a CronJob
// nobody has touched since.
func TestReconcileRerendersExistingCronJobAndJobUnits(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	tmpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers:    []corev1.Container{{Name: "task", Image: "alpine:3"}},
	}}
	if _, err := st.CreateCronJob(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "export", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule:    "0 4 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: tmpl}},
		},
	}); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	if _, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "once", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: tmpl},
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	stale := "[Container]\nImage=alpine:3\n"
	units := []string{
		filepath.Join(quadletDir, "default_export__cron.container"),
		filepath.Join(quadletDir, "default_once__job.container"),
	}
	for _, u := range units {
		if err := os.WriteFile(u, []byte(stale), 0644); err != nil {
			t.Fatal(err)
		}
	}

	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	srv.ReconcileQuadlets()

	for _, u := range units {
		got, err := os.ReadFile(u)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) == stale || !strings.Contains(string(got), "ContainerName=") {
			t.Fatalf("%s was not re-rendered:\n%s", filepath.Base(u), got)
		}
	}

	// A hand edit keeps the old template-hash label; startup still restores
	// the rendered content.
	rendered, err := os.ReadFile(units[0])
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(rendered), "Image=alpine:3", "Image=alpine:3\nEnvironment=HAND=edit", 1)
	if edited == string(rendered) {
		t.Fatalf("test setup: no Image line to edit:\n%s", rendered)
	}
	if err := os.WriteFile(units[0], []byte(edited), 0644); err != nil {
		t.Fatal(err)
	}
	srv.ReconcileQuadlets()
	got, err := os.ReadFile(units[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(rendered) {
		t.Fatalf("hand-edited unit was not restored:\n%s", got)
	}
}

func TestJobAndCronJobAcceptInitContainers(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	initContainers := []interface{}{
		map[string]interface{}{"name": "prepare", "image": "busybox:1.36"},
	}

	job := jobBody("default", "init-job")
	job["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["initContainers"] = initContainers
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", job)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	for _, name := range []string{"default_init-job__jobpod.pod", "default_init-job__jobpod_prepare.container", "default_init-job__job.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Errorf("job file %s: %v", name, err)
		}
	}

	cj := cronJobBody("default", "init-cron", "*/5 * * * *")
	cj["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["initContainers"] = initContainers
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cj)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	for _, name := range []string{"default_init-cron__cronpod.pod", "default_init-cron__cronpod_prepare.container", "default_init-cron__cron.container", "default_init-cron__cron.timer"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); err != nil {
			t.Errorf("cronjob file %s: %v", name, err)
		}
	}

	resp = do(t, http.MethodDelete, ts.URL+"/apis/batch/v1/namespaces/default/jobs/init-job", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	for _, name := range []string{"default_init-job__jobpod.pod", "default_init-job__jobpod_prepare.container", "default_init-job__job.container"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Errorf("job file %s survived delete: %v", name, err)
		}
	}

	resp = do(t, http.MethodDelete, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs/init-cron", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	for _, name := range []string{"default_init-cron__cronpod.pod", "default_init-cron__cronpod_prepare.container", "default_init-cron__cron.container", "default_init-cron__cron.timer"} {
		if _, err := os.Stat(filepath.Join(quadletDir, name)); !os.IsNotExist(err) {
			t.Errorf("cronjob file %s survived delete: %v", name, err)
		}
	}
}

func TestPodInitContainerValidationIs422(t *testing.T) {
	ts, _ := newTestServer(t)
	cases := []struct {
		name string
		init map[string]interface{}
	}{
		{
			name: "restartPolicy other than Always",
			init: map[string]interface{}{"name": "prepare", "image": "busybox:1.36", "restartPolicy": "OnFailure"},
		},
		{
			name: "probe on a plain init container",
			init: map[string]interface{}{
				"name":  "prepare",
				"image": "busybox:1.36",
				"readinessProbe": map[string]interface{}{
					"exec": map[string]interface{}{"command": []interface{}{"true"}},
				},
			},
		},
		{
			name: "name clash with the app container",
			init: map[string]interface{}{"name": "initpod", "image": "busybox:1.36"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := podBody("default", "initpod", "nginx")
			body["spec"].(map[string]interface{})["initContainers"] = []interface{}{tc.init}
			resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %v", resp.StatusCode, decodeBody(t, resp))
			}
		})
	}
}

// TestDeploymentMergePatchReplacesLists: a JSON merge patch (RFC 7386, sent by
// controller-runtime's MergeFrom and kubectl patch --type merge) replaces a
// list whole. A container port the patch sends without hostPort loses it,
// while a strategic merge patch would merge the named ports.
func TestDeploymentMergePatchReplacesLists(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "mq", "nginx:1.0"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	withPorts := func(ports ...map[string]interface{}) []byte {
		list := make([]interface{}, len(ports))
		for i, p := range ports {
			list[i] = p
		}
		b, _ := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{"name": "mq", "image": "nginx:1.0", "ports": list}},
		}}}})
		return b
	}
	send := func(body []byte, contentType string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/mq", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		assertStatus(t, resp, http.StatusOK)
		resp.Body.Close()
	}
	send(withPorts(
		map[string]interface{}{"name": "a", "containerPort": 1883, "hostPort": 11883, "protocol": "TCP"},
		map[string]interface{}{"name": "p", "containerPort": 8883, "hostPort": 18883, "protocol": "TCP"},
	), "application/strategic-merge-patch+json")
	send(withPorts(
		map[string]interface{}{"name": "a", "containerPort": 1883, "hostPort": 11884, "protocol": "TCP"},
		map[string]interface{}{"name": "p", "containerPort": 8883, "protocol": "TCP"},
	), "application/merge-patch+json")

	dep, err := st.GetDeployment("default", "mq")
	if err != nil {
		t.Fatal(err)
	}
	ports := dep.Spec.Template.Spec.Containers[0].Ports
	if len(ports) != 2 || ports[0].HostPort != 11884 || ports[1].HostPort != 0 {
		t.Fatalf("ports after merge patch = %+v, want hostPort 11884 and none", ports)
	}
}

// TestIngressPathTypeRules pins pathType handling: an Exact "/" used to be
// rendered as Host(...) alone, a catch-all for every path on the host.
func TestIngressPathTypeRules(t *testing.T) {
	for _, tc := range []struct {
		name, path, pathType, want string
	}{
		{"exact-root", "/", "Exact", "rule: \"Host(`example.com`) && Path(`/`)\""},
		{"exact-sub", "/mail", "Exact", "rule: \"Host(`example.com`) && Path(`/mail`)\""},
		{"prefix-root", "/", "Prefix", "rule: \"Host(`example.com`)\""},
		{"prefix-sub", "/api", "Prefix", "rule: \"Host(`example.com`) && PathPrefix(`/api`)\""},
		{"impl-sub", "/api", "ImplementationSpecific", "rule: \"Host(`example.com`) && PathPrefix(`/api`)\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, traefikDir := ingressTestServer(t)
			body := ingressBody("default", tc.name, "example.com", "myservice", 80)
			rule := body["spec"].(map[string]interface{})["rules"].([]interface{})[0].(map[string]interface{})
			p := rule["http"].(map[string]interface{})["paths"].([]interface{})[0].(map[string]interface{})
			p["path"] = tc.path
			p["pathType"] = tc.pathType
			resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
			assertStatus(t, resp, http.StatusCreated)
			resp.Body.Close()
			cfg, err := os.ReadFile(filepath.Join(traefikDir, "default_"+tc.name+".yaml"))
			if err != nil {
				t.Fatalf("traefik config not written: %v", err)
			}
			if !strings.Contains(string(cfg), tc.want) {
				t.Fatalf("want %s in:\n%s", tc.want, cfg)
			}
		})
	}
}
