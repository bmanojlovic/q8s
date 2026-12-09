package server

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func credWithExpiry(t *testing.T, notAfter time.Time, tag string) []byte {
	t.Helper()
	data, err := json.Marshal(execCredential{
		APIVersion: "client.authentication.k8s.io/v1",
		Kind:       "ExecCredential",
		Status: execCredentialStatus{
			ClientCertificateData: tag,
			ExpirationTimestamp:   notAfter.UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestWorkloadCredCacheReusesPerObject(t *testing.T) {
	var c workloadCredCache
	ca := []byte("ca-one")
	target := workloadTarget{Ref: workloadRef{Kind: workloadKindPod, Namespace: "demo", Name: "web", UID: "uid-1"}, ServiceAccount: "worker"}
	issued := 0
	issue := func() ([]byte, error) {
		issued++
		return credWithExpiry(t, time.Now().Add(365*24*time.Hour), string(rune('a'+issued))), nil
	}

	first, fresh, err := c.get(ca, target, issue)
	if err != nil || !fresh {
		t.Fatalf("first get: fresh=%v err=%v", fresh, err)
	}
	second, fresh, err := c.get(ca, target, issue)
	if err != nil || fresh || !bytes.Equal(first, second) || issued != 1 {
		t.Fatalf("second get: fresh=%v issued=%d same=%v err=%v", fresh, issued, bytes.Equal(first, second), err)
	}

	// A recreated object (new UID), another ServiceAccount or another CA
	// never gets the cached certificate.
	for name, tc := range map[string]struct {
		ca     []byte
		target workloadTarget
	}{
		"new uid":            {ca, workloadTarget{Ref: workloadRef{Kind: workloadKindPod, Namespace: "demo", Name: "web", UID: "uid-2"}, ServiceAccount: "worker"}},
		"new serviceaccount": {ca, workloadTarget{Ref: target.Ref, ServiceAccount: "other"}},
		"rotated ca":         {[]byte("ca-two"), target},
	} {
		before := issued
		if _, fresh, err := c.get(tc.ca, tc.target, issue); err != nil || !fresh || issued != before+1 {
			t.Errorf("%s: fresh=%v issued=%d err=%v", name, fresh, issued, err)
		}
	}
}

func TestWorkloadCredCacheReissuesNearExpiry(t *testing.T) {
	var c workloadCredCache
	target := workloadTarget{Ref: workloadRef{Kind: workloadKindPod, Namespace: "demo", Name: "web", UID: "uid-1"}, ServiceAccount: "worker"}
	issued := 0
	issue := func() ([]byte, error) {
		issued++
		return credWithExpiry(t, time.Now().Add(time.Hour), "short"), nil
	}
	c.get([]byte("ca"), target, issue)
	if _, fresh, _ := c.get([]byte("ca"), target, issue); !fresh || issued != 2 {
		t.Fatalf("a credential inside the reuse margin must be re-issued: fresh=%v issued=%d", fresh, issued)
	}
}

func TestContainerLabelCacheInspectsOncePerID(t *testing.T) {
	var c containerLabelCache
	calls := 0
	inspect := func(id string) (map[string]string, error) {
		calls++
		return map[string]string{"io.kubernetes.pod.name": id}, nil
	}
	for i := 0; i < 3; i++ {
		if l, err := c.get("abc", inspect); err != nil || l["io.kubernetes.pod.name"] != "abc" {
			t.Fatalf("get abc: %v %v", l, err)
		}
	}
	if _, err := c.get("def", inspect); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("inspect calls = %d, want 2 (once per container ID)", calls)
	}
}
