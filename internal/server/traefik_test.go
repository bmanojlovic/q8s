package server_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q8s/internal/names"
	"q8s/internal/server"
	"q8s/internal/store"
)

func middlewareObject(ns, name string, spec map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec":       spec,
	}
}

func ingressRouteTCPObject(ns, name string, spec map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "IngressRouteTCP",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec":       spec,
	}
}

func tcpSpec(entryPoint, svcName string, port interface{}) map[string]interface{} {
	return map[string]interface{}{
		"entryPoints": []interface{}{entryPoint},
		"routes": []interface{}{map[string]interface{}{
			"match": "HostSNI(`*`)",
			"services": []interface{}{map[string]interface{}{
				"name": svcName,
				"port": port,
			}},
		}},
	}
}

func tcpHostSpec(entryPoint, match string) map[string]interface{} {
	return map[string]interface{}{
		"entryPoints": []interface{}{entryPoint},
		"routes": []interface{}{map[string]interface{}{
			"match": match,
			"services": []interface{}{map[string]interface{}{
				"name": "app",
				"port": 8443,
			}},
		}},
		"tls": map[string]interface{}{"certResolver": "le"},
	}
}

func getWithAccept(t *testing.T, url, accept string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", accept)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func readTraefikFile(t *testing.T, dir, filename string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil {
		t.Fatalf("read traefik file %s: %v", filename, err)
	}
	return string(b)
}

func TestMiddlewareCRUD(t *testing.T) {
	ts, dir := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/middlewares"

	resp := post(t, collection, middlewareObject("default", "allow", map[string]interface{}{
		"ipAllowList": map[string]interface{}{"sourceRange": []string{"203.0.113.7/32"}},
	}))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertKind(t, created, "Middleware")
	metadata, _ := created["metadata"].(map[string]interface{})
	if metadata["uid"] == nil || metadata["resourceVersion"] == nil || metadata["creationTimestamp"] == nil {
		t.Fatalf("server-owned metadata missing: %v", metadata)
	}
	readTraefikFile(t, dir, "middleware_default_allow.yaml")

	resp = get(t, collection)
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	assertKind(t, list, "MiddlewareList")
	if items, _ := list["items"].([]interface{}); len(items) != 1 {
		t.Fatalf("expected one item, got %v", list["items"])
	}

	resp = get(t, collection+"/allow")
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = getWithAccept(t, collection, "application/json;as=Table;v=v1;g=meta.k8s.io, application/json")
	assertStatus(t, resp, http.StatusOK)
	table := decodeBody(t, resp)
	assertKind(t, table, "Table")
	columns, _ := table["columnDefinitions"].([]interface{})
	if len(columns) != 2 {
		t.Fatalf("expected NAME and AGE columns, got %v", columns)
	}
	if columns[0].(map[string]interface{})["name"] != "Name" || columns[1].(map[string]interface{})["name"] != "Age" {
		t.Fatalf("unexpected table columns: %v", columns)
	}

	resp = do(t, http.MethodPut, collection+"/allow", middlewareObject("default", "allow", map[string]interface{}{
		"redirectRegex": map[string]interface{}{"regex": "^https://www\\.example\\.com/(.*)", "replacement": "https://example.com/${1}"},
	}))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if cfg := readTraefikFile(t, dir, "middleware_default_allow.yaml"); !strings.Contains(cfg, "redirectRegex:") {
		t.Fatalf("PUT did not rewrite the file:\n%s", cfg)
	}

	resp = do(t, http.MethodPatch, collection+"/allow", map[string]interface{}{
		"spec": map[string]interface{}{
			"redirectRegex": map[string]interface{}{"permanent": true},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, collection+"/allow")
	assertStatus(t, resp, http.StatusOK)
	got := decodeBody(t, resp)
	spec, _ := got["spec"].(map[string]interface{})
	redirect, _ := spec["redirectRegex"].(map[string]interface{})
	if redirect["permanent"] != true || redirect["replacement"] != "https://example.com/${1}" {
		t.Fatalf("merge patch did not merge redirectRegex: %v", redirect)
	}

	// Cluster-wide list sees objects from every namespace.
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/middlewares", middlewareObject("other", "allow2", map[string]interface{}{
		"headers": map[string]interface{}{"frameDeny": true},
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, ts.URL+"/apis/traefik.io/v1alpha1/middlewares")
	assertStatus(t, resp, http.StatusOK)
	all := decodeBody(t, resp)
	assertKind(t, all, "MiddlewareList")
	if items, _ := all["items"].([]interface{}); len(items) != 2 {
		t.Fatalf("cluster-wide list = %v", all["items"])
	}

	resp = do(t, http.MethodDelete, collection+"/allow", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if _, err := os.Stat(filepath.Join(dir, "middleware_default_allow.yaml")); !os.IsNotExist(err) {
		t.Fatalf("middleware file was not removed: %v", err)
	}
	resp = get(t, collection+"/allow")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	// deletecollection
	resp = do(t, http.MethodDelete, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/middlewares", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

// TestTraefikLegacyFilesRemovedOnWriteAndDelete: writing an object removes
// its pre-upgrade file, and deleting it removes both names.
func TestTraefikLegacyFilesRemovedOnWriteAndDelete(t *testing.T) {
	ts, dir := ingressTestServer(t)

	writeLegacy := func(filename string) string {
		t.Helper()
		path := filepath.Join(dir, filename)
		if err := os.WriteFile(path, []byte("stale: true\n"), 0644); err != nil {
			t.Fatalf("write legacy %s: %v", filename, err)
		}
		return path
	}
	assertGone := func(path string) {
		t.Helper()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s was not removed, stat err=%v", path, err)
		}
	}

	// Ingress
	ingress := ingressBody("default", "web", "example.com", "myservice", 80)
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", ingress)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	legacyIngress := writeLegacy(names.LegacyHost(names.KindIngressFile, "default", "web"))
	resp = do(t, http.MethodPut, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/web", ingress)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyIngress)
	readTraefikFile(t, dir, names.Host(names.KindIngressFile, "default", "web"))

	legacyIngress = writeLegacy(names.LegacyHost(names.KindIngressFile, "default", "web"))
	resp = do(t, http.MethodDelete, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses/web", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyIngress)
	if _, err := os.Stat(filepath.Join(dir, names.Host(names.KindIngressFile, "default", "web"))); !os.IsNotExist(err) {
		t.Fatalf("new ingress file survived delete, stat err=%v", err)
	}

	// Middleware, whose object key deliberately stays <ns>-<name>.
	mw := middlewareObject("default", "allow", map[string]interface{}{
		"ipAllowList": map[string]interface{}{"sourceRange": []string{"203.0.113.7/32"}},
	})
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/middlewares"
	resp = post(t, collection, mw)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	legacyMW := writeLegacy(names.LegacyHost(names.KindMiddlewareFile, "default", "allow"))
	resp = do(t, http.MethodPut, collection+"/allow", mw)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyMW)
	if cfg := readTraefikFile(t, dir, names.Host(names.KindMiddlewareFile, "default", "allow")); !strings.Contains(cfg, "default-allow:") {
		t.Fatalf("middleware object key changed:\n%s", cfg)
	}

	legacyMW = writeLegacy(names.LegacyHost(names.KindMiddlewareFile, "default", "allow"))
	resp = do(t, http.MethodDelete, collection+"/allow", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyMW)
	if _, err := os.Stat(filepath.Join(dir, names.Host(names.KindMiddlewareFile, "default", "allow"))); !os.IsNotExist(err) {
		t.Fatalf("new middleware file survived delete, stat err=%v", err)
	}

	// IngressRouteTCP
	irt := ingressRouteTCPObject("default", "smtp", tcpSpec("smtp", "mail", 25))
	tcpCollection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"
	resp = post(t, tcpCollection, irt)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	legacyTCP := writeLegacy(names.LegacyHost(names.KindIngressRouteTCPFile, "default", "smtp"))
	resp = do(t, http.MethodPut, tcpCollection+"/smtp", irt)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyTCP)
	readTraefikFile(t, dir, names.Host(names.KindIngressRouteTCPFile, "default", "smtp"))

	legacyTCP = writeLegacy(names.LegacyHost(names.KindIngressRouteTCPFile, "default", "smtp"))
	resp = do(t, http.MethodDelete, tcpCollection+"/smtp", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	assertGone(legacyTCP)
	if _, err := os.Stat(filepath.Join(dir, names.Host(names.KindIngressRouteTCPFile, "default", "smtp"))); !os.IsNotExist(err) {
		t.Fatalf("new TCP file survived delete, stat err=%v", err)
	}
}

func TestIngressRouteTCPCRUD(t *testing.T) {
	ts, dir := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

	resp := post(t, collection, ingressRouteTCPObject("default", "smtp", tcpSpec("smtp", "stalwart", 25)))
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertKind(t, created, "IngressRouteTCP")
	readTraefikFile(t, dir, "tcp_default_smtp.yaml")

	resp = get(t, collection)
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	assertKind(t, list, "IngressRouteTCPList")
	if items, _ := list["items"].([]interface{}); len(items) != 1 {
		t.Fatalf("expected one item, got %v", list["items"])
	}

	resp = get(t, collection+"/smtp")
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = getWithAccept(t, collection, "application/json;as=Table;v=v1;g=meta.k8s.io, application/json")
	assertStatus(t, resp, http.StatusOK)
	table := decodeBody(t, resp)
	assertKind(t, table, "Table")
	columns, _ := table["columnDefinitions"].([]interface{})
	if len(columns) != 2 {
		t.Fatalf("expected NAME and AGE columns, got %v", columns)
	}

	resp = do(t, http.MethodPut, collection+"/smtp", ingressRouteTCPObject("default", "smtp", tcpSpec("smtps", "stalwart", 465)))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = do(t, http.MethodPatch, collection+"/smtp", map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = get(t, collection+"/smtp")
	assertStatus(t, resp, http.StatusOK)
	got := decodeBody(t, resp)
	metadata, _ := got["metadata"].(map[string]interface{})
	labels, _ := metadata["labels"].(map[string]interface{})
	if labels["patched"] != "yes" {
		t.Fatalf("patch did not persist label: %v", metadata)
	}

	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/ingressroutetcps", ingressRouteTCPObject("other", "imaps", tcpSpec("imaps", "stalwart", 993)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = get(t, ts.URL+"/apis/traefik.io/v1alpha1/ingressroutetcps")
	assertStatus(t, resp, http.StatusOK)
	all := decodeBody(t, resp)
	assertKind(t, all, "IngressRouteTCPList")
	if items, _ := all["items"].([]interface{}); len(items) != 2 {
		t.Fatalf("cluster-wide list = %v", all["items"])
	}

	resp = do(t, http.MethodDelete, collection+"/smtp", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if _, err := os.Stat(filepath.Join(dir, "tcp_default_smtp.yaml")); !os.IsNotExist(err) {
		t.Fatalf("tcp file was not removed: %v", err)
	}
	resp = get(t, collection+"/smtp")
	assertStatus(t, resp, http.StatusNotFound)
	resp.Body.Close()

	resp = do(t, http.MethodDelete, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/other/ingressroutetcps", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func TestIngressRouteTCPEntryPointConflict(t *testing.T) {
	ts, _ := ingressTestServer(t)
	first := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"
	second := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/other/ingressroutetcps"

	resp := post(t, first, ingressRouteTCPObject("default", "smtp", tcpSpec("smtp", "stalwart", 25)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = post(t, second, ingressRouteTCPObject("other", "smtp-other", tcpSpec("smtp", "stalwart", 25)))
	assertStatus(t, resp, http.StatusConflict)
	reason := decodeBody(t, resp)
	if reason["reason"] != "Conflict" {
		t.Fatalf("conflict reason = %v", reason["reason"])
	}

	// Another entrypoint is fine.
	resp = post(t, second, ingressRouteTCPObject("other", "imaps", tcpSpec("imaps", "stalwart", 993)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	// Updating the first object onto the second namespace's entrypoint conflicts.
	resp = do(t, http.MethodPut, first+"/smtp", ingressRouteTCPObject("default", "smtp", tcpSpec("imaps", "stalwart", 25)))
	assertStatus(t, resp, http.StatusConflict)
	resp.Body.Close()

	// The failed update did not change the stored object.
	resp = get(t, first+"/smtp")
	assertStatus(t, resp, http.StatusOK)
	got := decodeBody(t, resp)
	spec, _ := got["spec"].(map[string]interface{})
	entryPoints, _ := spec["entryPoints"].([]interface{})
	if len(entryPoints) != 1 || entryPoints[0] != "smtp" {
		t.Fatalf("failed conflict check mutated the object: %v", spec)
	}

	// Deleting the owner frees the entrypoint.
	resp = do(t, http.MethodDelete, second+"/imaps", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	resp = do(t, http.MethodPut, first+"/smtp", ingressRouteTCPObject("default", "smtp", tcpSpec("imaps", "stalwart", 25)))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func TestIngressRouteTCPHostSNITermination(t *testing.T) {
	ts, dir := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/demo/ingressroutetcps"

	spec := map[string]interface{}{
		"entryPoints": []interface{}{"websecure"},
		"routes": []interface{}{map[string]interface{}{
			"match": "HostSNI(`app.example.com`)",
			"services": []interface{}{map[string]interface{}{
				"name":          "app",
				"port":          8443,
				"proxyProtocol": map[string]interface{}{"version": 2},
			}},
		}},
		"tls": map[string]interface{}{
			"certResolver": "le",
			"domains": []interface{}{map[string]interface{}{
				"main": "app.example.com",
				"sans": []interface{}{"www.example.com", "*.example.com"},
			}},
		},
	}
	resp := post(t, collection, ingressRouteTCPObject("demo", "app", spec))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	want := `tcp:
  routers:
    demo_app_0:
      entryPoints:
      - websecure
      rule: HostSNI(` + "`app.example.com`" + `)
      service: demo_app_0
      tls:
        certResolver: le
        domains:
        - main: app.example.com
          sans:
          - www.example.com
          - '*.example.com'
  serversTransports:
    demo_app_0:
      proxyProtocol:
        version: 2
  services:
    demo_app_0:
      loadBalancer:
        servers: []
        serversTransport: demo_app_0
`
	if got := readTraefikFile(t, dir, "tcp_demo_app.yaml"); got != want {
		t.Fatalf("rendered TCP file:\n%s\nwant:\n%s", got, want)
	}
}

func TestIngressRouteTCPTLSAndHostValidation(t *testing.T) {
	ts, _ := ingressTestServer(t)
	collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

	withHost := func(match string, withTLS bool) map[string]interface{} {
		spec := tcpHostSpec("websecure", match)
		if !withTLS {
			delete(spec, "tls")
		}
		return spec
	}
	withTLS := func(tls map[string]interface{}) map[string]interface{} {
		spec := withHost("HostSNI(`app.example.com`)", false)
		spec["tls"] = tls
		return spec
	}

	cases := []struct {
		name string
		spec map[string]interface{}
	}{
		{"bad-cert-resolver", withTLS(map[string]interface{}{"certResolver": "bad resolver"})},
		{"bad-domain-main", withTLS(map[string]interface{}{
			"certResolver": "le",
			"domains":      []interface{}{map[string]interface{}{"main": "under_score.example.com"}},
		})},
		{"empty-domain-main", withTLS(map[string]interface{}{
			"certResolver": "le",
			"domains":      []interface{}{map[string]interface{}{"main": ""}},
		})},
		{"bad-domain-san", withTLS(map[string]interface{}{
			"certResolver": "le",
			"domains": []interface{}{map[string]interface{}{
				"main": "app.example.com",
				"sans": []interface{}{"bad host"},
			}},
		})},
		{"host-sni-backtick", withHost("HostSNI(`app`.example.com`)", true)},
		{"host-sni-newline", withHost("HostSNI(`app.example.com\n`)", true)},
		{"host-sni-regexp", withHost("HostSNIRegexp(`app.example.com`)", true)},
		{"host-sni-client-ip", withHost("HostSNI(`a.example.com`) && ClientIP(`192.0.2.1`)", true)},
		{"host-sni-empty-list", withHost("HostSNI()", true)},
		{"host-sni-no-tls", withHost("HostSNI(`app.example.com`)", false)},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("bad-host-%d", i)
			resp := post(t, collection, ingressRouteTCPObject("default", name, tc.spec))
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
}

func TestIngressRouteTCPHostSNIConflicts(t *testing.T) {
	postHost := func(t *testing.T, collection, name, match string) *http.Response {
		t.Helper()
		return post(t, collection, ingressRouteTCPObject("default", name, tcpHostSpec("websecure", match)))
	}

	t.Run("catch-all versus host", func(t *testing.T) {
		ts, _ := ingressTestServer(t)
		collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

		resp := post(t, collection, ingressRouteTCPObject("default", "catchall", tcpSpec("websecure", "app", 8443)))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()

		resp = postHost(t, collection, "app", "HostSNI(`app.example.com`)")
		assertStatus(t, resp, http.StatusConflict)
		body := decodeBody(t, resp)
		if body["reason"] != "Conflict" || !strings.Contains(fmt.Sprint(body["message"]), "catch-all") {
			t.Fatalf("conflict response = %v", body)
		}
	})

	t.Run("different hosts", func(t *testing.T) {
		ts, _ := ingressTestServer(t)
		collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

		resp := postHost(t, collection, "app", "HostSNI(`app.example.com`)")
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		resp = postHost(t, collection, "mail", "HostSNI(`mail.example.com`)")
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	})

	t.Run("same host", func(t *testing.T) {
		ts, _ := ingressTestServer(t)
		collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

		resp := postHost(t, collection, "app", "HostSNI(`app.example.com`)")
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		resp = postHost(t, collection, "app-again", "HostSNI(`app.example.com`, `mail.example.com`)")
		assertStatus(t, resp, http.StatusConflict)
		body := decodeBody(t, resp)
		if body["reason"] != "Conflict" || !strings.Contains(fmt.Sprint(body["message"]), "app.example.com") {
			t.Fatalf("conflict response = %v", body)
		}
	})

	t.Run("same host different case", func(t *testing.T) {
		ts, _ := ingressTestServer(t)
		collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

		resp := postHost(t, collection, "app", "HostSNI(`app.example.com`)")
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
		resp = postHost(t, collection, "app-upper", "HostSNI(`APP.EXAMPLE.COM`)")
		assertStatus(t, resp, http.StatusConflict)
		resp.Body.Close()
	})

	t.Run("different entrypoints", func(t *testing.T) {
		ts, _ := ingressTestServer(t)
		collection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

		resp := postHost(t, collection, "app", "HostSNI(`app.example.com`)")
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()

		spec := tcpHostSpec("othersecure", "HostSNI(`app.example.com`)")
		resp = post(t, collection, ingressRouteTCPObject("default", "app-other", spec))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	})
}

func TestApplyMiddlewareCreateAndUpdate(t *testing.T) {
	ts, dir := ingressTestServer(t)
	url := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/middlewares/applied"

	body := `apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: applied
  namespace: default
  labels:
    app: demo
spec:
  ipAllowList:
    sourceRange:
      - 10.0.0.0/8
`
	resp := applyPatch(t, url, body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	created := decodeBody(t, resp)
	spec, _ := created["spec"].(map[string]interface{})
	allow, _ := spec["ipAllowList"].(map[string]interface{})
	if ranges, _ := allow["sourceRange"].([]interface{}); len(ranges) != 1 || ranges[0] != "10.0.0.0/8" {
		t.Fatalf("apply create spec = %v", spec)
	}

	body = strings.Replace(body, "10.0.0.0/8", "192.168.0.0/16", 1)
	resp = applyPatch(t, url+"?fieldManager=Terraform&force=false", body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	spec, _ = updated["spec"].(map[string]interface{})
	allow, _ = spec["ipAllowList"].(map[string]interface{})
	if ranges, _ := allow["sourceRange"].([]interface{}); len(ranges) != 1 || ranges[0] != "192.168.0.0/16" {
		t.Fatalf("apply update spec = %v", spec)
	}
	if cfg := readTraefikFile(t, dir, "middleware_default_applied.yaml"); !strings.Contains(cfg, "192.168.0.0/16") {
		t.Fatalf("apply update did not rewrite the file:\n%s", cfg)
	}
}

func TestTraefikAPIRejectsInvalidObjects(t *testing.T) {
	ts, _ := ingressTestServer(t)
	mwCollection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/middlewares"
	irtCollection := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps"

	validTCP := func(name string) map[string]interface{} {
		return tcpSpec("smtp", "stalwart", 25)
	}
	twoServices := func() map[string]interface{} {
		spec := tcpSpec("smtp", "stalwart", 25)
		route := spec["routes"].([]interface{})[0].(map[string]interface{})
		route["services"] = []interface{}{
			map[string]interface{}{"name": "stalwart", "port": 25},
			map[string]interface{}{"name": "stalwart2", "port": 26},
		}
		return spec
	}
	withTLS := func(tls map[string]interface{}) map[string]interface{} {
		spec := validTCP("tls")
		spec["tls"] = tls
		return spec
	}
	withRouteField := func(key string, value interface{}) map[string]interface{} {
		spec := validTCP("routefield")
		route := spec["routes"].([]interface{})[0].(map[string]interface{})
		route[key] = value
		return spec
	}
	withProxy := func(version int) map[string]interface{} {
		spec := validTCP("proxy")
		route := spec["routes"].([]interface{})[0].(map[string]interface{})
		svc := route["services"].([]interface{})[0].(map[string]interface{})
		svc["proxyProtocol"] = map[string]interface{}{"version": version}
		return spec
	}

	cases := []struct {
		name string
		kind string
		spec map[string]interface{}
	}{
		{"middleware-zero-types", "Middleware", map[string]interface{}{}},
		{"middleware-two-types", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{"10.0.0.0/8"}},
			"headers":     map[string]interface{}{"frameDeny": true},
		}},
		{"middleware-empty-source-range", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{}},
		}},
		{"middleware-no-source-range", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{},
		}},
		{"middleware-bad-source-range", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{"not-an-ip"}},
		}},
		{"middleware-bad-excluded-ip", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{
				"sourceRange": []string{"10.0.0.0/8"},
				"ipStrategy":  map[string]interface{}{"excludedIPs": []string{"999.1.1.1"}},
			},
		}},
		{"middleware-negative-depth", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{
				"sourceRange": []string{"10.0.0.0/8"},
				"ipStrategy":  map[string]interface{}{"depth": -1},
			},
		}},
		{"middleware-bad-regex", "Middleware", map[string]interface{}{
			"redirectRegex": map[string]interface{}{"regex": "("},
		}},
		{"middleware-empty-regex", "Middleware", map[string]interface{}{
			"redirectRegex": map[string]interface{}{"replacement": "https://example.com"},
		}},
		{"middleware-bad-scheme", "Middleware", map[string]interface{}{
			"redirectScheme": map[string]interface{}{"scheme": "ftp"},
		}},
		{"middleware-bad-port", "Middleware", map[string]interface{}{
			"redirectScheme": map[string]interface{}{"scheme": "https", "port": "44a"},
		}},
		{"middleware-bad-header-name", "Middleware", map[string]interface{}{
			"headers": map[string]interface{}{"customRequestHeaders": map[string]string{"Bad Header": "x"}},
		}},
		{"middleware-crlf-header-value", "Middleware", map[string]interface{}{
			"headers": map[string]interface{}{"customResponseHeaders": map[string]string{"X-Test": "a\r\nInjected: yes"}},
		}},
		{"middleware-nul-header-value", "Middleware", map[string]interface{}{
			"headers": map[string]interface{}{"customResponseHeaders": map[string]string{"X-Test": "a\x00b"}},
		}},
		{"middleware-two-new-types", "Middleware", map[string]interface{}{
			"replacePath": map[string]interface{}{"path": "/new"},
			"addPrefix":   map[string]interface{}{"prefix": "/base"},
		}},
		{"middleware-replace-path-missing", "Middleware", map[string]interface{}{
			"replacePath": map[string]interface{}{},
		}},
		{"middleware-replace-path-no-slash", "Middleware", map[string]interface{}{
			"replacePath": map[string]interface{}{"path": "new"},
		}},
		{"middleware-replace-path-control-char", "Middleware", map[string]interface{}{
			"replacePath": map[string]interface{}{"path": "/new\x01"},
		}},
		{"middleware-replace-path-regex-missing", "Middleware", map[string]interface{}{
			"replacePathRegex": map[string]interface{}{"replacement": "/new"},
		}},
		{"middleware-replace-path-regex-bad", "Middleware", map[string]interface{}{
			"replacePathRegex": map[string]interface{}{"regex": "(", "replacement": "/new"},
		}},
		{"middleware-replace-path-regex-control-char", "Middleware", map[string]interface{}{
			"replacePathRegex": map[string]interface{}{"regex": "^/old", "replacement": "/new\x7f"},
		}},
		{"middleware-strip-prefix-empty", "Middleware", map[string]interface{}{
			"stripPrefix": map[string]interface{}{"prefixes": []string{}},
		}},
		{"middleware-strip-prefix-missing", "Middleware", map[string]interface{}{
			"stripPrefix": map[string]interface{}{},
		}},
		{"middleware-strip-prefix-no-slash", "Middleware", map[string]interface{}{
			"stripPrefix": map[string]interface{}{"prefixes": []string{"api"}},
		}},
		{"middleware-strip-prefix-empty-entry", "Middleware", map[string]interface{}{
			"stripPrefix": map[string]interface{}{"prefixes": []string{"/api", ""}},
		}},
		{"middleware-strip-prefix-control-char", "Middleware", map[string]interface{}{
			"stripPrefix": map[string]interface{}{"prefixes": []string{"/api\x01"}},
		}},
		{"middleware-strip-prefix-regex-empty", "Middleware", map[string]interface{}{
			"stripPrefixRegex": map[string]interface{}{"regex": []string{}},
		}},
		{"middleware-strip-prefix-regex-missing", "Middleware", map[string]interface{}{
			"stripPrefixRegex": map[string]interface{}{},
		}},
		{"middleware-strip-prefix-regex-bad", "Middleware", map[string]interface{}{
			"stripPrefixRegex": map[string]interface{}{"regex": []string{"("}},
		}},
		{"middleware-strip-prefix-regex-empty-entry", "Middleware", map[string]interface{}{
			"stripPrefixRegex": map[string]interface{}{"regex": []string{"^/api", ""}},
		}},
		{"middleware-strip-prefix-regex-control-char", "Middleware", map[string]interface{}{
			"stripPrefixRegex": map[string]interface{}{"regex": []string{"^/api\x7f"}},
		}},
		{"middleware-add-prefix-missing", "Middleware", map[string]interface{}{
			"addPrefix": map[string]interface{}{},
		}},
		{"middleware-add-prefix-no-slash", "Middleware", map[string]interface{}{
			"addPrefix": map[string]interface{}{"prefix": "base"},
		}},
		{"middleware-unknown-type", "Middleware", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{"10.0.0.0/8"}},
			"basicAuth":   map[string]interface{}{"secret": "users"},
		}},
		{"tcp-no-entrypoints", "IngressRouteTCP", map[string]interface{}{
			"routes": validTCP("x")["routes"],
		}},
		{"tcp-bad-entrypoint", "IngressRouteTCP", map[string]interface{}{
			"entryPoints": []interface{}{"bad name"},
			"routes":      validTCP("x")["routes"],
		}},
		{"tcp-no-routes", "IngressRouteTCP", map[string]interface{}{
			"entryPoints": []interface{}{"smtp"},
		}},
		{"tcp-wrong-match", "IngressRouteTCP", map[string]interface{}{
			"entryPoints": []interface{}{"smtp"},
			"routes": []interface{}{map[string]interface{}{
				"match":    "Host(`smtp.example.com`)",
				"services": []interface{}{map[string]interface{}{"name": "stalwart", "port": 25}},
			}},
		}},
		{"tcp-no-service", "IngressRouteTCP", map[string]interface{}{
			"entryPoints": []interface{}{"smtp"},
			"routes": []interface{}{map[string]interface{}{
				"match":    "HostSNI(`*`)",
				"services": []interface{}{},
			}},
		}},
		{"tcp-two-services", "IngressRouteTCP", twoServices()},
		{"tcp-bad-service-name", "IngressRouteTCP", tcpSpec("smtp", "Bad_Name", 25)},
		{"tcp-port-zero", "IngressRouteTCP", tcpSpec("smtp", "stalwart", 0)},
		{"tcp-port-too-high", "IngressRouteTCP", tcpSpec("smtp", "stalwart", 70000)},
		{"tcp-bad-port-name", "IngressRouteTCP", tcpSpec("smtp", "stalwart", "Bad Port")},
		{"tcp-proxy-version-3", "IngressRouteTCP", withProxy(3)},
		{"tcp-proxy-version-0", "IngressRouteTCP", withProxy(0)},
		{"tcp-tls-extra-field", "IngressRouteTCP", withTLS(map[string]interface{}{"passthrough": true, "secretName": "tls"})},
		{"tcp-route-extra-field", "IngressRouteTCP", withRouteField("priority", 10)},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("bad-%d", i)
			var resp *http.Response
			if tc.kind == "Middleware" {
				resp = post(t, mwCollection, middlewareObject("default", name, tc.spec))
			} else {
				resp = post(t, irtCollection, ingressRouteTCPObject("default", name, tc.spec))
			}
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

	// A patch that introduces an unknown field is rejected too, not stored.
	resp := post(t, mwCollection, middlewareObject("default", "patch-unknown", map[string]interface{}{
		"ipAllowList": map[string]interface{}{"sourceRange": []string{"10.0.0.0/8"}},
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = do(t, http.MethodPatch, mwCollection+"/patch-unknown", map[string]interface{}{
		"spec": map[string]interface{}{"basicAuth": map[string]interface{}{"secret": "users"}},
	})
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}

func TestMiddlewareRenderingExact(t *testing.T) {
	ts, dir := ingressTestServer(t)
	cases := []struct {
		name string
		spec map[string]interface{}
		want string
	}{
		{
			name: "ip",
			spec: map[string]interface{}{"ipAllowList": map[string]interface{}{
				"sourceRange":      []string{"203.0.113.7/32", "10.0.0.0/8"},
				"ipStrategy":       map[string]interface{}{"depth": 1, "excludedIPs": []string{"1.2.3.4"}},
				"rejectStatusCode": 403,
			}},
			want: `http:
  middlewares:
    default-ip:
      ipAllowList:
        ipStrategy:
          depth: 1
          excludedIPs:
          - 1.2.3.4
        rejectStatusCode: 403
        sourceRange:
        - 203.0.113.7/32
        - 10.0.0.0/8
`,
		},
		{
			name: "regex",
			spec: map[string]interface{}{"redirectRegex": map[string]interface{}{
				"regex": "^http://example\\.com/(.*)", "replacement": "https://example.com/${1}", "permanent": true,
			}},
			want: `http:
  middlewares:
    default-regex:
      redirectRegex:
        permanent: true
        regex: ^http://example\.com/(.*)
        replacement: https://example.com/${1}
`,
		},
		{
			name: "scheme",
			spec: map[string]interface{}{"redirectScheme": map[string]interface{}{
				"scheme": "https", "port": "443", "permanent": true,
			}},
			want: `http:
  middlewares:
    default-scheme:
      redirectScheme:
        permanent: true
        port: "443"
        scheme: https
`,
		},
		{
			name: "headers",
			spec: map[string]interface{}{"headers": map[string]interface{}{
				"customRequestHeaders":    map[string]string{"X-Real-IP": "1"},
				"customResponseHeaders":   map[string]string{"X-Frame-Options": "SAMEORIGIN"},
				"stsSeconds":              31536000,
				"stsIncludeSubdomains":    true,
				"stsPreload":              true,
				"forceSTSHeader":          true,
				"frameDeny":               true,
				"contentTypeNosniff":      true,
				"browserXssFilter":        true,
				"referrerPolicy":          "no-referrer",
				"contentSecurityPolicy":   "default_src 'self'",
				"permissionsPolicy":       "geolocation=()",
				"customFrameOptionsValue": "SAMEORIGIN",
			}},
			want: `http:
  middlewares:
    default-headers:
      headers:
        browserXssFilter: true
        contentSecurityPolicy: default_src 'self'
        contentTypeNosniff: true
        customFrameOptionsValue: SAMEORIGIN
        customRequestHeaders:
          X-Real-IP: "1"
        customResponseHeaders:
          X-Frame-Options: SAMEORIGIN
        forceSTSHeader: true
        frameDeny: true
        permissionsPolicy: geolocation=()
        referrerPolicy: no-referrer
        stsIncludeSubdomains: true
        stsPreload: true
        stsSeconds: 31536000
`,
		},
		{
			name: "replace-path",
			spec: map[string]interface{}{"replacePath": map[string]interface{}{
				"path": "/new/path",
			}},
			want: `http:
  middlewares:
    default-replace-path:
      replacePath:
        path: /new/path
`,
		},
		{
			name: "replace-path-regex",
			spec: map[string]interface{}{"replacePathRegex": map[string]interface{}{
				"regex": "^/old/(.*)", "replacement": "/new/${1}",
			}},
			want: `http:
  middlewares:
    default-replace-path-regex:
      replacePathRegex:
        regex: ^/old/(.*)
        replacement: /new/${1}
`,
		},
		{
			name: "strip-prefix",
			spec: map[string]interface{}{"stripPrefix": map[string]interface{}{
				"prefixes": []string{"/api", "/v1"},
			}},
			want: `http:
  middlewares:
    default-strip-prefix:
      stripPrefix:
        prefixes:
        - /api
        - /v1
`,
		},
		{
			name: "strip-prefix-regex",
			spec: map[string]interface{}{"stripPrefixRegex": map[string]interface{}{
				"regex": []string{"^/api/v[0-9]+", "^/legacy"},
			}},
			want: `http:
  middlewares:
    default-strip-prefix-regex:
      stripPrefixRegex:
        regex:
        - ^/api/v[0-9]+
        - ^/legacy
`,
		},
		{
			name: "add-prefix",
			spec: map[string]interface{}{"addPrefix": map[string]interface{}{
				"prefix": "/base",
			}},
			want: `http:
  middlewares:
    default-add-prefix:
      addPrefix:
        prefix: /base
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
				middlewareObject("default", tc.name, tc.spec))
			assertStatus(t, resp, http.StatusCreated)
			resp.Body.Close()
			if got := readTraefikFile(t, dir, "middleware_default_"+tc.name+".yaml"); got != tc.want {
				t.Fatalf("rendered file:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestApplyMiddlewareReplacePathRegex(t *testing.T) {
	ts, dir := ingressTestServer(t)
	url := ts.URL + "/apis/traefik.io/v1alpha1/namespaces/default/middlewares/applied-replace-path-regex"

	body := `apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: applied-replace-path-regex
  namespace: default
  labels:
    app: demo
spec:
  replacePathRegex:
    regex: ^/old/(.*)
    replacement: /new/${1}
`
	resp := applyPatch(t, url, body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	created := decodeBody(t, resp)
	spec, _ := created["spec"].(map[string]interface{})
	replace, _ := spec["replacePathRegex"].(map[string]interface{})
	if replace["regex"] != "^/old/(.*)" || replace["replacement"] != "/new/${1}" {
		t.Fatalf("apply create spec = %v", spec)
	}

	body = strings.Replace(body, "/new/${1}", "/latest/${1}", 1)
	resp = applyPatch(t, url+"?fieldManager=Terraform&force=false", body)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	resp = get(t, url)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	spec, _ = updated["spec"].(map[string]interface{})
	replace, _ = spec["replacePathRegex"].(map[string]interface{})
	if replace["replacement"] != "/latest/${1}" {
		t.Fatalf("apply update spec = %v", spec)
	}
	if cfg := readTraefikFile(t, dir, "middleware_default_applied-replace-path-regex.yaml"); !strings.Contains(cfg, "/latest/${1}") {
		t.Fatalf("apply update did not rewrite the file:\n%s", cfg)
	}
}

func TestIngressRouteTCPRenderingAndPodChurn(t *testing.T) {
	ts, dir, st, srv := ingressTestEnv(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/services", map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "stalwart", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "mail"},
			"ports":    []interface{}{map[string]interface{}{"name": "smtp", "port": 25, "targetPort": 2525}},
		},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	postPodWithPort(t, ts.URL, "default", "mail-0", map[string]string{"app": "mail"}, 2525, 0)

	spec := tcpSpec("smtp", "stalwart", 25)
	route := spec["routes"].([]interface{})[0].(map[string]interface{})
	route["services"].([]interface{})[0].(map[string]interface{})["proxyProtocol"] = map[string]interface{}{"version": 2}
	spec["tls"] = map[string]interface{}{"passthrough": true}

	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps",
		ingressRouteTCPObject("default", "smtp", spec))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	markPodReadyAndRegenerate(t, srv, st, "default", "mail-0")

	want := `tcp:
  routers:
    default_smtp_0:
      entryPoints:
      - smtp
      rule: HostSNI(` + "`*`" + `)
      service: default_smtp_0
      tls:
        passthrough: true
  serversTransports:
    default_smtp_0:
      proxyProtocol:
        version: 2
  services:
    default_smtp_0:
      loadBalancer:
        servers:
        - address: mail-0.default:2525
        serversTransport: default_smtp_0
`
	if got := readTraefikFile(t, dir, "tcp_default_smtp.yaml"); got != want {
		t.Fatalf("rendered TCP file:\n%s\nwant:\n%s", got, want)
	}

	// A new matching pod is added to the servers once ready; deleting it
	// removes it again.
	postPodWithPort(t, ts.URL, "default", "mail-1", map[string]string{"app": "mail"}, 2525, 0)
	markPodReadyAndRegenerate(t, srv, st, "default", "mail-1")
	cfg := readTraefikFile(t, dir, "tcp_default_smtp.yaml")
	if !strings.Contains(cfg, "address: mail-0.default:2525") || !strings.Contains(cfg, "address: mail-1.default:2525") {
		t.Fatalf("pod ready did not regenerate the TCP file:\n%s", cfg)
	}
	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/mail-1", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	cfg = readTraefikFile(t, dir, "tcp_default_smtp.yaml")
	if strings.Contains(cfg, "mail-1.default:2525") {
		t.Fatalf("pod delete did not regenerate the TCP file:\n%s", cfg)
	}

	// Service churn is a backend change too: deleting the Service empties the
	// server list, recreating it brings the pod back.
	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/services/stalwart", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	cfg = readTraefikFile(t, dir, "tcp_default_smtp.yaml")
	if strings.Contains(cfg, "mail-0.default:2525") {
		t.Fatalf("Service delete did not regenerate the TCP file:\n%s", cfg)
	}

	resp = post(t, ts.URL+"/api/v1/namespaces/default/services", map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "stalwart", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]string{"app": "mail"},
			"ports":    []interface{}{map[string]interface{}{"name": "smtp", "port": 25, "targetPort": 2525}},
		},
	})
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	cfg = readTraefikFile(t, dir, "tcp_default_smtp.yaml")
	if !strings.Contains(cfg, "address: mail-0.default:2525") {
		t.Fatalf("Service create did not regenerate the TCP file:\n%s", cfg)
	}
}

func TestIngressMiddlewareProviderRewrittenForFileProvider(t *testing.T) {
	ts, traefikDir := ingressTestServer(t)
	body := ingressBody("default", "mw", "example.com", "myservice", 80)
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"traefik.ingress.kubernetes.io/router.middlewares": "default-allow@kubernetescrd, external@file, plain",
	}
	resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	cfg := readTraefikConfig(t, traefikDir, "default", "mw")
	want := `      middlewares: ["default-allow@file", "external@file", "plain"]`
	if !strings.Contains(cfg, want) {
		t.Fatalf("middleware reference was not rewritten:\n%s\nwant line: %s", cfg, want)
	}
}

func TestReconcileIngressConfigsWritesTraefikSubsetFiles(t *testing.T) {
	traefikDir := t.TempDir()
	certPEM, keyPEM := genTestCert(t)
	st := store.New()
	srv, err := server.New(server.Config{
		Store:      st,
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		TraefikDir: traefikDir,
		QuadletDir: t.TempDir(),
		ConfigDir:  filepath.Join(t.TempDir(), "configmaps"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		middlewareObject("default", "allow", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{"10.0.0.0/8"}},
		}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/ingressroutetcps",
		ingressRouteTCPObject("default", "smtp", tcpSpec("smtp", "stalwart", 25)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/tlsoptions",
		tlsOptionObject("default", "http1", http1TLSOptionSpec()))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	middlewareFile := filepath.Join(traefikDir, "middleware_default_allow.yaml")
	tcpFile := filepath.Join(traefikDir, "tcp_default_smtp.yaml")
	tlsOptionFile := filepath.Join(traefikDir, "tlsoption_default_http1.yaml")
	for _, path := range []string{middlewareFile, tcpFile, tlsOptionFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	srv.ReconcileIngressConfigs()
	if _, err := os.Stat(middlewareFile); err != nil {
		t.Fatalf("startup reconcile did not rewrite the Middleware file: %v", err)
	}
	if _, err := os.Stat(tcpFile); err != nil {
		t.Fatalf("startup reconcile did not rewrite the IngressRouteTCP file: %v", err)
	}
	if _, err := os.Stat(tlsOptionFile); err != nil {
		t.Fatalf("startup reconcile did not rewrite the TLSOption file: %v", err)
	}
}
