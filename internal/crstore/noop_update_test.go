package crstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func noopCREvent(t *testing.T, events <-chan Event) {
	t.Helper()
	select {
	case ev, ok := <-events:
		if ok {
			t.Fatalf("unexpected watch event: %s %s", ev.Type, ev.Object.GetName())
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func noopNextCREvent(t *testing.T, events <-chan Event, want string) Event {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("watch stream closed")
		}
		if ev.Type != want {
			t.Fatalf("event type = %q, want %q", ev.Type, want)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", want)
	}
	return Event{}
}

func TestUpdateCRDAndStatusUnchangedDoNotBump(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "crs"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateCRD(testCRD(t))
	if err != nil {
		t.Fatal(err)
	}
	rv := created.GetResourceVersion()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := s.Watch(ctx, crdGroup, crdPlural, "", WatchOptions{NoStartRV: true})
	if err != nil {
		t.Fatal(err)
	}

	stored, err := s.GetCRD("widgets.example.com")
	if err != nil {
		t.Fatal(err)
	}
	before := s.ResourceVersion()
	updated, err := s.UpdateCRD(stored, stored.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetResourceVersion() != rv {
		t.Fatalf("identical CRD update changed resourceVersion %q -> %q", rv, updated.GetResourceVersion())
	}
	if s.ResourceVersion() != before {
		t.Fatalf("identical CRD update changed the store resourceVersion")
	}
	noopCREvent(t, events)

	// A status-only write with the same status is also a no-op.
	stored, err = s.GetCRD("widgets.example.com")
	if err != nil {
		t.Fatal(err)
	}
	status, ok := stored.Object["status"].(map[string]interface{})
	if !ok {
		t.Fatalf("created CRD has no status: %v", stored.Object)
	}
	before = s.ResourceVersion()
	updated, err = s.UpdateCRDStatus("widgets.example.com", deepCopyJSON(status).(map[string]interface{}), stored.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetResourceVersion() != rv {
		t.Fatalf("identical CRD status update changed resourceVersion")
	}
	if s.ResourceVersion() != before {
		t.Fatalf("identical CRD status update changed the store resourceVersion")
	}
	noopCREvent(t, events)

	// A real spec change bumps the resourceVersion, increments generation and
	// emits exactly one MODIFIED event.
	stored, err = s.GetCRD("widgets.example.com")
	if err != nil {
		t.Fatal(err)
	}
	generation := stored.GetGeneration()
	spec, _ := stored.Object["spec"].(map[string]interface{})
	names, _ := spec["names"].(map[string]interface{})
	names["shortNames"] = []interface{}{"wdg"}
	changed, err := s.UpdateCRD(stored, stored.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	if changed.GetResourceVersion() == rv {
		t.Fatal("real CRD change kept resourceVersion")
	}
	if changed.GetGeneration() != generation+1 {
		t.Fatalf("generation = %d, want %d", changed.GetGeneration(), generation+1)
	}
	noopNextCREvent(t, events, "MODIFIED")

	// A real status change is one MODIFIED event as well.
	status, _ = changed.Object["status"].(map[string]interface{})
	status["storedVersions"] = []interface{}{"v1", "v1beta1"}
	statusChanged, err := s.UpdateCRDStatus("widgets.example.com", status, changed.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	if statusChanged.GetResourceVersion() == changed.GetResourceVersion() {
		t.Fatal("real CRD status change kept resourceVersion")
	}
	noopNextCREvent(t, events, "MODIFIED")
}

func TestUpdateObjectAndStatusUnchangedDoNotBump(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "crs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCRD(testCRD(t)); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateObject("example.com", "widgets", testWidget(t, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	rv := created.GetResourceVersion()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := s.Watch(ctx, "example.com", "widgets", "default", WatchOptions{NoStartRV: true})
	if err != nil {
		t.Fatal(err)
	}

	stored, err := s.GetObject("example.com", "widgets", "default", "demo")
	if err != nil {
		t.Fatal(err)
	}
	before := s.ResourceVersion()
	updated, err := s.UpdateObject("example.com", "widgets", stored, UpdateOptions{
		ExpectedRV: stored.GetResourceVersion(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetResourceVersion() != rv {
		t.Fatalf("identical object update changed resourceVersion %q -> %q", rv, updated.GetResourceVersion())
	}
	if s.ResourceVersion() != before {
		t.Fatalf("identical object update changed the store resourceVersion")
	}
	noopCREvent(t, events)

	// A status write with the same status is a no-op.
	stored, err = s.GetObject("example.com", "widgets", "default", "demo")
	if err != nil {
		t.Fatal(err)
	}
	updated, err = s.UpdateObject("example.com", "widgets", stored, UpdateOptions{
		ExpectedRV: stored.GetResourceVersion(),
		StatusOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetResourceVersion() != rv {
		t.Fatalf("identical status update changed resourceVersion")
	}
	noopCREvent(t, events)

	// A real spec change bumps resourceVersion and generation, once.
	stored, err = s.GetObject("example.com", "widgets", "default", "demo")
	if err != nil {
		t.Fatal(err)
	}
	generation := stored.GetGeneration()
	if err := unstructured.SetNestedField(stored.Object, int64(2), "spec", "replicas"); err != nil {
		t.Fatal(err)
	}
	changed, err := s.UpdateObject("example.com", "widgets", stored, UpdateOptions{
		ExpectedRV: stored.GetResourceVersion(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed.GetResourceVersion() == rv {
		t.Fatal("real object change kept resourceVersion")
	}
	if changed.GetGeneration() != generation+1 {
		t.Fatalf("generation = %d, want %d", changed.GetGeneration(), generation+1)
	}
	noopNextCREvent(t, events, "MODIFIED")

	// A real status change is one MODIFIED event.
	stored, err = s.GetObject("example.com", "widgets", "default", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(stored.Object, "ready", "status", "state"); err != nil {
		t.Fatal(err)
	}
	statusChanged, err := s.UpdateObject("example.com", "widgets", stored, UpdateOptions{
		ExpectedRV: stored.GetResourceVersion(),
		StatusOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if statusChanged.GetResourceVersion() == changed.GetResourceVersion() {
		t.Fatal("real status change kept resourceVersion")
	}
	noopNextCREvent(t, events, "MODIFIED")
}

func TestNoOpUpdatesAfterReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "crs")
	s1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	crd, err := s1.CreateCRD(testCRD(t))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := s1.CreateObject("example.com", "widgets", testWidget(t, "demo"))
	if err != nil {
		t.Fatal(err)
	}

	// Numbers loaded from disk are float64, while the metadata setters write
	// int64. An unchanged update after a restart must still compare equal.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	storedObj, err := s2.GetObject("example.com", "widgets", "default", "demo")
	if err != nil {
		t.Fatal(err)
	}
	before := s2.ResourceVersion()
	updated, err := s2.UpdateObject("example.com", "widgets", storedObj, UpdateOptions{
		ExpectedRV: storedObj.GetResourceVersion(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetResourceVersion() != obj.GetResourceVersion() {
		t.Fatalf("object update after reload changed resourceVersion %q -> %q", obj.GetResourceVersion(), updated.GetResourceVersion())
	}
	if s2.ResourceVersion() != before {
		t.Fatal("object update after reload changed the store resourceVersion")
	}

	storedCRD, err := s2.GetCRD("widgets.example.com")
	if err != nil {
		t.Fatal(err)
	}
	before = s2.ResourceVersion()
	updatedCRD, err := s2.UpdateCRD(storedCRD, storedCRD.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	if updatedCRD.GetResourceVersion() != crd.GetResourceVersion() {
		t.Fatalf("CRD update after reload changed resourceVersion %q -> %q", crd.GetResourceVersion(), updatedCRD.GetResourceVersion())
	}
	if s2.ResourceVersion() != before {
		t.Fatal("CRD update after reload changed the store resourceVersion")
	}
}
