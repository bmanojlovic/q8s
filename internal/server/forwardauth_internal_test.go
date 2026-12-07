package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/names"
	"q8s/internal/store"
	"q8s/internal/traefik"
)

func forwardAuthMiddlewareObject(namespace, name string, address interface{}) map[string]interface{} {
	forwardAuth := map[string]interface{}{}
	if address != nil {
		forwardAuth["address"] = address
	}
	return map[string]interface{}{
		"apiVersion": traefik.APIVersion,
		"kind":       "Middleware",
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace},
		"spec":       map[string]interface{}{"forwardAuth": forwardAuth},
	}
}

func TestForwardAuthValidationTable(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	collection := env.URL("/apis/traefik.io/v1alpha1/namespaces/team/middlewares")

	allFields := map[string]interface{}{
		"address":                  "http://auth.team.svc.cluster.local:80/ingress/validate_session?next=%2Fhome",
		"trustForwardHeader":       true,
		"authResponseHeaders":      []string{"X-Ingress-Path"},
		"authResponseHeadersRegex": "^X-Auth-",
		"authRequestHeaders":       []string{"X-Forwarded-User"},
		"addAuthCookiesToResponse": []string{"session"},
		"forwardBody":              true,
		"maxBodySize":              1024,
		"preserveLocationHeader":   true,
		"headerField":              "X-Forwarded-User",
	}

	cases := []struct {
		name       string
		spec       map[string]interface{}
		wantStatus int
	}{
		{"all supported fields", map[string]interface{}{"forwardAuth": allFields}, http.StatusCreated},
		{"tls is not supported", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http://auth.team.svc.cluster.local/validate",
			"tls":     map[string]interface{}{"insecureSkipVerify": true},
		}}, http.StatusUnprocessableEntity},
		{"bad scheme", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "ftp://auth.team.svc.cluster.local/validate",
		}}, http.StatusUnprocessableEntity},
		{"userinfo", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http://alice:secret@auth.team.svc.cluster.local/validate",
		}}, http.StatusUnprocessableEntity},
		{"missing address", map[string]interface{}{"forwardAuth": map[string]interface{}{}}, http.StatusUnprocessableEntity},
		{"relative address", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "auth.team.svc.cluster.local/validate",
		}}, http.StatusUnprocessableEntity},
		{"missing host", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http:///validate",
		}}, http.StatusUnprocessableEntity},
		{"bad port", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http://auth.team.svc.cluster.local:70000/validate",
		}}, http.StatusUnprocessableEntity},
		{"control character", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http://auth.team.svc.cluster.local/validate\ninjected: true",
		}}, http.StatusUnprocessableEntity},
		{"yaml quote", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address": "http://auth.team.svc.cluster.local/validate\"injected",
		}}, http.StatusUnprocessableEntity},
		{"bad response header", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":             "http://auth.team.svc.cluster.local/validate",
			"authResponseHeaders": []string{"Bad Header"},
		}}, http.StatusUnprocessableEntity},
		{"bad response header regex", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":                  "http://auth.team.svc.cluster.local/validate",
			"authResponseHeadersRegex": "(",
		}}, http.StatusUnprocessableEntity},
		{"bad header field", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":     "http://auth.team.svc.cluster.local/validate",
			"headerField": "Bad Header",
		}}, http.StatusUnprocessableEntity},
		{"negative max body size", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":     "http://auth.team.svc.cluster.local/validate",
			"maxBodySize": -1,
		}}, http.StatusUnprocessableEntity},
		{"preserveRequestMethod is not supported", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":               "http://auth.team.svc.cluster.local/validate",
			"preserveRequestMethod": true,
		}}, http.StatusUnprocessableEntity},
		{"maxResponseBodySize is not supported", map[string]interface{}{"forwardAuth": map[string]interface{}{
			"address":             "http://auth.team.svc.cluster.local/validate",
			"maxResponseBodySize": 1024,
		}}, http.StatusUnprocessableEntity},
		{"two middleware types", map[string]interface{}{
			"forwardAuth": map[string]interface{}{"address": "http://auth.team.svc.cluster.local/validate"},
			"headers":     map[string]interface{}{"frameDeny": true},
		}, http.StatusUnprocessableEntity},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doAs(t, admin, http.MethodPost, collection,
				map[string]interface{}{
					"apiVersion": traefik.APIVersion,
					"kind":       "Middleware",
					"metadata":   map[string]interface{}{"name": strings.ReplaceAll(strings.ToLower(tc.name), " ", "-"), "namespace": "team"},
					"spec":       tc.spec,
				})
			requireStatus(t, resp, tc.wantStatus)
		})
	}
}

func TestForwardAuthExternalAddressIsAdminOnly(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	env.srv.config.TraefikDir = t.TempDir()
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	createRoleBindingForTest(t, env.srv, "team", "alice-edit", "ClusterRole", "edit",
		rbacv1.Subject{Kind: "User", Name: "alice"})
	collection := env.URL("/apis/traefik.io/v1alpha1/namespaces/team/middlewares")

	requireStatus(t,
		doAs(t, alice, http.MethodPost, collection, forwardAuthMiddlewareObject("team", "in-namespace", "http://auth.team.svc.cluster.local/validate")),
		http.StatusCreated)

	for _, tc := range []struct {
		name    string
		address string
	}{
		{"external-ip", "http://192.0.2.10/validate"},
		{"external-ipv6", "https://[2001:db8::10]/validate"},
		{"external-host", "http://auth.example.com/validate"},
		{"other-namespace", "http://auth.other.svc.cluster.local/validate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireHostAccessForbidden(t,
				doAs(t, alice, http.MethodPost, collection, forwardAuthMiddlewareObject("team", tc.name, tc.address)),
				tc.name, "spec.forwardAuth.address")
			if _, err := env.st.GetMiddleware("team", tc.name); err == nil {
				t.Fatal("forbidden create stored the Middleware")
			}
		})
	}

	external := "http://auth.other.svc.cluster.local/validate?next=%2Fhome"
	requireStatus(t,
		doAs(t, admin, http.MethodPost, collection, forwardAuthMiddlewareObject("team", "admin-external", external)),
		http.StatusCreated)
	content, err := os.ReadFile(filepath.Join(env.srv.config.TraefikDir, names.Host(names.KindMiddlewareFile, "team", "admin-external")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "address: "+external) {
		t.Fatalf("external address was not rendered verbatim:\n%s", content)
	}

	requireHostAccessForbidden(t,
		doAs(t, alice, http.MethodPatch, collection+"/admin-external", map[string]interface{}{
			"metadata": map[string]interface{}{"labels": map[string]string{"owner": "alice"}},
		}),
		"admin-external", "spec.forwardAuth.address")
}

func forwardAuthTestService(ns, name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports: []corev1.ServicePort{{
				Port:       80,
				TargetPort: intstr.FromString("http"),
			}},
		},
	}
}

func forwardAuthTestPod(ns, name, app string, port int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": app}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "auth",
			Image: "demo-app:1",
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port}},
		}}},
	}
}

func TestForwardAuthRenderingResolvesServiceBackend(t *testing.T) {
	st := store.New()
	dir := t.TempDir()
	s := &Server{config: Config{Store: st, TraefikDir: dir}}

	if _, err := st.CreateService(forwardAuthTestService("demo", "auth")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(forwardAuthTestPod("demo", "auth-0", "auth", 8080)); err != nil {
		t.Fatal(err)
	}
	markPodReady(t, st, "demo", "auth-0")

	mw := &traefik.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-auth", Namespace: "demo"},
		Spec: traefik.MiddlewareSpec{ForwardAuth: &traefik.ForwardAuth{
			Address:             "http://auth.demo.svc.cluster.local/ingress/validate_session?next=%2Fhome",
			TrustForwardHeader:  true,
			AuthResponseHeaders: []string{"X-Ingress-Path"},
		}},
	}
	s.generateMiddlewareConfig(mw)

	got, err := os.ReadFile(filepath.Join(dir, names.Host(names.KindMiddlewareFile, "demo", "demo-auth")))
	if err != nil {
		t.Fatal(err)
	}
	want := `http:
  middlewares:
    demo-demo-auth:
      forwardAuth:
        address: http://auth-0.demo:8080/ingress/validate_session?next=%2Fhome
        authResponseHeaders:
        - X-Ingress-Path
        trustForwardHeader: true
`
	if string(got) != want {
		t.Fatalf("rendered forwardAuth file:\n%s\nwant:\n%s", got, want)
	}
}

func TestForwardAuthRerendersWhenBackingPodChanges(t *testing.T) {
	st := store.New()
	dir := t.TempDir()
	s := &Server{config: Config{Store: st, TraefikDir: dir}}

	if _, err := st.CreateService(forwardAuthTestService("demo", "auth")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(forwardAuthTestPod("demo", "auth-0", "auth", 8080)); err != nil {
		t.Fatal(err)
	}
	markPodReady(t, st, "demo", "auth-0")
	mw := &traefik.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-auth", Namespace: "demo"},
		Spec: traefik.MiddlewareSpec{ForwardAuth: &traefik.ForwardAuth{
			Address: "http://auth.demo.svc.cluster.local/ingress/validate_session",
		}},
	}
	if _, err := st.CreateMiddleware(mw); err != nil {
		t.Fatal(err)
	}
	s.generateMiddlewareConfig(mw)
	filename := names.Host(names.KindMiddlewareFile, "demo", "demo-auth")
	assertAddress := func(want string) {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(dir, filename))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "address: "+want) {
			t.Fatalf("forwardAuth address is not %q:\n%s", want, content)
		}
	}
	assertAddress("http://auth-0.demo:8080/ingress/validate_session")

	if err := st.DeletePod("demo", "auth-0"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(forwardAuthTestPod("demo", "auth-1", "auth", 9090)); err != nil {
		t.Fatal(err)
	}
	markPodReady(t, st, "demo", "auth-1")
	s.regenerateMiddlewareConfigs("demo")
	assertAddress("http://auth-1.demo:9090/ingress/validate_session")
}

func TestForwardAuthRenderingFailsClosedWithoutBackend(t *testing.T) {
	st := store.New()
	dir := t.TempDir()
	s := &Server{config: Config{Store: st, TraefikDir: dir}}

	mw := &traefik.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-auth", Namespace: "demo"},
		Spec: traefik.MiddlewareSpec{ForwardAuth: &traefik.ForwardAuth{
			Address: "https://missing.demo.svc.cluster.local/ingress/validate_session?x=1",
		}},
	}
	s.generateMiddlewareConfig(mw)
	content, err := os.ReadFile(filepath.Join(dir, names.Host(names.KindMiddlewareFile, "demo", "demo-auth")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "address: https://127.0.0.1:1/ingress/validate_session?x=1") {
		t.Fatalf("missing Service did not render a fail-closed address:\n%s", content)
	}
}
