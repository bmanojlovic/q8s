package server

import (
	"bytes"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestDeletePropagationPolicyAcceptsProtobufDeleteOptions(t *testing.T) {
	orphan := metav1.DeletePropagationOrphan
	options := metav1.DeleteOptions{PropagationPolicy: &orphan}
	raw, err := options.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	unknown := runtime.Unknown{
		TypeMeta: runtime.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"},
		Raw:      raw,
	}
	envelope, err := unknown.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	body := append([]byte("k8s\x00"), envelope...)
	r := httptest.NewRequest("DELETE", "/api/v1/namespaces/default/pods/p", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/vnd.kubernetes.protobuf")
	got, err := deletePropagationPolicy(r)
	if err != nil {
		t.Fatalf("protobuf DeleteOptions: %v", err)
	}
	if got != metav1.DeletePropagationOrphan {
		t.Fatalf("policy = %q, want Orphan", got)
	}

	// An empty protobuf DeleteOptions (client.Delete with no options).
	empty, _ := (&metav1.DeleteOptions{}).Marshal()
	unknown.Raw = empty
	envelope, _ = unknown.Marshal()
	r = httptest.NewRequest("DELETE", "/api/v1/namespaces/default/pods/p", bytes.NewReader(append([]byte("k8s\x00"), envelope...)))
	if got, err := deletePropagationPolicy(r); err != nil || got != metav1.DeletePropagationBackground {
		t.Fatalf("empty protobuf DeleteOptions = %q, %v", got, err)
	}
}
