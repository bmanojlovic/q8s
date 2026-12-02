package crstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func testCRD(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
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
			}},
		},
	}}
	return obj
}

func testWidget(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec":       map[string]interface{}{"replicas": int64(1)},
	}}
	return obj
}

func TestPersistenceExistsAndCorruptObject(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "crs")
	s, err := Open(dir)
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
	known, exists := s.Exists("example.com/v1", "Widget", "default", "demo", created.GetUID())
	if !known || !exists {
		t.Fatalf("Exists = %v,%v, want true,true", known, exists)
	}
	known, exists = s.Exists("example.com/v1", "Widget", "default", "demo", "other-uid")
	if !known || exists {
		t.Fatalf("Exists with wrong uid = %v,%v, want true,false", known, exists)
	}
	known, exists = s.Exists("example.com/v1", "Unknown", "default", "demo", "")
	if known || exists {
		t.Fatalf("Exists for unknown kind = %v,%v, want false,false", known, exists)
	}

	// A corrupt object file is logged and skipped, never fatal.
	corrupt := filepath.Join(dir, "objects", "example.com", "widgets", "default", "broken.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0644); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after corrupt object: %v", err)
	}
	if _, err := s2.GetObject("example.com", "widgets", "default", "demo"); err != nil {
		t.Fatalf("valid object was not loaded: %v", err)
	}
	if _, err := s2.GetObject("example.com", "widgets", "default", "broken"); err == nil {
		t.Fatal("corrupt object was loaded")
	}
	if _, err := s2.GetCRD("widgets.example.com"); err != nil {
		t.Fatalf("CRD was not loaded: %v", err)
	}
	if s2.ResourceVersion() <= s.ResourceVersion() {
		// A restart must not move the counter backwards. It may stay equal
		// when no new event happened.
		if s2.ResourceVersion() < s.ResourceVersion() {
			t.Fatalf("resourceVersion went backwards: %d < %d", s2.ResourceVersion(), s.ResourceVersion())
		}
	}

	// The file layout is the documented one.
	if _, err := os.Stat(filepath.Join(dir, "crds", "widgets.example.com.json")); err != nil {
		t.Fatalf("CRD file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "example.com", "widgets", "default", "demo.json")); err != nil {
		t.Fatalf("object file: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "rv"))
	if err != nil || len(data) == 0 {
		t.Fatalf("rv file: %v %q", err, data)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err == nil {
		t.Fatal("rv file should be a plain integer")
	}
}

// TestExistsAfterCRDDelete: once a CRD is deleted its objects are gone, so
// the garbage collector must see their kind as known and the owner missing.
func TestExistsAfterCRDDelete(t *testing.T) {
	s, err := Open("")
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
	if known, exists := s.Exists("example.com/v1", "Widget", "default", "demo", created.GetUID()); !known || !exists {
		t.Fatalf("before delete: known=%v exists=%v", known, exists)
	}
	if _, err := s.DeleteCRD("widgets.example.com"); err != nil {
		t.Fatal(err)
	}
	if known, exists := s.Exists("example.com/v1", "Widget", "default", "demo", created.GetUID()); !known || exists {
		t.Fatalf("after CRD delete: known=%v exists=%v, want true false", known, exists)
	}
	if known, _ := s.Exists("example.com/v1", "Gadget", "default", "x", "u"); known {
		t.Fatal("never registered kind reported as known")
	}
}

func clusterTestCRD(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	obj := testCRD(t)
	obj.SetName("gadgets.example.com")
	obj.Object["spec"].(map[string]interface{})["scope"] = "Cluster"
	names := obj.Object["spec"].(map[string]interface{})["names"].(map[string]interface{})
	names["plural"] = "gadgets"
	names["singular"] = "gadget"
	names["kind"] = "Gadget"
	names["listKind"] = "GadgetList"
	return obj
}

func clusterTestGadget(t *testing.T, name, namespace string) *unstructured.Unstructured {
	t.Helper()
	obj := testWidget(t, name)
	obj.SetName(name)
	obj.SetKind("Gadget")
	obj.SetNamespace(namespace)
	return obj
}

func TestClusterScopedObjectsAndExists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "crs")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCRD(clusterTestCRD(t)); err != nil {
		t.Fatal(err)
	}
	// A caller that still sets a namespace gets a canonical cluster object:
	// stored under _cluster and carrying no metadata.namespace.
	created, err := s.CreateObject("example.com", "gadgets", clusterTestGadget(t, "demo", "default"))
	if err != nil {
		t.Fatal(err)
	}
	if created.GetNamespace() != "" {
		t.Fatalf("created cluster object namespace = %q", created.GetNamespace())
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "example.com", "gadgets", "_cluster", "demo.json")); err != nil {
		t.Fatalf("cluster object file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "example.com", "gadgets", "default")); !os.IsNotExist(err) {
		t.Fatalf("cluster object stored under a namespace: %v", err)
	}
	if _, err := s.GetObject("example.com", "gadgets", "", "demo"); err != nil {
		t.Fatalf("get cluster object: %v", err)
	}

	// Exists resolves a cluster-scoped owner by name and UID, ignoring the
	// namespace of the dependent.
	for _, namespace := range []string{"", "default", "other"} {
		known, exists := s.Exists("example.com/v1", "Gadget", namespace, "demo", created.GetUID())
		if !known || !exists {
			t.Fatalf("Exists(%q) = %v,%v, want true,true", namespace, known, exists)
		}
		known, exists = s.Exists("example.com/v1", "Gadget", namespace, "demo", "other-uid")
		if !known || exists {
			t.Fatalf("Exists(%q) with wrong uid = %v,%v, want true,false", namespace, known, exists)
		}
	}

	// Namespace deletion does not touch cluster-scoped objects.
	if err := s.DeleteNamespace("default"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetObject("example.com", "gadgets", "", "demo"); err != nil {
		t.Fatalf("cluster object removed by namespace delete: %v", err)
	}

	// Restart reloads the object without a namespace.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s2.GetObject("example.com", "gadgets", "", "demo")
	if err != nil {
		t.Fatalf("get after restart: %v", err)
	}
	if loaded.GetNamespace() != "" {
		t.Fatalf("restart added namespace %q", loaded.GetNamespace())
	}
	if known, exists := s2.Exists("example.com/v1", "Gadget", "default", "demo", created.GetUID()); !known || !exists {
		t.Fatalf("Exists after restart = %v,%v", known, exists)
	}
}

func TestValidateCRDRejectsPluralNamespaces(t *testing.T) {
	obj := testCRD(t)
	names := obj.Object["spec"].(map[string]interface{})["names"].(map[string]interface{})
	names["plural"] = "namespaces"
	obj.SetName("namespaces.example.com")
	if _, err := ValidateCRD(obj); err == nil {
		t.Fatal("CRD with plural namespaces was accepted")
	}
}
