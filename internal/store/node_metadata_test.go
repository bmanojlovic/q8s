package store_test

import (
	"errors"
	"reflect"
	"testing"

	"q8s/internal/store"
)

func TestNodeMetadataPersistsAcrossReload(t *testing.T) {
	st, file := newFileStore(t)

	labels := map[string]string{"example.com/x": "1"}
	annotations := map[string]string{"example.com/note": "demo-node"}
	if err := st.SetNodeMetadata(labels, annotations); err != nil {
		t.Fatalf("SetNodeMetadata: %v", err)
	}

	loaded, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(loaded.Close)

	if got := loaded.NodeLabels(); !reflect.DeepEqual(got, labels) {
		t.Fatalf("loaded labels = %v, want %v", got, labels)
	}
	if got := loaded.NodeAnnotations(); !reflect.DeepEqual(got, annotations) {
		t.Fatalf("loaded annotations = %v, want %v", got, annotations)
	}

	// The getter must return a copy, so changing it cannot change the store.
	labels["example.com/x"] = "changed"
	if got := st.NodeLabels()["example.com/x"]; got != "1" {
		t.Fatalf("stored label = %q after changing the caller's map, want 1", got)
	}
}

func TestNodeMetadataFailedSaveKeepsOldValue(t *testing.T) {
	st, file := newFileStore(t)

	oldLabels := map[string]string{"example.com/x": "1"}
	oldAnnotations := map[string]string{"example.com/note": "before"}
	if err := st.SetNodeMetadata(oldLabels, oldAnnotations); err != nil {
		t.Fatalf("SetNodeMetadata: %v", err)
	}

	breakDataDir(t, file)

	err := st.SetNodeMetadata(map[string]string{"example.com/x": "2"}, map[string]string{"example.com/note": "after"})
	if !errors.Is(err, store.ErrPersist) {
		t.Fatalf("SetNodeMetadata error = %v, want one wrapping ErrPersist", err)
	}
	if got := st.NodeLabels(); !reflect.DeepEqual(got, oldLabels) {
		t.Fatalf("labels after failed save = %v, want %v", got, oldLabels)
	}
	if got := st.NodeAnnotations(); !reflect.DeepEqual(got, oldAnnotations) {
		t.Fatalf("annotations after failed save = %v, want %v", got, oldAnnotations)
	}
}
