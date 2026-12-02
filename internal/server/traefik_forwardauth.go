package server

import (
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/traefik"
)

// forwardAuthAddress is a validated spec.forwardAuth.address. A host in the
// Middleware's own namespace names a Service that q8s resolves to the same
// pod addresses an Ingress backend uses; every other host is rendered
// verbatim and is administrator-only.
type forwardAuthAddress struct {
	url         *url.URL
	service     string
	inNamespace bool
	port        int32
	hasPort     bool
}

// parseForwardAuthAddress validates the URL and classifies its host. It is
// used at the API boundary and again when the file provider config is
// rendered, so a corrupted store entry can never turn into an empty or
// attacker-shaped address.
func parseForwardAuthAddress(raw, namespace string) (*forwardAuthAddress, error) {
	if raw == "" {
		return nil, fmt.Errorf("must not be empty")
	}
	if containsControlChar(raw) {
		return nil, fmt.Errorf("must not contain control characters")
	}
	// These characters can terminate a YAML or TOML scalar in hand-written
	// config. The generated file is marshalled, but rejecting them here keeps
	// the address within the same shape as the other URL-like fields q8s
	// accepts.
	if strings.ContainsAny(raw, "\"`\\") {
		return nil, fmt.Errorf("must not contain a double quote, backtick or backslash")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("is not a valid URL: %s", err.Error())
	}
	if !u.IsAbs() || u.Host == "" {
		return nil, fmt.Errorf("must be an absolute URL with a host")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("scheme %q is invalid: must be http or https", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("must not contain user information")
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("must contain a host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("port is empty")
	}

	result := &forwardAuthAddress{url: u}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("port %q is invalid: must be between 1 and 65535", port)
		}
		result.port = int32(n)
		result.hasPort = true
	}

	// An IP literal is always an external address, including an IPv6
	// literal whose colons must not be read as Service labels.
	if net.ParseIP(host) != nil {
		return result, nil
	}

	service, inNamespace, err := forwardAuthServiceHost(host, namespace)
	if err != nil {
		return nil, err
	}
	if inNamespace {
		result.service = service
		result.inNamespace = true
		return result, nil
	}
	if err := validateForwardAuthHost(host); err != nil {
		return nil, err
	}
	return result, nil
}

// forwardAuthServiceHost recognises the four Service address forms whose
// namespace is the Middleware's own namespace. A Service name is validated
// even when the namespace matches, because it is looked up in the store.
func forwardAuthServiceHost(host, namespace string) (service string, inNamespace bool, err error) {
	labels := strings.Split(strings.ToLower(host), ".")
	switch {
	case len(labels) == 1:
		service = labels[0]
	case len(labels) == 2 && labels[1] == namespace:
		service = labels[0]
	case len(labels) == 3 && labels[1] == namespace && labels[2] == "svc":
		service = labels[0]
	case len(labels) == 5 && labels[1] == namespace && labels[2] == "svc" && labels[3] == "cluster" && labels[4] == "local":
		service = labels[0]
	default:
		return "", false, nil
	}
	if err := validateName("forwardAuth.address service", service); err != nil {
		return "", false, err
	}
	return service, true, nil
}

// validateForwardAuthHost accepts an IP literal or a DNS host name. Hosts
// are matched case-insensitively, as DNS is.
func validateForwardAuthHost(host string) error {
	lower := strings.ToLower(host)
	if net.ParseIP(lower) != nil {
		return nil
	}
	return validateHost(lower)
}

// validateForwardAuth checks the supported fields and the address rule.
func validateForwardAuth(auth *traefik.ForwardAuth, namespace string) error {
	if auth == nil {
		return nil
	}
	if _, err := parseForwardAuthAddress(auth.Address, namespace); err != nil {
		return fmt.Errorf("spec.forwardAuth.address %q is invalid: %w", auth.Address, err)
	}
	for _, field := range []struct {
		name   string
		values []string
	}{
		{"authResponseHeaders", auth.AuthResponseHeaders},
		{"authRequestHeaders", auth.AuthRequestHeaders},
		{"addAuthCookiesToResponse", auth.AddAuthCookiesToResponse},
	} {
		for i, value := range field.values {
			if !httpTokenRE.MatchString(value) {
				return fmt.Errorf("spec.forwardAuth.%s[%d] %q is invalid: must be an HTTP token", field.name, i, value)
			}
		}
	}
	if auth.AuthResponseHeadersRegex != "" {
		if err := validateRegex("forwardAuth.authResponseHeadersRegex", auth.AuthResponseHeadersRegex); err != nil {
			return err
		}
	}
	if auth.HeaderField != "" && !httpTokenRE.MatchString(auth.HeaderField) {
		return fmt.Errorf("spec.forwardAuth.headerField %q is invalid: must be an HTTP header token", auth.HeaderField)
	}
	if auth.MaxBodySize != nil && *auth.MaxBodySize < 0 {
		return fmt.Errorf("spec.forwardAuth.maxBodySize %d is invalid: must be >= 0", *auth.MaxBodySize)
	}
	return nil
}

// forwardAuthHostAccessReasons lists the address when it does not name a
// Service in the Middleware's own namespace. Such an address reaches host or
// external networking and follows the same administrator-only rule as an
// ExternalName Service.
func forwardAuthHostAccessReasons(mw *traefik.Middleware) []string {
	if mw == nil || mw.Spec.ForwardAuth == nil {
		return nil
	}
	address, err := parseForwardAuthAddress(mw.Spec.ForwardAuth.Address, mw.Namespace)
	if err != nil || address.inNamespace {
		// Invalid addresses are rejected as 422 before this check.
		return nil
	}
	return []string{fmt.Sprintf("spec.forwardAuth.address %q is outside namespace %q", mw.Spec.ForwardAuth.Address, mw.Namespace)}
}

// forwardAuthServicePort maps the optional address port to the Service port
// the backend resolver expects. Without an explicit port the scheme default
// is used when the Service publishes it, otherwise a single-port Service
// supplies its only port. A Service with several ports and no matching
// default fails closed.
func forwardAuthServicePort(address *forwardAuthAddress, svc *corev1.Service) int32 {
	if address.hasPort {
		return address.port
	}
	port := int32(80)
	if address.url.Scheme == "https" {
		port = 443
	}
	if svc == nil {
		return port
	}
	for _, servicePort := range svc.Spec.Ports {
		if servicePort.Port == port {
			return port
		}
	}
	if len(svc.Spec.Ports) == 1 {
		return svc.Spec.Ports[0].Port
	}
	return port
}

// forwardAuthURLWithBackend keeps the original scheme, path and query and
// replaces only the host and port with the resolved backend address.
func forwardAuthURLWithBackend(original, backend *url.URL) string {
	out := *backend
	out.Scheme = original.Scheme
	out.User = nil
	out.Path = original.Path
	out.RawPath = original.RawPath
	out.RawQuery = original.RawQuery
	out.ForceQuery = original.ForceQuery
	out.Fragment = original.Fragment
	out.RawFragment = original.RawFragment
	return out.String()
}

// forwardAuthFailClosedAddress keeps the path and query but points at a
// closed loopback port. Traefik's forwardAuth treats a dial failure as a
// denied request, which is the safe result for a Service that does not exist
// or has no reachable endpoint.
func forwardAuthFailClosedAddress(original *url.URL) string {
	backend := &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	if original != nil {
		if original.Scheme == "https" {
			backend.Scheme = "https"
		}
		return forwardAuthURLWithBackend(original, backend)
	}
	return backend.String()
}

// renderForwardAuthAddress resolves an in-namespace Service address through
// the Ingress/IngressRouteTCP backend resolver. An external address is
// rendered verbatim; an in-namespace address with no reachable backend is
// rendered at a fail-closed address rather than an empty one.
func (s *Server) renderForwardAuthAddress(mw *traefik.Middleware) string {
	auth := mw.Spec.ForwardAuth
	if auth == nil {
		return ""
	}
	address, err := parseForwardAuthAddress(auth.Address, mw.Namespace)
	if err != nil {
		fmt.Printf("traefik config: middleware %s/%s: invalid forwardAuth address %q: %v\n", mw.Namespace, mw.Name, auth.Address, err)
		return forwardAuthFailClosedAddress(nil)
	}
	if !address.inNamespace {
		return auth.Address
	}

	svc, _ := s.config.Store.GetService(mw.Namespace, address.service)
	port := forwardAuthServicePort(address, svc)
	servers := s.ingressBackendServers(mw.Namespace, address.service, port, "")
	if len(servers) == 0 {
		fmt.Printf("traefik config: middleware %s/%s: forwardAuth Service %q has no reachable backend, using a fail-closed address\n", mw.Namespace, mw.Name, address.service)
		return forwardAuthFailClosedAddress(address.url)
	}
	sort.Strings(servers)
	backend, err := url.Parse(servers[0])
	if err != nil {
		fmt.Printf("traefik config: middleware %s/%s: invalid resolved forwardAuth backend %q: %v\n", mw.Namespace, mw.Name, servers[0], err)
		return forwardAuthFailClosedAddress(address.url)
	}
	return forwardAuthURLWithBackend(address.url, backend)
}
