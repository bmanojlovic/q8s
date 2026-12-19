package server

import (
	"fmt"
	"net/http"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
)

// cert-manager's ingress-shim annotations. q8s does not run cert-manager (it
// needs admission webhooks q8s does not call); instead an Ingress that names
// an issuer and has spec.tls is served by the Traefik certResolver of the same
// name, so Traefik obtains and renews the certificate itself. q8s is the
// target of the translation, never a certificate source: the Secret named in
// spec.tls[].secretName is not created and not read. That is the named
// deviation, reported as an API warning on every write.
const (
	annCertManagerClusterIssuer = "cert-manager.io/cluster-issuer"
	annCertManagerIssuer        = "cert-manager.io/issuer"
)

// certManagerIssuer returns the cert-manager annotation an Ingress names an
// issuer with, and the issuer. cluster-issuer wins when both are set.
func certManagerIssuer(annotations map[string]string) (string, string) {
	for _, key := range []string{annCertManagerClusterIssuer, annCertManagerIssuer} {
		if v := strings.TrimSpace(annotations[key]); v != "" {
			return key, v
		}
	}
	return "", ""
}

// ingressTLSWarning explains how the TLS of an Ingress is served on q8s when
// spec.tls names a Secret, which q8s never reads. Empty when there is nothing
// to say.
func ingressTLSWarning(ing *networkingv1.Ingress) string {
	var secrets []string
	for _, tls := range ing.Spec.TLS {
		if tls.SecretName != "" {
			secrets = append(secrets, fmt.Sprintf("%q", tls.SecretName))
		}
	}
	key, issuer := certManagerIssuer(ing.Annotations)
	if len(secrets) == 0 && key == "" {
		return ""
	}
	if len(ing.Spec.TLS) == 0 {
		return fmt.Sprintf("annotation %s has no effect without spec.tls", key)
	}
	secretList := strings.Join(secrets, ", ")
	if v := ing.Annotations[annRouterTLSCertResolver]; v != "" {
		if len(secrets) == 0 {
			return ""
		}
		return fmt.Sprintf("spec.tls secretName %s is not read on q8s; Traefik certResolver %q serves the certificate", secretList, v)
	}
	if key != "" {
		if err := validateTraefikName(annRouterTLSCertResolver, issuer); err != nil {
			return fmt.Sprintf("annotation %s value %q is not a valid Traefik certResolver name and is ignored; Traefik serves its default certificate", key, issuer)
		}
		msg := fmt.Sprintf("annotation %s %q is served by Traefik certResolver %q (q8s does not run cert-manager)", key, issuer, issuer)
		if len(secrets) > 0 {
			msg += fmt.Sprintf("; Secret %s is not created", secretList)
		}
		return msg
	}
	return fmt.Sprintf("spec.tls secretName %s is not read on q8s; Traefik serves its default certificate unless the %s or %s annotation names a certResolver", secretList, annRouterTLSCertResolver, annCertManagerClusterIssuer)
}

// addIngressTLSWarning adds ingressTLSWarning as a Kubernetes API warning.
func addIngressTLSWarning(w http.ResponseWriter, ing *networkingv1.Ingress) {
	if msg := ingressTLSWarning(ing); msg != "" {
		w.Header().Add("Warning", fmt.Sprintf("299 - %q", msg))
	}
}
