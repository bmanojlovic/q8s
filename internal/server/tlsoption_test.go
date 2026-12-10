package server_test

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"q8s/internal/server"
	"q8s/internal/store"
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
		{"client-auth-unknown-field", map[string]interface{}{
			"clientAuth": map[string]interface{}{"secretName": "client-ca"},
		}},
		{"client-auth-bad-type", clientAuthSpec([]string{"client-ca"}, "VerifyClientCert")},
		{"client-auth-verify-without-secret", clientAuthSpec(nil, "RequireAndVerifyClientCert")},
		{"client-auth-verify-if-given-without-secret", clientAuthSpec(nil, "VerifyClientCertIfGiven")},
		{"client-auth-bad-secret-name", clientAuthSpec([]string{"bad_secret"}, "RequireAnyClientCert")},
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

// clientAuthSecretBody builds a Secret body with base64-encoded data keys.
func clientAuthSecretBody(ns, name string, data map[string][]byte) map[string]interface{} {
	encoded := map[string]string{}
	for key, value := range data {
		encoded[key] = base64.StdEncoding.EncodeToString(value)
	}
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"type":       "Opaque",
		"data":       encoded,
	}
}

func putClientAuthSecret(t *testing.T, base, ns, name string, data map[string][]byte) {
	t.Helper()
	resp := do(t, http.MethodPut, base+"/api/v1/namespaces/"+ns+"/secrets/"+name, clientAuthSecretBody(ns, name, data))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func createClientAuthSecret(t *testing.T, base, ns, name string, data map[string][]byte) {
	t.Helper()
	resp := post(t, base+"/api/v1/namespaces/"+ns+"/secrets", clientAuthSecretBody(ns, name, data))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

// renderedClientAuth parses a generated TLSOption file back from YAML and
// returns the option's clientAuth block. Parsing (rather than substring
// matching) is the point: the inline PEM must survive YAML round-tripping.
func renderedClientAuth(t *testing.T, dir, ns, name, key string) (caFiles []string, authType string) {
	t.Helper()
	content := readTraefikFile(t, dir, "tlsoption_"+ns+"_"+name+".yaml")
	var doc struct {
		TLS struct {
			Options map[string]struct {
				ClientAuth struct {
					CAFiles        []string `json:"caFiles"`
					ClientAuthType string   `json:"clientAuthType"`
				} `json:"clientAuth"`
			} `json:"options"`
		} `json:"tls"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("generated file is not valid YAML: %v\n%s", err, content)
	}
	option, ok := doc.TLS.Options[key]
	if !ok {
		t.Fatalf("generated file has no option %q:\n%s", key, content)
	}
	return option.ClientAuth.CAFiles, option.ClientAuth.ClientAuthType
}

func clientAuthSpec(secretNames []string, authType string) map[string]interface{} {
	auth := map[string]interface{}{}
	if len(secretNames) > 0 {
		auth["secretNames"] = secretNames
	}
	if authType != "" {
		auth["clientAuthType"] = authType
	}
	return map[string]interface{}{"clientAuth": auth}
}

func findTLSOptionWarning(t *testing.T, st *store.Store, name, substr string) {
	t.Helper()
	for _, event := range st.AllEvents() {
		if event.InvolvedObject.Kind == "TLSOption" && event.InvolvedObject.Name == name &&
			event.Type == "Warning" && strings.Contains(event.Message, substr) {
			if event.InvolvedObject.APIVersion != "traefik.io/v1alpha1" {
				t.Fatalf("event APIVersion = %q", event.InvolvedObject.APIVersion)
			}
			return
		}
	}
	t.Fatalf("no Warning event for TLSOption %q mentioning %q: %+v", name, substr, st.AllEvents())
}

func TestTLSOptionClientAuthRendersInlineCA(t *testing.T) {
	ts, dir := ingressTestServer(t)
	caPEM, _ := genTestCert(t)
	createClientAuthSecret(t, ts.URL, "default", "client-ca", map[string][]byte{"tls.ca": caPEM})

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "mtls", clientAuthSpec([]string{"client-ca"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	caFiles, authType := renderedClientAuth(t, dir, "default", "mtls", "default-mtls")
	if authType != "RequireAndVerifyClientCert" {
		t.Fatalf("clientAuthType = %q", authType)
	}
	if len(caFiles) != 1 || caFiles[0] != string(caPEM) {
		t.Fatalf("caFiles did not carry the inline PEM: %q", caFiles)
	}
	content := readTraefikFile(t, dir, "tlsoption_default_mtls.yaml")
	if strings.Contains(content, "secretNames") {
		t.Fatalf("rendered file leaked the Secret reference:\n%s", content)
	}
}

func TestTLSOptionClientAuthCAKeyPreference(t *testing.T) {
	ts, dir := ingressTestServer(t)
	tlsCA, _ := genTestCert(t)
	caCrt, _ := genTestCert(t)

	createClientAuthSecret(t, ts.URL, "default", "both", map[string][]byte{
		"tls.ca": tlsCA,
		"ca.crt": caCrt,
	})
	createClientAuthSecret(t, ts.URL, "default", "fallback", map[string][]byte{
		"ca.crt": caCrt,
	})

	for _, tc := range []struct {
		option string
		secret string
		want   []byte
	}{
		{"prefers-tls-ca", "both", tlsCA},
		{"falls-back", "fallback", caCrt},
	} {
		resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
			tlsOptionObject("default", tc.option, clientAuthSpec([]string{tc.secret}, "RequireAndVerifyClientCert")))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		caFiles, _ := renderedClientAuth(t, dir, "default", tc.option, "default-"+tc.option)
		if len(caFiles) != 1 || caFiles[0] != string(tc.want) {
			t.Fatalf("%s: caFiles = %q, want %q", tc.option, caFiles, tc.want)
		}
	}
}

func TestTLSOptionClientAuthMissingSecretFailsClosed(t *testing.T) {
	ts, dir, st, _ := ingressTestEnv(t)

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "missing", clientAuthSpec([]string{"missing-ca"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	caFiles, authType := renderedClientAuth(t, dir, "default", "missing", "default-missing")
	if authType != "RequireAndVerifyClientCert" {
		t.Fatalf("clientAuthType was downgraded to %q", authType)
	}
	if !onlyDenyAllCA(caFiles) {
		t.Fatalf("a missing Secret must render only the deny-all CA: %q", caFiles)
	}
	findTLSOptionWarning(t, st, "missing", "missing-ca")

	// A Secret without either CA key fails closed the same way, and the
	// event names the keys it looked for.
	createClientAuthSecret(t, ts.URL, "default", "no-ca", map[string][]byte{"tls.key": []byte("not a certificate")})
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "no-key", clientAuthSpec([]string{"no-ca"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	caFiles, authType = renderedClientAuth(t, dir, "default", "no-key", "default-no-key")
	if authType != "RequireAndVerifyClientCert" || !onlyDenyAllCA(caFiles) {
		t.Fatalf("missing key did not fail closed: type=%q caFiles=%q", authType, caFiles)
	}
	findTLSOptionWarning(t, st, "no-key", "tls.ca")

	// Invalid PEM is dropped, not rendered.
	createClientAuthSecret(t, ts.URL, "default", "bad-ca", map[string][]byte{"tls.ca": []byte("not a certificate")})
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "bad-pem", clientAuthSpec([]string{"bad-ca"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	caFiles, authType = renderedClientAuth(t, dir, "default", "bad-pem", "default-bad-pem")
	if authType != "RequireAndVerifyClientCert" || !onlyDenyAllCA(caFiles) {
		t.Fatalf("invalid PEM did not fail closed: type=%q caFiles=%q", authType, caFiles)
	}
	findTLSOptionWarning(t, st, "bad-pem", "tls.ca")
}

func TestTLSOptionClientAuthSecretUpdateAndDelete(t *testing.T) {
	ts, dir, st, _ := ingressTestEnv(t)
	firstCA, _ := genTestCert(t)
	secondCA, _ := genTestCert(t)

	createClientAuthSecret(t, ts.URL, "default", "rotating-ca", map[string][]byte{"tls.ca": firstCA})
	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "rotating", clientAuthSpec([]string{"rotating-ca"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	caFiles, _ := renderedClientAuth(t, dir, "default", "rotating", "default-rotating")
	if len(caFiles) != 1 || caFiles[0] != string(firstCA) {
		t.Fatalf("initial caFiles = %q", caFiles)
	}

	putClientAuthSecret(t, ts.URL, "default", "rotating-ca", map[string][]byte{"tls.ca": secondCA})
	caFiles, _ = renderedClientAuth(t, dir, "default", "rotating", "default-rotating")
	if len(caFiles) != 1 || caFiles[0] != string(secondCA) {
		t.Fatalf("Secret update did not rewrite the CA: %q", caFiles)
	}

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/secrets/rotating-ca", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	caFiles, authType := renderedClientAuth(t, dir, "default", "rotating", "default-rotating")
	if authType != "RequireAndVerifyClientCert" {
		t.Fatalf("Secret delete downgraded clientAuthType to %q", authType)
	}
	if !onlyDenyAllCA(caFiles) {
		t.Fatalf("Secret delete left a stale CA: %q", caFiles)
	}
	findTLSOptionWarning(t, st, "rotating", "rotating-ca")
}

func TestTLSOptionClientAuthNeverRendersOtherSecretKeys(t *testing.T) {
	ts, dir := ingressTestServer(t)
	caPEM, keyPEM := genTestCert(t)
	createClientAuthSecret(t, ts.URL, "default", "full-tls", map[string][]byte{
		"tls.ca":  caPEM,
		"tls.crt": caPEM,
		"tls.key": keyPEM,
	})

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "ca-only", clientAuthSpec([]string{"full-tls"}, "RequireAndVerifyClientCert")))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), string(keyPEM)) || strings.Contains(string(content), "tls.key") {
			t.Fatalf("traefik file %s contains the Secret's tls.key:\n%s", entry.Name(), content)
		}
	}
}

// onlyDenyAllCA reports whether caFiles holds just the deny-all CA. An empty
// caFiles would make Go verify client certificates against the system roots.
func onlyDenyAllCA(caFiles []string) bool {
	return len(caFiles) == 1 && caFiles[0] == server.DenyAllClientCA()
}

// The deny-all CA is a real CA certificate (Traefik must load it) and its
// key is gone, so nothing chains to it.
func TestDenyAllClientCAParses(t *testing.T) {
	block, _ := pem.Decode([]byte(server.DenyAllClientCA()))
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatal("deny-all CA is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.IsCA {
		t.Fatalf("deny-all CA: ca=%v err=%v", cert != nil && cert.IsCA, err)
	}
	first, second := server.DenyAllClientCA(), server.DenyAllClientCA()
	if first != second {
		t.Fatal("deny-all CA changes between calls")
	}
}
