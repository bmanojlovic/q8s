package server

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// wsOpText is the WebSocket text frame opcode. Watch events are sent as text
// frames: plain JSON, or base64 of the JSON for the base64.binary.k8s.io
// subprotocol.
const wsOpText = byte(0x1)

// watchWSBase64Protocol is the subprotocol kube-apiserver uses for a watch
// whose messages carry the base64 of the JSON watch event.
const watchWSBase64Protocol = "base64.binary.k8s.io"

// wsAcceptKey returns the Sec-WebSocket-Accept value for a client key. It is
// shared by the exec/attach upgrade and the watch upgrade so both handshakes
// compute the value the same way.
func wsAcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// isWatchWebSocketRequest reports whether r is a watch that asked for the
// WebSocket transport. Exec, attach and portforward also upgrade, but are not
// watch requests; they are skipped explicitly so their handler keeps its own
// upgrade path.
func isWatchWebSocketRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Query().Get("watch") {
	case "true", "1":
	default:
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	if r.Header.Get("Sec-WebSocket-Key") == "" {
		return false
	}
	path := strings.TrimRight(r.URL.Path, "/")
	for _, suffix := range []string{"/exec", "/attach", "/portforward"} {
		if strings.HasSuffix(path, suffix) {
			return false
		}
	}
	return true
}

// watchWSProtocol returns the subprotocol to echo and whether the messages
// are base64 encoded. Only base64.binary.k8s.io changes the message format;
// every other requested protocol is ignored, and the response then carries no
// Sec-WebSocket-Protocol header and plain JSON text frames.
func watchWSProtocol(header string) (protocol string, base64Messages bool) {
	for _, p := range strings.Split(header, ",") {
		if strings.TrimSpace(p) == watchWSBase64Protocol {
			return watchWSBase64Protocol, true
		}
	}
	return "", false
}

// watchWebSocketMiddleware turns a watch request that asked for a WebSocket
// upgrade into one. It sits directly around the mux, after authentication and
// authorization, so RBAC applies to the request exactly as it does to the
// chunked watch path. Every other request is passed through untouched.
func (s *Server) watchWebSocketMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWatchWebSocketRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		s.serveWatchWebSocket(w, r, next)
	})
}

// serveWatchWebSocket upgrades the connection and runs the ordinary handler
// with a ResponseWriter adapter that turns each complete newline-terminated
// JSON line into one WebSocket text message. The handlers themselves are not
// changed: they keep writing the same watch event stream they write to a
// chunked response.
func (s *Server) serveWatchWebSocket(w http.ResponseWriter, r *http.Request, next http.Handler) {
	key := r.Header.Get("Sec-WebSocket-Key")
	protocol, base64Messages := watchWSProtocol(r.Header.Get("Sec-WebSocket-Protocol"))

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer conn.Close()

	// WebSocket handshake. The header layout is the same as the exec/attach
	// upgrade; only the optional subprotocol differs.
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAcceptKey(key) + "\r\n"
	if protocol != "" {
		resp += "Sec-WebSocket-Protocol: " + protocol + "\r\n"
	}
	resp += "\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	ws := &wsConn{w: conn}
	session := &watchWSClose{ws: ws}

	// The handler sees a context that is cancelled when the client sends a
	// close frame or the connection ends, so the watch loop returns instead
	// of streaming into a dead connection.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go serveWatchClientFrames(rw.Reader, session, cancel)

	adapter := newWatchWSWriter(ws, base64Messages)
	next.ServeHTTP(adapter, r.WithContext(ctx))

	// The handler returned (watch timeout, server shutdown, client gone, or a
	// status error before any event). Send the tail and close normally.
	adapter.finish()
	session.close([]byte{0x03, 0xE8}) // 1000 Normal Closure
}

// watchWSClose serialises the closing handshake so a client close frame and
// the close frame written when the handler returns cannot both be sent.
type watchWSClose struct {
	mu     sync.Mutex
	ws     *wsConn
	closed bool
}

func (c *watchWSClose) close(payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.ws.writeFrame(wsOpClose, payload)
}

// serveWatchClientFrames reads client frames until the connection ends. It
// answers pings and echoes a close frame before cancelling the request
// context. Watch clients send nothing but control frames.
func serveWatchClientFrames(r io.Reader, closeState *watchWSClose, cancel context.CancelFunc) {
	defer cancel()
	for {
		op, payload, err := readFrame(r)
		if err != nil {
			return
		}
		switch op {
		case wsOpClose:
			closeState.close(payload)
			return
		case wsOpPing:
			closeState.ws.pong(payload)
		}
	}
}

// watchWSWriter is the ResponseWriter given to a watch handler. It keeps the
// headers (and discards them), records the status, and buffers bytes until a
// complete line is available. Each line is one WebSocket text message.
type watchWSWriter struct {
	mu     sync.Mutex
	ws     *wsConn
	base64 bool
	header http.Header
	status int
	buf    []byte
}

func newWatchWSWriter(ws *wsConn, base64Messages bool) *watchWSWriter {
	return &watchWSWriter{ws: ws, base64: base64Messages, header: make(http.Header)}
}

func (w *watchWSWriter) Header() http.Header { return w.header }

func (w *watchWSWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}

// errorStatus reports whether the handler answered with a non-200 status
// before sending any event. Such a body is delivered as one watch ERROR
// message when it is a Status object.
func (w *watchWSWriter) errorStatus() bool {
	return w.status != 0 && w.status != http.StatusOK
}

func (w *watchWSWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.errorStatus() {
		// Hold the body until the handler returns, so it can be delivered as
		// one message instead of being mistaken for watch events.
		w.buf = append(w.buf, p...)
		return len(p), nil
	}

	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimSpace(w.buf[:i])
		w.buf = w.buf[i+1:]
		if len(line) == 0 {
			continue
		}
		w.send(line)
	}
	return len(p), nil
}

// Flush is a no-op: Write already sent every complete line, matching the
// handler's expectation that a Flush makes buffered watch events visible.
func (w *watchWSWriter) Flush() {}

// finish emits anything the handler wrote without a trailing newline and, for
// a non-200 reply, the error body as one message.
func (w *watchWSWriter) finish() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.errorStatus() {
		body := bytes.TrimSpace(w.buf)
		w.buf = nil
		if len(body) > 0 {
			w.send(watchErrorEvent(body))
		}
		return
	}
	if line := bytes.TrimSpace(w.buf); len(line) > 0 {
		w.buf = nil
		w.send(line)
	}
}

// send writes one text frame. The caller holds the writer mutex.
func (w *watchWSWriter) send(msg []byte) {
	if w.base64 {
		encoded := make([]byte, base64.StdEncoding.EncodedLen(len(msg)))
		base64.StdEncoding.Encode(encoded, msg)
		w.ws.writeFrame(wsOpText, encoded)
		return
	}
	w.ws.writeFrame(wsOpText, msg)
}

// watchErrorEvent wraps a Status body in a watch ERROR event, the way
// kube-apiserver delivers a watch that failed after the upgrade. A body that
// is not a Status object is returned unchanged.
func watchErrorEvent(body []byte) []byte {
	var status map[string]interface{}
	if err := json.Unmarshal(body, &status); err != nil {
		return body
	}
	if kind, _ := status["kind"].(string); kind != "Status" {
		return body
	}
	event, err := json.Marshal(map[string]interface{}{
		"type":   "ERROR",
		"object": status,
	})
	if err != nil {
		return body
	}
	return event
}
