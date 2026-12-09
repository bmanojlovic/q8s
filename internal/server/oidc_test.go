package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOIDCDiscoveryPathsAreDiscoveryAndNotFound(t *testing.T) {
	for _, path := range []string{oidcDiscoveryPath, oidcJWKSPath} {
		if !isDiscoveryRequest(requestAttributes{Verb: "get", Path: path}) {
			t.Errorf("%s is not treated as discovery (would be 403 for ServiceAccounts)", path)
		}
		srv := &Server{mux: http.NewServeMux()}
		srv.mux.HandleFunc(path, srv.handleNoServiceAccountIssuer)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}
