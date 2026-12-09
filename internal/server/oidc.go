package server

import "net/http"

// The ServiceAccount issuer discovery endpoints of kube-apiserver. q8s has
// no issuer: ServiceAccounts get pod-bound client certificates through the
// exec credential plugin, never JWTs, so there is no OpenID configuration and
// no key set to publish. Clients such as fabric8 probe the first path at
// startup; a clear 404 tells them there is nothing, where a 403 made it look
// like a permission problem.
const (
	oidcDiscoveryPath = "/.well-known/openid-configuration"
	oidcJWKSPath      = "/openid/v1/jwks"
)

func (s *Server) handleNoServiceAccountIssuer(w http.ResponseWriter, r *http.Request) {
	s.respondStatus(w, http.StatusNotFound, "NotFound",
		"q8s has no ServiceAccount token issuer: ServiceAccount credentials are pod-bound client certificates, not JWTs")
}
