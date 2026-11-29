package server_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tlsOptionObject(ns, name string, spec map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "TLSOption",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec":       spec,
	}
}

func http1TLSOptionSpec() map[string]interface{} {
	return map[string]interface{}{
		"minVersion":               "VersionTLS12",
		"maxVersion":               "VersionTLS13",
		"cipherSuites":             []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"},
		"curvePreferences":         []string{"CurveP256", "X25519"},
		"alpnProtocols":            []string{"http/1.1"},
		"sniStrict":                true,
		"preferServerCipherSuites": true,
	}
}

func TestTLSOptionCRUD(t *testing.T) {
	ts, dir := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions"

	resp := post(t, collection, tlsOptionObject("default", "http1", http1TLSOptionSpec()))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertKind(t, created, "TLSOption")
	metadata, _ := created["metadata"].(map[string]interface{})
	if metadata["uid"] == nil || metadata["resourceVersion"] == nil || metadata["creationTimestamp"] == nil {
		t.Fatalf("server-owned metadata missing: %v", metadata)
	}
	want := `tls:
  options:
    default-http1:
      alpnProtocols:
      - http/1.1
      cipherSuites:
      - TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
      curvePreferences:
      - CurveP256
      - X25519
      maxVersion: VersionTLS13
      minVersion: VersionTLS12
      preferServerCipherSuites: true
      sniStrict: true
`
	if got := readTraefikFile(t, dir, "tlsoption_default_http1.yaml"); got != want {
		t.Fatalf("rendered file:\n%s\nwant:\n%s", got, want)
	}

	resp = get(t, collection)
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	assertKind(t, list, "TLSOptionList")
	if items, _ := list["items"].([]interface{}); len(items) != 1 {
		t.Fatalf("expected one item, got %v", list["items"])
	}

	resp = get(t, collection+"/http1")
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = getWithAccept(t, collection, "application/json;as=Table;v=v1;g=meta.k8s.io, application/json")
	assertStatus(t, resp, http.StatusOK)
	table := decodeBody(t, resp)
	assertKind(t, table, "Table")
	if cols := tableColumnNames(t, table); len(cols) != 2 || cols[0] != "Name" || cols[1] != "Age" {
		t.Fatalf("table columns = %v", cols)
	}

	updatedSpec := http1TLSOptionSpec()
	updatedSpec["alpnProtocols"] = []string{"h2", "http/1.1"}
	resp = do(t, http.MethodPut, collection+"/http1", tlsOptionObject("default", "http1", updatedSpec))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if cfg := readTraefikFile(t, dir, "tlsoption_default_http1.yaml"); !strings.Contains(cfg, "- h2\n") {
		t.Fatalf("update did not rewrite the file:\n%s", cfg)
	}

	resp = do(t, http.MethodPatch, collection+"/http1", map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "yes"}},
		"spec":     map[string]interface{}{"alpnProtocols": []string{"http/1.1"}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, collection+"/http1")
	assertStatus(t, resp, http.StatusOK)
	got := decodeBody(t, resp)
	metadata, _ = got["metadata"].(map[string]interface{})
	labels, _ := metadata["labels"].(map[string]interface{})
	if labels["patched"] != "yes" {
		t.Fatalf("patch did not persist label: %v", metadata)
	}
	if cfg := readTraefikFile(t, dir, "tlsoption_default_http1.yaml"); !strings.Contains(cfg, "- http/1.1\n") || strings.Contains(cfg, "- h2\n") {
		t.Fatalf("patch did not rewrite the file:\n%s", cfg)
	}

	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/tlsoptions", tlsOptionObject("other", "http1", map[string]interface{}{
		"alpnProtocols": []string{"h2"},
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, ts.URL+"/apis/traefik.io/v1alpha1/tlsoptions")
	assertStatus(t, resp, http.StatusOK)
	all := decodeBody(t, resp)
	assertKind(t, all, "TLSOptionList")
	if items, _ := all["items"].([]interface{}); len(items) != 2 {
		t.Fatalf("cluster-wide list = %v", all["items"])
	}

	resp = do(t, http.MethodDelete, collection+"/http1", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if _, err := os.Stat(filepath.Join(dir, "tlsoption_default_http1.yaml")); !os.IsNotExist(err) {
		t.Fatalf("tlsoption file was not removed: %v", err)
	}
	resp = get(t, collection+"/http1")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/tlsoptions", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func TestTLSOptionValidation(t *testing.T) {
	ts, _ := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions"

	cases := []struct {
		name string
		spec map[string]interface{}
	}{
		{"bad-min-version", map[string]interface{}{"minVersion": "TLS1.2"}},
		{"bad-max-version", map[string]interface{}{"maxVersion": "VersionTLS14"}},
		{"bad-cipher", map[string]interface{}{"cipherSuites": []string{"TLS_RSA_WITH_AES_128_CBC_SHA "}}},
		{"bad-curve", map[string]interface{}{"curvePreferences": []string{"curve-p256"}}},
		{"alpn-space", map[string]interface{}{"alpnProtocols": []string{"http/1.1 h2"}}},
		{"alpn-backtick", map[string]interface{}{"alpnProtocols": []string{"http/`1.1"}}},
		{"alpn-quote", map[string]interface{}{"alpnProtocols": []string{`http/"1.1`}}},
		{"alpn-backslash", map[string]interface{}{"alpnProtocols": []string{`http/\1.1`}}},
		{"alpn-empty", map[string]interface{}{"alpnProtocols": []string{""}}},
		{"alpn-control", map[string]interface{}{"alpnProtocols": []string{"h2\n"}}},
		{"client-auth-unsupported", map[string]interface{}{
			"clientAuth": map[string]interface{}{"secretName": "client-ca"},
		}},
		{"bad-label", map[string]interface{}{"alpnProtocols": []string{"h2"}}},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := tlsOptionObject("default", fmt.Sprintf("bad-%d", i), tc.spec)
			if tc.name == "bad-label" {
				obj["metadata"].(map[string]interface{})["labels"] = map[string]interface{}{"bad label": "x"}
			}
			resp := post(t, collection, obj)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnprocessableEntity {
				body := decodeBody(t, resp)
				t.Fatalf("status = %d, want 422: %v", resp.StatusCode, body)
			}
			body := decodeBody(t, resp)
			if body["reason"] != "Invalid" {
				t.Fatalf("reason = %v", body["reason"])
			}
		})
	}

	// A patch that introduces an invalid value is rejected too, not stored.
	resp := post(t, collection, tlsOptionObject("default", "patch-invalid", map[string]interface{}{
		"alpnProtocols": []string{"h2"},
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = do(t, http.MethodPatch, collection+"/patch-invalid", map[string]interface{}{
		"spec": map[string]interface{}{"minVersion": "TLS1.2"},
	})
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}

func TestApplyTLSOptionCreateAndUpdate(t *testing.T) {
	ts, dir := ingressTestServer(t)
	url := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions/applied"

	body := `apiVersion: traefik.io/v1alpha1
kind: TLSOption
metadata:
  name: applied
  namespace: default
spec:
  alpnProtocols:
    - http/1.1
  minVersion: VersionTLS12
`
	resp := applyPatch(t, url, body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	body = strings.Replace(body, "http/1.1", "h2", 1)
	resp = applyPatch(t, url, body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	cfg := readTraefikFile(t, dir, "tlsoption_default_applied.yaml")
	if !strings.Contains(cfg, "- h2\n") || strings.Contains(cfg, "http/1.1") {
		t.Fatalf("apply update did not rewrite the file:\n%s", cfg)
	}
}

func TestIngressRouteTCPTLSOptionsReference(t *testing.T) {
	ts, dir := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

	// The referenced TLSOption may not exist yet: Traefik accepts a dangling
	// reference, so q8s stores and renders the route anyway.
	spec := tcpHostSpec("websecure", "HostSNI(`app.example.com`)")
	spec["tls"].(map[string]interface{})["options"] = map[string]interface{}{"name": "http1"}
	resp := post(t, collection, ingressRouteTCPObject("default", "app", spec))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	cfg := readTraefikFile(t, dir, "tcp_default_app.yaml")
	if !strings.Contains(cfg, "      tls:\n") || !strings.Contains(cfg, "        certResolver: le\n") || !strings.Contains(cfg, "        options: default-http1\n") {
		t.Fatalf("route did not render tls.options from its own namespace:\n%s", cfg)
	}

	crossNS := tcpHostSpec("other", "HostSNI(`other.example.com`)")
	crossNS["tls"].(map[string]interface{})["options"] = map[string]interface{}{"name": "http1", "namespace": "other"}
	resp = post(t, collection, ingressRouteTCPObject("default", "cross", crossNS))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	cfg = readTraefikFile(t, dir, "tcp_default_cross.yaml")
	if !strings.Contains(cfg, "        options: other-http1\n") {
		t.Fatalf("route did not render a cross-namespace tls.options reference:\n%s", cfg)
	}

	for _, tc := range []struct {
		name    string
		options map[string]interface{}
	}{
		{"missing-name", map[string]interface{}{"namespace": "default"}},
		{"bad-name", map[string]interface{}{"name": "bad name"}},
		{"bad-namespace", map[string]interface{}{"name": "http1", "namespace": "Bad Namespace"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := tcpHostSpec("bad", "HostSNI(`bad.example.com`)")
			bad["tls"].(map[string]interface{})["options"] = tc.options
			resp := post(t, collection, ingressRouteTCPObject("default", tc.name, bad))
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
		})
	}
}

func TestIngressTLSOptionsAnnotation(t *testing.T) {
	ts, dir := ingressTestServer(t)
	body := ingressBody("default", "tlsopts", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.tls.certresolver": "le",
		"traefik.ingress.kubernetes.io/router.tls.options":      "default-http1@kubernetescrd",
	}

	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, dir, "default", "tlsopts")
	if !strings.Contains(cfg, "      tls:\n        certResolver: \"le\"\n        options: \"default-http1@file\"\n") {
		t.Fatalf("router is missing the rewritten TLS options reference:\n%s", cfg)
	}

	// An invalid reference is refused before it reaches the YAML.
	bad := ingressBody("default", "bad-tlsopts", "bad.example.com", "myservice", 80)
	bad["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.tls.options": "evil\"\n  x: y",
	}
	resp = post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", bad)
	assertStatus(t, resp, http.StatusBadRequest)
	resp.Body.Close()
}

func TestTLSOptionDiscovery(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts.URL+"/apis/traefik.io/v1alpha1")
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	resources, _ := list["resources"].([]interface{})
	found := false
	for _, raw := range resources {
		resource, _ := raw.(map[string]interface{})
		if resource["name"] == "tlsoptions" {
			found = true
			if resource["kind"] != "TLSOption" || resource["singularName"] != "tlsoption" {
				t.Fatalf("tlsoptions discovery = %v", resource)
			}
		}
	}
	if !found {
		t.Fatalf("discovery does not list tlsoptions: %v", resources)
	}
}
