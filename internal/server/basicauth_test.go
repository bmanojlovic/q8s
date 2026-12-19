package server_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"q8s/internal/store"
)

const (
	basicAuthAlice = "alice:$2y$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	basicAuthBob   = "bob:$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	basicAuthCarol = "carol:$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
)

func basicAuthSecretBody(ns, name string, data map[string][]byte) map[string]interface{} {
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

func createBasicAuthSecret(t *testing.T, base, ns, name string, data map[string][]byte) {
	t.Helper()
	resp := post(t, base+"/api/v1/namespaces/"+ns+"/secrets", basicAuthSecretBody(ns, name, data))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func putBasicAuthSecret(t *testing.T, base, ns, name string, data map[string][]byte) {
	t.Helper()
	resp := do(t, http.MethodPut, base+"/api/v1/namespaces/"+ns+"/secrets/"+name, basicAuthSecretBody(ns, name, data))
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
}

func basicAuthMiddleware(ns, name, secret string, extra map[string]interface{}) map[string]interface{} {
	auth := map[string]interface{}{"secret": secret}
	for key, value := range extra {
		auth[key] = value
	}
	return middlewareObject(ns, name, map[string]interface{}{"basicAuth": auth})
}

func findBasicAuthWarning(t *testing.T, st *store.Store, name, substr string) {
	t.Helper()
	for _, event := range st.AllEvents() {
		if event.InvolvedObject.Kind == "Middleware" && event.InvolvedObject.Name == name &&
			event.Type == "Warning" && event.Reason == "BasicAuthUsersUnavailable" &&
			strings.Contains(event.Message, substr) {
			if event.InvolvedObject.APIVersion != "traefik.io/v1alpha1" {
				t.Fatalf("event APIVersion = %q", event.InvolvedObject.APIVersion)
			}
			if strings.Contains(event.Message, "$2y$") || strings.Contains(event.Message, "$2a$") ||
				strings.Contains(event.Message, "$2b$") || strings.Contains(event.Message, "$apr1$") ||
				strings.Contains(event.Message, "{SHA}") {
				t.Fatalf("event message leaked a hash: %q", event.Message)
			}
			return
		}
	}
	t.Fatalf("no BasicAuthUsersUnavailable Warning event for Middleware %q mentioning %q: %+v",
		name, substr, st.AllEvents())
}

type basicAuthRendered struct {
	Users        []string `json:"users"`
	Realm        string   `json:"realm"`
	RemoveHeader bool     `json:"removeHeader"`
	HeaderField  string   `json:"headerField"`
}

func renderedBasicAuth(t *testing.T, dir, ns, name string) basicAuthRendered {
	t.Helper()
	content := readTraefikFile(t, dir, "middleware_"+ns+"_"+name+".yaml")
	var doc struct {
		HTTP struct {
			Middlewares map[string]struct {
				BasicAuth *basicAuthRendered `json:"basicAuth"`
			} `json:"middlewares"`
		} `json:"http"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("generated file is not valid YAML: %v\n%s", err, content)
	}
	mw, ok := doc.HTTP.Middlewares[ns+"-"+name]
	if !ok || mw.BasicAuth == nil {
		t.Fatalf("generated file has no basicAuth middleware %q:\n%s", ns+"-"+name, content)
	}
	return *mw.BasicAuth
}

func basicAuthMiddlewareFile(t *testing.T, dir, ns, name string) string {
	return filepath.Join(dir, "middleware_"+ns+"_"+name+".yaml")
}

func TestBasicAuthRenderingAndFileMode(t *testing.T) {
	ts, dir := ingressTestServer(t)
	createBasicAuthSecret(t, ts.URL, "default", "auth-users", map[string][]byte{
		"users": []byte("# comment\n\n" + basicAuthAlice + "\n" + basicAuthBob + "\n"),
	})

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "auth", "auth-users", map[string]interface{}{
			"realm":       "Demo",
			"headerField": "X-User",
		}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	got := renderedBasicAuth(t, dir, "default", "auth")
	if len(got.Users) != 2 || got.Users[0] != basicAuthAlice || got.Users[1] != basicAuthBob {
		t.Fatalf("basicAuth.users = %q", got.Users)
	}
	if !got.RemoveHeader {
		t.Fatal("removeHeader defaulted to false, want true")
	}
	if got.Realm != "Demo" || got.HeaderField != "X-User" {
		t.Fatalf("realm=%q headerField=%q", got.Realm, got.HeaderField)
	}

	info, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "auth"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("basicAuth file mode = %o, want 0600", info.Mode().Perm())
	}

	// Explicit removeHeader: false is preserved.
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "keep-header", "auth-users", map[string]interface{}{
			"removeHeader": false,
		}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := renderedBasicAuth(t, dir, "default", "keep-header"); got.RemoveHeader {
		t.Fatal("removeHeader: false rendered as true")
	}

	// Another middleware type keeps the normal 0644 mode.
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		middlewareObject("default", "allow", map[string]interface{}{
			"ipAllowList": map[string]interface{}{"sourceRange": []string{"203.0.113.7/32"}},
		}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	info, err = os.Stat(filepath.Join(dir, "middleware_default_allow.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("non-basicAuth middleware mode = %o, want 0644", info.Mode().Perm())
	}
}

func TestBasicAuthMissingSecretAndKeyFailClosed(t *testing.T) {
	ts, dir, st, _ := ingressTestEnv(t)

	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "missing-secret", "auth-users", map[string]interface{}{"realm": "Demo"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	if _, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "missing-secret")); !os.IsNotExist(err) {
		t.Fatalf("Middleware with missing Secret was rendered: %v", err)
	}
	findBasicAuthWarning(t, st, "missing-secret", "auth-users")

	// Secret exists but has no users key.
	createBasicAuthSecret(t, ts.URL, "default", "no-users", map[string][]byte{"other": []byte("value")})
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "missing-key", "no-users", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if _, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "missing-key")); !os.IsNotExist(err) {
		t.Fatalf("Middleware with no users key was rendered: %v", err)
	}
	findBasicAuthWarning(t, st, "missing-key", "users")

	// Zero valid users also fails closed.
	createBasicAuthSecret(t, ts.URL, "default", "comments-only", map[string][]byte{
		"users": []byte("# only a comment\n\n"),
	})
	resp = post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "no-valid-users", "comments-only", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if _, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "no-valid-users")); !os.IsNotExist(err) {
		t.Fatalf("Middleware with zero valid users was rendered: %v", err)
	}
	findBasicAuthWarning(t, st, "no-valid-users", "no valid users")

	// Creating the referenced Secret later makes the middleware render.
	createBasicAuthSecret(t, ts.URL, "default", "auth-users", map[string][]byte{
		"users": []byte(basicAuthAlice + "\n"),
	})
	got := renderedBasicAuth(t, dir, "default", "missing-secret")
	if len(got.Users) != 1 || got.Users[0] != basicAuthAlice {
		t.Fatalf("Secret create did not render users: %q", got.Users)
	}
	if !got.RemoveHeader || got.Realm != "Demo" {
		t.Fatalf("rendered basicAuth = %+v", got)
	}
}

func TestBasicAuthSecretWriteValidation(t *testing.T) {
	ts, _ := ingressTestServer(t)

	cases := []struct {
		name     string
		users    string
		wantLine string
		leak     string
	}{
		{"md5", "# header\n\nalice:$apr1$abc$def", "line 3", "$apr1$"},
		{"sha1", "alice:{SHA}xxxxxxxxxxxxxxxxxxxxxxxx", "line 1", "{SHA}"},
		{"plain", "alice:secret", "line 1", "alice:secret"},
		{"malformed", basicAuthAlice + "\nnot-a-user-line", "line 2", "not-a-user-line"},
		{"bad-user", "bad user:$2y$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "line 1", "bad user"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secretName := fmt.Sprintf("bad-%d", i)
			resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
				basicAuthMiddleware("default", fmt.Sprintf("auth-%d", i), secretName, nil))
			assertStatus(t, resp, http.StatusCreated)
			resp.Body.Close()

			resp = post(t, ts.URL+"/api/v1/namespaces/default/secrets",
				basicAuthSecretBody("default", secretName, map[string][]byte{"users": []byte(tc.users)}))
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnprocessableEntity {
				body := decodeBody(t, resp)
				t.Fatalf("status = %d, want 422: %v", resp.StatusCode, body)
			}
			body := decodeBody(t, resp)
			message, _ := body["message"].(string)
			if !strings.Contains(message, tc.wantLine) {
				t.Fatalf("validation message %q does not name %q", message, tc.wantLine)
			}
			if strings.Contains(message, tc.leak) || strings.Contains(message, "$2y$") {
				t.Fatalf("validation message leaked a hash or line: %q", message)
			}
		})
	}

	// Updates and patches are validated the same way.
	createBasicAuthSecret(t, ts.URL, "default", "updatable", map[string][]byte{
		"users": []byte(basicAuthAlice + "\n"),
	})
	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "updatable-auth", "updatable", nil))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = do(t, http.MethodPut, ts.URL+"/api/v1/namespaces/default/secrets/updatable",
		basicAuthSecretBody("default", "updatable", map[string][]byte{"users": []byte("alice:$apr1$abc$def")}))
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	encoded := base64.StdEncoding.EncodeToString([]byte("alice:plain"))
	resp = do(t, http.MethodPatch, ts.URL+"/api/v1/namespaces/default/secrets/updatable", map[string]interface{}{
		"data": map[string]interface{}{"users": encoded},
	})
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()

	// Apply goes through the same create path.
	applied := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: applied-auth\n  namespace: default\nstringData:\n  users: \"alice:{SHA}xxxxxxxxxxxxxxxxxxxxxxxx\"\n"
	// No Middleware references applied-auth yet, so it is accepted.
	resp = applyPatch(t, ts.URL+"/api/v1/namespaces/default/secrets/applied-auth", applied)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func TestBasicAuthUnreferencedInvalidSecretAccepted(t *testing.T) {
	ts, _ := ingressTestServer(t)
	for i, users := range []string{
		"alice:$apr1$abc$def",
		"alice:{SHA}xxxxxxxxxxxxxxxxxxxxxxxx",
		"alice:secret",
		"not-a-user-line",
	} {
		resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets",
			basicAuthSecretBody("default", fmt.Sprintf("unused-%d", i), map[string][]byte{"users": []byte(users)}))
		assertStatus(t, resp, http.StatusCreated)
		resp.Body.Close()
	}
}

func TestBasicAuthInvalidStoredSecretFailsClosed(t *testing.T) {
	ts, dir, st, _ := ingressTestEnv(t)

	createBasicAuthSecret(t, ts.URL, "default", "stored-bad", map[string][]byte{
		"users": []byte(basicAuthAlice + "\nalice:$apr1$abc$def\n"),
	})
	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "stored-auth", "stored-bad", map[string]interface{}{"realm": "Demo"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	if _, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "stored-auth")); !os.IsNotExist(err) {
		t.Fatalf("Middleware with invalid stored Secret was rendered: %v", err)
	}
	findBasicAuthWarning(t, st, "stored-auth", "line 2")
}

func TestBasicAuthSecretUpdateAndDelete(t *testing.T) {
	ts, dir, st, _ := ingressTestEnv(t)
	createBasicAuthSecret(t, ts.URL, "default", "rotating", map[string][]byte{
		"users": []byte(basicAuthAlice + "\n"),
	})
	resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
		basicAuthMiddleware("default", "rotating-auth", "rotating", map[string]interface{}{"realm": "Demo"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := renderedBasicAuth(t, dir, "default", "rotating-auth"); len(got.Users) != 1 || got.Users[0] != basicAuthAlice {
		t.Fatalf("initial users = %q", got.Users)
	}

	putBasicAuthSecret(t, ts.URL, "default", "rotating", map[string][]byte{
		"users": []byte(basicAuthBob + "\n"),
	})
	if got := renderedBasicAuth(t, dir, "default", "rotating-auth"); len(got.Users) != 1 || got.Users[0] != basicAuthBob {
		t.Fatalf("Secret update did not rewrite users: %q", got.Users)
	}

	encoded := base64.StdEncoding.EncodeToString([]byte(basicAuthCarol + "\n"))
	resp = do(t, http.MethodPatch, ts.URL+"/api/v1/namespaces/default/secrets/rotating", map[string]interface{}{
		"data": map[string]interface{}{"users": encoded},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if got := renderedBasicAuth(t, dir, "default", "rotating-auth"); len(got.Users) != 1 || got.Users[0] != basicAuthCarol {
		t.Fatalf("Secret patch did not rewrite users: %q", got.Users)
	}

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/secrets/rotating", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if _, err := os.Stat(basicAuthMiddlewareFile(t, dir, "default", "rotating-auth")); !os.IsNotExist(err) {
		t.Fatalf("Secret delete left the basicAuth middleware file behind: %v", err)
	}
	findBasicAuthWarning(t, st, "rotating-auth", "rotating")
}

func TestBasicAuthMiddlewareValidation(t *testing.T) {
	ts, _ := ingressTestServer(t)
	cases := []struct {
		name string
		auth map[string]interface{}
	}{
		{"missing-secret", map[string]interface{}{}},
		{"empty-secret", map[string]interface{}{"secret": ""}},
		{"bad-secret-name", map[string]interface{}{"secret": "Bad_Name"}},
		{"cross-namespace-secret", map[string]interface{}{"secret": "other/auth-users"}},
		{"users-inline", map[string]interface{}{"secret": "auth-users", "users": []string{"alice:hash"}}},
		{"users-file", map[string]interface{}{"secret": "auth-users", "usersFile": "/etc/users"}},
		{"unknown-field", map[string]interface{}{"secret": "auth-users", "extra": true}},
		{"realm-newline", map[string]interface{}{"secret": "auth-users", "realm": "Demo\nInjected"}},
		{"realm-nul", map[string]interface{}{"secret": "auth-users", "realm": "Demo\x00Injected"}},
		{"bad-header-field", map[string]interface{}{"secret": "auth-users", "headerField": "Bad Header"}},
		{"bad-header-control", map[string]interface{}{"secret": "auth-users", "headerField": "X-User\n"}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, ts.URL+"/apis/traefik.io/v1alpha1/namespaces/default/middlewares",
				middlewareObject("default", fmt.Sprintf("bad-auth-%d", i), map[string]interface{}{"basicAuth": tc.auth}))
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
