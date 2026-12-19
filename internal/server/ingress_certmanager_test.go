package server_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestIngressCertManagerIssuerBecomesCertResolver pins the cert-manager
// translation: an issuer annotation plus spec.tls renders the Traefik
// certResolver of the same name, warns that the Secret is not created, and a
// Traefik certresolver annotation wins over it.
func TestIngressCertManagerIssuerBecomesCertResolver(t *testing.T) {
	for _, tc := range []struct {
		name         string
		annotations  map[string]interface{}
		specTLS      bool
		wantResolver string // "" = no certResolver line
		wantEmptyTLS bool
		wantWarning  string
	}{
		{"cluster-issuer", map[string]interface{}{"cert-manager.io/cluster-issuer": "internal"}, true, "internal", false,
			`cert-manager.io/cluster-issuer \"internal\" is served by Traefik certResolver \"internal\"`},
		{"issuer", map[string]interface{}{"cert-manager.io/issuer": "le"}, true, "le", false, `Secret \"demo-tls\" is not created`},
		{"both-cluster-wins", map[string]interface{}{"cert-manager.io/issuer": "a", "cert-manager.io/cluster-issuer": "b"}, true, "b", false, ""},
		{"traefik-wins", map[string]interface{}{"cert-manager.io/cluster-issuer": "internal", "traefik.ingress.kubernetes.io/router.tls.certresolver": "le"}, true, "le", false,
			`secretName \"demo-tls\" is not read on q8s; Traefik certResolver \"le\"`},
		{"no-spec-tls", map[string]interface{}{"cert-manager.io/cluster-issuer": "internal"}, false, "", false, "has no effect without spec.tls"},
		{"invalid-name", map[string]interface{}{"cert-manager.io/cluster-issuer": "bad name"}, true, "", true, "is not a valid Traefik certResolver name"},
		{"secret-only", map[string]interface{}{}, true, "", true, `secretName \"demo-tls\" is not read on q8s; Traefik serves its default certificate`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, traefikDir := ingressTestServer(t)
			body := ingressBody("default", tc.name, "example.com", "myservice", 80)
			body["metadata"].(map[string]interface{})["annotations"] = tc.annotations
			if tc.specTLS {
				body["spec"].(map[string]interface{})["tls"] = []interface{}{
					map[string]interface{}{"hosts": []interface{}{"example.com"}, "secretName": "demo-tls"},
				}
			}

			resp := post(t, ts.URL+"/apis/networking.k8s.io/v1/namespaces/default/ingresses", body)
			assertStatus(t, resp, http.StatusCreated)
			warning := strings.Join(resp.Header.Values("Warning"), "\n")
			resp.Body.Close()
			if tc.wantWarning != "" && !strings.Contains(warning, tc.wantWarning) {
				t.Errorf("Warning = %q, want it to contain %q", warning, tc.wantWarning)
			}

			cfg := readTraefikConfig(t, traefikDir, "default", tc.name)
			if tc.wantResolver != "" {
				if !strings.Contains(cfg, "      tls:\n        certResolver: \""+tc.wantResolver+"\"\n") {
					t.Errorf("router is missing certResolver %q:\n%s", tc.wantResolver, cfg)
				}
			} else if strings.Contains(cfg, "certResolver") {
				t.Errorf("unexpected certResolver:\n%s", cfg)
			}
			if got := strings.Contains(cfg, "tls: {}"); got != tc.wantEmptyTLS {
				t.Errorf("empty tls block = %v, want %v:\n%s", got, tc.wantEmptyTLS, cfg)
			}
		})
	}
}
