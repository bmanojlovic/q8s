package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func startNodeWatch(t *testing.T, url, accept string) <-chan metav1.WatchEvent {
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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watch %s status = %d, want 200", url, resp.StatusCode)
	}
	t.Cleanup(func() { resp.Body.Close() })

	events := make(chan metav1.WatchEvent, 16)
	go func() {
		defer close(events)
		dec := json.NewDecoder(resp.Body)
		for {
			var ev metav1.WatchEvent
			if err := dec.Decode(&ev); err != nil {
				return
			}
			events <- ev
		}
	}()
	return events
}

func nextNodeWatchEvent(t *testing.T, events <-chan metav1.WatchEvent) metav1.WatchEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("node watch stream closed early")
		}
		return ev
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for a node watch event")
	}
	return metav1.WatchEvent{}
}

func decodeNodeEvent(t *testing.T, ev metav1.WatchEvent) *corev1.Node {
	t.Helper()
	var node corev1.Node
	if err := json.Unmarshal(ev.Object.Raw, &node); err != nil {
		t.Fatalf("decode %s node event: %v", ev.Type, err)
	}
	return &node
}

func TestNodeWatchReplaysNodeAsAdded(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	hostname, _ := os.Hostname()

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&resourceVersion=0&allowWatchBookmarks=true", "")
	ev := nextNodeWatchEvent(t, events)
	if ev.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", ev.Type)
	}
	node := decodeNodeEvent(t, ev)
	if node.Name != hostname {
		t.Fatalf("node name = %q, want %q", node.Name, hostname)
	}
	if node.ResourceVersion == "" {
		t.Fatal("ADDED node has no resourceVersion")
	}
	if node.Status.NodeInfo.KubeletVersion == "" {
		t.Fatalf("node info = %+v", node.Status.NodeInfo)
	}

	// The collection's list resourceVersion must match the object's, so an
	// informer can resume a watch after listing.
	resp, err := http.Get(ts.URL + "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	var list corev1.NodeList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode node list: %v", err)
	}
	resp.Body.Close()
	if len(list.Items) != 1 || list.Items[0].Name != hostname {
		t.Fatalf("node list items = %+v", list.Items)
	}
	if list.ResourceVersion != list.Items[0].ResourceVersion {
		t.Fatalf("list resourceVersion %q != item resourceVersion %q", list.ResourceVersion, list.Items[0].ResourceVersion)
	}
}

func TestNodeWatchSendInitialEventsEndsWithBookmark(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	hostname, _ := os.Hostname()

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true&fieldSelector=metadata.name%3D"+hostname, "")
	added := nextNodeWatchEvent(t, events)
	if added.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", added.Type)
	}
	if node := decodeNodeEvent(t, added); node.Name != hostname {
		t.Fatalf("ADDED node = %q, want %q", node.Name, hostname)
	}

	bookmark := nextNodeWatchEvent(t, events)
	if bookmark.Type != "BOOKMARK" {
		t.Fatalf("second event type = %q, want BOOKMARK", bookmark.Type)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(bookmark.Object.Raw, &obj); err != nil {
		t.Fatalf("decode bookmark: %v", err)
	}
	if obj["kind"] != "Node" || obj["apiVersion"] != "v1" {
		t.Fatalf("bookmark object = %v", obj)
	}
	meta, _ := obj["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations["k8s.io/initial-events-end"] != "true" {
		t.Fatalf("bookmark annotations = %v", annotations)
	}

	// A field selector that does not match the only node must suppress the
	// ADDED event but still finish the initial state with its bookmark.
	other := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&sendInitialEvents=true&allowWatchBookmarks=true&fieldSelector=metadata.name%3Dother", "")
	only := nextNodeWatchEvent(t, other)
	if only.Type != "BOOKMARK" {
		t.Fatalf("filtered watch first event type = %q, want BOOKMARK", only.Type)
	}
}

func TestNodeWatchNamedNode(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	hostname, _ := os.Hostname()

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes/"+hostname+"?watch=true&resourceVersion=0", "")
	ev := nextNodeWatchEvent(t, events)
	if ev.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", ev.Type)
	}
	if node := decodeNodeEvent(t, ev); node.Name != hostname {
		t.Fatalf("node name = %q, want %q", node.Name, hostname)
	}
}

func TestNodeWatchModifiedWhenStatusChanges(t *testing.T) {
	oldInterval := nodeWatchRefreshInterval
	nodeWatchRefreshInterval = 20 * time.Millisecond
	t.Cleanup(func() { nodeWatchRefreshInterval = oldInterval })
	oldTTL := diskPressureTTL
	diskPressureTTL = 0
	t.Cleanup(func() { diskPressureTTL = oldTTL })

	setStatfs(t, statfsResult(10<<30, 10<<30))
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&resourceVersion=0", "")
	added := decodeNodeEvent(t, nextNodeWatchEvent(t, events))
	if conditions(added)["DiskPressure"].Status != corev1.ConditionFalse {
		t.Fatalf("initial DiskPressure = %+v", conditions(added)["DiskPressure"])
	}

	setStatfs(t, statfsResult(1<<20, 10<<30))
	ev := nextNodeWatchEvent(t, events)
	if ev.Type != "MODIFIED" {
		t.Fatalf("event type = %q, want MODIFIED", ev.Type)
	}
	modified := decodeNodeEvent(t, ev)
	if got := conditions(modified)["DiskPressure"]; got.Status != corev1.ConditionTrue || got.Reason != "KubeletHasDiskPressure" {
		t.Fatalf("DiskPressure = %+v", got)
	}
	before, err := strconv.ParseUint(added.ResourceVersion, 10, 64)
	if err != nil {
		t.Fatalf("initial resourceVersion %q: %v", added.ResourceVersion, err)
	}
	after, err := strconv.ParseUint(modified.ResourceVersion, 10, 64)
	if err != nil {
		t.Fatalf("modified resourceVersion %q: %v", modified.ResourceVersion, err)
	}
	if after <= before {
		t.Fatalf("resourceVersion did not advance: %d -> %d", before, after)
	}
}

func TestNodeWatchSendsNothingWhenNodeIsUnchanged(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&resourceVersion=0", "")
	if ev := nextNodeWatchEvent(t, events); ev.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", ev.Type)
	}
	select {
	case ev := <-events:
		t.Fatalf("unexpected event with unchanged node: %s %s", ev.Type, ev.Object.Raw)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestNodeWatchTable(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	hostname, _ := os.Hostname()

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&resourceVersion=0", "application/json;as=Table;g=meta.k8s.io;v=v1")
	ev := nextNodeWatchEvent(t, events)
	if ev.Type != "ADDED" {
		t.Fatalf("first event type = %q, want ADDED", ev.Type)
	}
	var tbl table
	if err := json.Unmarshal(ev.Object.Raw, &tbl); err != nil {
		t.Fatalf("decode table event: %v", err)
	}
	if tbl.Kind != "Table" || len(tbl.ColumnDefinitions) == 0 || len(tbl.Rows) != 1 {
		t.Fatalf("table event = %+v", tbl)
	}
	if got := tbl.Rows[0].Cells[0]; got != hostname {
		t.Fatalf("table row name = %v, want %q", got, hostname)
	}
}

func conditions(node *corev1.Node) map[corev1.NodeConditionType]corev1.NodeCondition {
	out := make(map[corev1.NodeConditionType]corev1.NodeCondition, len(node.Status.Conditions))
	for _, c := range node.Status.Conditions {
		out[c.Type] = c
	}
	return out
}

func TestNodeWatchPeriodicBookmark(t *testing.T) {
	oldInterval := nodeWatchBookmarkInterval
	nodeWatchBookmarkInterval = 20 * time.Millisecond
	t.Cleanup(func() { nodeWatchBookmarkInterval = oldInterval })

	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&allowWatchBookmarks=true", "")
	// A real node change (MODIFIED) may arrive first on a busy host; the
	// bookmark must still follow.
	ev := nextNodeWatchEvent(t, events)
	for i := 0; ev.Type == "MODIFIED" && i < 20; i++ {
		ev = nextNodeWatchEvent(t, events)
	}
	if ev.Type != "BOOKMARK" {
		t.Fatalf("event type = %q, want BOOKMARK", ev.Type)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(ev.Object.Raw, &obj); err != nil {
		t.Fatalf("decode bookmark: %v", err)
	}
	meta, _ := obj["metadata"].(map[string]interface{})
	if meta["resourceVersion"] == "" {
		t.Fatalf("bookmark metadata = %v", meta)
	}
	if annotations, _ := meta["annotations"].(map[string]interface{}); annotations != nil {
		if annotations["k8s.io/initial-events-end"] == "true" {
			t.Fatal("periodic bookmark must not carry the initial-events-end annotation")
		}
	}
}

func TestNodeWatchTimeoutSecondsClosesStream(t *testing.T) {
	s, _ := newGuardServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&timeoutSeconds=1", "")
	select {
	case ev, ok := <-events:
		if ok {
			t.Fatalf("unexpected event before timeout: %s", ev.Type)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not close after timeoutSeconds")
	}
}
