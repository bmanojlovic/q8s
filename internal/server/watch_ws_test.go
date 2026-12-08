package server

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

// newWatchWSTestServer starts the real server without client-certificate
// authentication. DataDir keeps the custom resource store off the test
// process's default location.
func newWatchWSTestServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	ca := newTestCA(t)
	cert := ca.issue(t, "watch-ws-server", nil)
	certBytes, keyBytes := certPEM(t, cert)
	st := store.New()
	srv, err := New(Config{
		Store:   st,
		CertPEM: certBytes,
		KeyPEM:  keyBytes,
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

// watchWSClient is a minimal WebSocket client: it sends the HTTP upgrade and
// then reads frames with the same readFrame helper the server uses.
type watchWSClient struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
	key  string
	resp *http.Response
}

func dialWatchWS(t *testing.T, ts *httptest.Server, path string, protocols ...string) *watchWSClient {
	t.Helper()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	key := base64.StdEncoding.EncodeToString([]byte("q8s-watch-test!!"))
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n"
	if len(protocols) > 0 {
		req += "Sec-WebSocket-Protocol: " + strings.Join(protocols, ", ") + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	return &watchWSClient{t: t, conn: conn, br: br, key: key, resp: resp}
}

func (c *watchWSClient) expectSwitchingProtocols() {
	c.t.Helper()
	if c.resp.StatusCode != http.StatusSwitchingProtocols {
		c.t.Fatalf("status = %d, want 101", c.resp.StatusCode)
	}
	if got := c.resp.Header.Get("Sec-WebSocket-Accept"); got != wsAcceptKey(c.key) {
		c.t.Fatalf("Sec-WebSocket-Accept = %q, want %q", got, wsAcceptKey(c.key))
	}
}

func (c *watchWSClient) send(op byte, payload []byte) {
	c.t.Helper()
	if _, err := c.conn.Write(clientFrame(op, payload)); err != nil {
		c.t.Fatalf("write frame: %v", err)
	}
}

func (c *watchWSClient) readFrame() (byte, []byte) {
	c.t.Helper()
	op, payload, err := readFrame(c.br)
	if err != nil {
		c.t.Fatalf("read frame: %v", err)
	}
	return op, payload
}

type watchWSEvent struct {
	Type   string                 `json:"type"`
	Object map[string]interface{} `json:"object"`
}

func (c *watchWSClient) readEvent() watchWSEvent {
	c.t.Helper()
	op, payload := c.readFrame()
	if op != wsOpText {
		c.t.Fatalf("opcode = %d, want text (%d)", op, wsOpText)
	}
	var ev watchWSEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		c.t.Fatalf("decode watch event %q: %v", payload, err)
	}
	return ev
}

func postWSJSON(t *testing.T, url string, body interface{}) *http.Response {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url, "application/json", strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func objectName(t *testing.T, ev watchWSEvent) string {
	t.Helper()
	meta, _ := ev.Object["metadata"].(map[string]interface{})
	name, _ := meta["name"].(string)
	return name
}

// TestWatchWebSocketConfigMap: a plain watch over WebSocket sends each watch
// event as one text frame with the plain JSON the chunked path writes.
func TestWatchWebSocketConfigMap(t *testing.T) {
	ts, st := newWatchWSTestServer(t)
	c := dialWatchWS(t, ts, "/api/v1/namespaces/default/configmaps?watch=true")
	c.expectSwitchingProtocols()
	if got := c.resp.Header.Get("Sec-WebSocket-Protocol"); got != "" {
		t.Fatalf("Sec-WebSocket-Protocol = %q, want none", got)
	}

	// Let serveWatch take its initial snapshot before creating the object.
	time.Sleep(100 * time.Millisecond)

	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "watched", Namespace: "default"},
		Data:       map[string]string{"key": "value"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}

	ev := c.readEvent()
	if ev.Type != "ADDED" {
		t.Fatalf("event type = %q, want ADDED", ev.Type)
	}
	if got := ev.Object["kind"]; got != "ConfigMap" {
		t.Fatalf("event object kind = %v, want ConfigMap", got)
	}
	if got := objectName(t, ev); got != "watched" {
		t.Fatalf("event object name = %q, want watched", got)
	}
}

// TestWatchWebSocketBase64Protocol: base64.binary.k8s.io is echoed and each
// message is the base64 of the JSON watch event.
func TestWatchWebSocketBase64Protocol(t *testing.T) {
	ts, st := newWatchWSTestServer(t)
	c := dialWatchWS(t, ts, "/api/v1/namespaces/default/configmaps?watch=true", watchWSBase64Protocol)
	c.expectSwitchingProtocols()
	if got := c.resp.Header.Get("Sec-WebSocket-Protocol"); got != watchWSBase64Protocol {
		t.Fatalf("Sec-WebSocket-Protocol = %q, want %q", got, watchWSBase64Protocol)
	}

	time.Sleep(100 * time.Millisecond)
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "encoded", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}

	op, payload := c.readFrame()
	if op != wsOpText {
		t.Fatalf("opcode = %d, want text (%d)", op, wsOpText)
	}
	decoded, err := base64.StdEncoding.DecodeString(string(payload))
	if err != nil {
		t.Fatalf("frame is not base64: %v (%q)", err, payload)
	}
	var ev watchWSEvent
	if err := json.Unmarshal(decoded, &ev); err != nil {
		t.Fatalf("decode base64 event %q: %v", decoded, err)
	}
	if ev.Type != "ADDED" || objectName(t, ev) != "encoded" {
		t.Fatalf("event = %+v, want ADDED encoded", ev)
	}
}

// TestWatchWebSocketOtherProtocolPlainJSON: an unrecognised subprotocol is not
// echoed and messages stay plain JSON text frames.
func TestWatchWebSocketOtherProtocolPlainJSON(t *testing.T) {
	ts, st := newWatchWSTestServer(t)
	c := dialWatchWS(t, ts, "/api/v1/namespaces/default/configmaps?watch=true", "binary.k8s.io")
	c.expectSwitchingProtocols()
	if got := c.resp.Header.Get("Sec-WebSocket-Protocol"); got != "" {
		t.Fatalf("Sec-WebSocket-Protocol = %q, want none", got)
	}

	time.Sleep(100 * time.Millisecond)
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}

	ev := c.readEvent()
	if ev.Type != "ADDED" || objectName(t, ev) != "plain" {
		t.Fatalf("event = %+v, want ADDED plain", ev)
	}
}

// TestWatchWebSocketCustomResource: serveCustomWatch works through the same
// WebSocket wrapper without any change to the custom resource handler.
func TestWatchWebSocketCustomResource(t *testing.T) {
	ts, _ := newWatchWSTestServer(t)

	resp := postWSJSON(t, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": "widgets.example.com"},
		"spec": map[string]interface{}{
			"group": "example.com",
			"scope": "Namespaced",
			"names": map[string]interface{}{
				"plural":   "widgets",
				"singular": "widget",
				"kind":     "Widget",
				"listKind": "WidgetList",
			},
			"versions": []interface{}{map[string]interface{}{
				"name":    "v1",
				"served":  true,
				"storage": true,
				"schema": map[string]interface{}{
					"openAPIV3Schema": map[string]interface{}{
						"type":                                 "object",
						"x-kubernetes-preserve-unknown-fields": true,
					},
				},
			}},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		body := readAll(t, resp)
		t.Fatalf("create CRD status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()

	c := dialWatchWS(t, ts, "/apis/example.com/v1/namespaces/default/widgets?watch=true")
	c.expectSwitchingProtocols()
	time.Sleep(100 * time.Millisecond)

	resp = postWSJSON(t, ts.URL+"/apis/example.com/v1/namespaces/default/widgets", map[string]interface{}{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]interface{}{"name": "custom-watched", "namespace": "default"},
		"spec":       map[string]interface{}{"replicas": 1},
	})
	if resp.StatusCode != http.StatusCreated {
		body := readAll(t, resp)
		t.Fatalf("create Widget status = %d: %s", resp.StatusCode, body)
	}
	resp.Body.Close()

	ev := c.readEvent()
	if ev.Type != "ADDED" {
		t.Fatalf("event type = %q, want ADDED", ev.Type)
	}
	if got := ev.Object["kind"]; got != "Widget" {
		t.Fatalf("event object kind = %v, want Widget", got)
	}
	if got := objectName(t, ev); got != "custom-watched" {
		t.Fatalf("event object name = %q, want custom-watched", got)
	}
}

// TestWatchWebSocketClientCloseCancelsHandler: a client close frame is echoed
// and cancels the request context, so the watch loop returns.
func TestWatchWebSocketClientCloseCancelsHandler(t *testing.T) {
	handlerReturned := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("watch writer does not implement http.Flusher")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		<-r.Context().Done()
		close(handlerReturned)
	})
	srv := &Server{}
	ts := httptest.NewServer(srv.watchWebSocketMiddleware(handler))
	t.Cleanup(ts.Close)

	c := dialWatchWS(t, ts, "/api/v1/namespaces/default/configmaps?watch=true")
	c.expectSwitchingProtocols()

	c.send(wsOpClose, []byte{0x03, 0xE8})
	op, payload := c.readFrame()
	if op != wsOpClose {
		t.Fatalf("opcode = %d, want close (%d)", op, wsOpClose)
	}
	if len(payload) != 2 || payload[0] != 0x03 || payload[1] != 0xE8 {
		t.Fatalf("close payload = %v, want 1000", payload)
	}

	select {
	case <-handlerReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("handler context was not cancelled after the client close frame")
	}
}

// TestWatchWebSocketRBACDenied: the watch middleware runs after
// authorization, so a user that may list but not watch gets the ordinary 403
// Status instead of an upgrade or a hang.
func TestWatchWebSocketRBACDenied(t *testing.T) {
	ca := newTestCA(t)
	ts, srv, _ := newEnforceTestServer(t, ca)

	createRoleForTest(t, srv, "demo", "configmap-read", rbacv1.PolicyRule{
		APIGroups: []string{""},
		Resources: []string{"configmaps"},
		Verbs:     []string{"get", "list"},
	})
	createRoleBindingForTest(t, srv, "demo", "alice-configmap-read", "Role", "configmap-read",
		rbacv1.Subject{Kind: "User", Name: "alice"})

	alice := tlsClient(ca.issue(t, "alice", nil))
	resp := doAsHeaders(t, alice, http.MethodGet,
		ts.URL+"/api/v1/namespaces/demo/configmaps?watch=true", nil,
		map[string][]string{
			"Connection":            {"Upgrade"},
			"Upgrade":               {"websocket"},
			"Sec-WebSocket-Version": {"13"},
			"Sec-WebSocket-Key":     {base64.StdEncoding.EncodeToString([]byte("q8s-watch-test!!"))},
		})
	if resp.StatusCode != http.StatusForbidden {
		body := readAll(t, resp)
		t.Fatalf("status = %d, want 403: %s", resp.StatusCode, body)
	}
	body := readAll(t, resp)
	if !strings.Contains(body, "Forbidden") {
		t.Fatalf("403 body does not name the denial: %s", body)
	}
}

// TestWatchWebSocketStatusBeforeEvents: a handler that answers with a Status
// before any event (here a 400 for a bad resourceVersion) gets that Status
// delivered as one watch ERROR message, then a normal close frame.
func TestWatchWebSocketStatusBeforeEvents(t *testing.T) {
	ts, _ := newWatchWSTestServer(t)
	c := dialWatchWS(t, ts, "/api/v1/nodes?watch=true&resourceVersion=not-a-number")
	c.expectSwitchingProtocols()

	ev := c.readEvent()
	if ev.Type != "ERROR" {
		t.Fatalf("event type = %q, want ERROR", ev.Type)
	}
	if got := ev.Object["kind"]; got != "Status" {
		t.Fatalf("error object kind = %v, want Status", got)
	}
	if got := ev.Object["code"]; got != float64(http.StatusBadRequest) {
		t.Fatalf("error status code = %v, want %d", got, http.StatusBadRequest)
	}

	op, payload := c.readFrame()
	if op != wsOpClose {
		t.Fatalf("opcode after error = %d, want close (%d)", op, wsOpClose)
	}
	if len(payload) != 2 || payload[0] != 0x03 || payload[1] != 0xE8 {
		t.Fatalf("close payload = %v, want 1000", payload)
	}
}
