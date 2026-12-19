package server

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"q8s/internal/traefik"
)

// httpTokenRE matches an HTTP header field name: RFC 7230 tchar.
var httpTokenRE = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

// tcpCatchAllMatch matches every TLS connection regardless of SNI. A
// catch-all HostSNI router owns its entrypoint, which is why it conflicts
// with any other IngressRouteTCP on the same entrypoint.
const tcpCatchAllMatch = "HostSNI(`*`)"

// parseHostSNIMatch parses HostSNI(`h1`) or HostSNI(`h1`, `h2`, ...) into its
// literal hosts. The catch-all is handled by the caller. Anything else,
// including an empty host, another operator and unterminated quoting, is an
// error. The match is written verbatim to the Traefik YAML rule, so the
// parser must not accept a backtick or newline inside a host.
func parseHostSNIMatch(match string) ([]string, error) {
	const prefix = "HostSNI(`"
	const close = ")"
	if !strings.HasPrefix(match, prefix) {
		return nil, fmt.Errorf("expected HostSNI(`host1`, `host2`, ...)")
	}
	rest := match[len(prefix):]
	var hosts []string
	for {
		end := strings.IndexByte(rest, '`')
		if end < 0 {
			return nil, fmt.Errorf("unterminated host")
		}
		host := rest[:end]
		if host == "" {
			return nil, fmt.Errorf("empty host")
		}
		hosts = append(hosts, host)
		rest = rest[end+1:]
		if rest == close {
			return hosts, nil
		}
		if rest == "" || rest[0] != ',' {
			return nil, fmt.Errorf("expected \", \" or %q after host %q", close, host)
		}
		rest = rest[1:]
		for len(rest) > 0 && rest[0] == ' ' {
			rest = rest[1:]
		}
		if rest == "" || rest[0] != '`' {
			return nil, fmt.Errorf("missing host after comma")
		}
		rest = rest[1:]
	}
}

// validateSNIHost checks one host from a HostSNI matcher. Traefik matches
// HostSNI case-insensitively, so uppercase is validated in lower case; the
// match itself is written to the rule verbatim.
func validateSNIHost(value string) error {
	return validateHost(strings.ToLower(value))
}

// validateMiddleware checks the supported Middleware subset. The API calls it
// on create, update, patch and apply, so it is the single choke point.
func validateMiddleware(mw *traefik.Middleware) error {
	if err := validateLabels("metadata.labels", mw.Labels); err != nil {
		return err
	}
	set := 0
	if mw.Spec.IPAllowList != nil {
		set++
	}
	if mw.Spec.RedirectRegex != nil {
		set++
	}
	if mw.Spec.RedirectScheme != nil {
		set++
	}
	if mw.Spec.Headers != nil {
		set++
	}
	if mw.Spec.ReplacePath != nil {
		set++
	}
	if mw.Spec.ReplacePathRegex != nil {
		set++
	}
	if mw.Spec.StripPrefix != nil {
		set++
	}
	if mw.Spec.StripPrefixRegex != nil {
		set++
	}
	if mw.Spec.AddPrefix != nil {
		set++
	}
	if mw.Spec.ForwardAuth != nil {
		set++
	}
	if mw.Spec.BasicAuth != nil {
		set++
	}
	if set != 1 {
		return fmt.Errorf("spec must set exactly one of ipAllowList, redirectRegex, redirectScheme, headers, replacePath, replacePathRegex, stripPrefix, stripPrefixRegex, addPrefix, forwardAuth or basicAuth, got %d", set)
	}

	switch {
	case mw.Spec.IPAllowList != nil:
		return validateIPAllowList(mw.Spec.IPAllowList)
	case mw.Spec.RedirectRegex != nil:
		return validateRedirectRegex(mw.Spec.RedirectRegex)
	case mw.Spec.RedirectScheme != nil:
		return validateRedirectScheme(mw.Spec.RedirectScheme)
	case mw.Spec.Headers != nil:
		return validateHeaders(mw.Spec.Headers)
	case mw.Spec.ReplacePath != nil:
		return validateReplacePath(mw.Spec.ReplacePath)
	case mw.Spec.ReplacePathRegex != nil:
		return validateReplacePathRegex(mw.Spec.ReplacePathRegex)
	case mw.Spec.StripPrefix != nil:
		return validateStripPrefix(mw.Spec.StripPrefix)
	case mw.Spec.StripPrefixRegex != nil:
		return validateStripPrefixRegex(mw.Spec.StripPrefixRegex)
	case mw.Spec.ForwardAuth != nil:
		return validateForwardAuth(mw.Spec.ForwardAuth, mw.Namespace)
	case mw.Spec.BasicAuth != nil:
		return validateBasicAuth(mw.Spec.BasicAuth)
	default:
		return validateAddPrefix(mw.Spec.AddPrefix)
	}
}

// validateBasicAuth checks the supported BasicAuth subset. The Secret name is
// only checked for syntax: Kubernetes accepts a Middleware that references a
// Secret that does not exist yet, and rendering fails closed until it does.
func validateBasicAuth(auth *traefik.BasicAuth) error {
	if auth.Secret == "" {
		return fmt.Errorf("spec.basicAuth.secret is required")
	}
	if msgs := validation.IsDNS1123Subdomain(auth.Secret); len(msgs) > 0 {
		return fmt.Errorf("spec.basicAuth.secret %q is invalid: %s", auth.Secret, strings.Join(msgs, "; "))
	}
	if containsControlChar(auth.Realm) {
		return fmt.Errorf("spec.basicAuth.realm %q contains a control character", auth.Realm)
	}
	if auth.HeaderField != "" && !httpTokenRE.MatchString(auth.HeaderField) {
		return fmt.Errorf("spec.basicAuth.headerField %q is invalid: must be an HTTP header token", auth.HeaderField)
	}
	return nil
}

// parseBasicAuthUsers parses the users key of a basicAuth Secret. Empty lines
// and lines starting with # are ignored. Every remaining line must be
// user:bcrypt-hash with a non-empty user name and a $2y$, $2a$ or $2b$ hash.
// Errors name the line number and never include the line or hash.
func parseBasicAuthUsers(data []byte) ([]string, error) {
	var users []string
	for i, line := range strings.Split(string(data), "\n") {
		lineNo := i + 1
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if containsControlChar(line) {
			return nil, fmt.Errorf("line %d contains a control character", lineNo)
		}
		user, hash, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("line %d is malformed: expected user:hash", lineNo)
		}
		if user == "" {
			return nil, fmt.Errorf("line %d has an empty user name", lineNo)
		}
		if err := validateBasicAuthUserName(user); err != nil {
			return nil, fmt.Errorf("line %d has an invalid user name: %v", lineNo, err)
		}
		if !isBcryptHash(hash) {
			return nil, fmt.Errorf("line %d hash is not bcrypt", lineNo)
		}
		users = append(users, line)
	}
	if len(users) == 0 {
		return nil, fmt.Errorf("contains no valid users")
	}
	return users, nil
}

func validateBasicAuthUserName(user string) error {
	for _, r := range user {
		if r == ':' {
			return fmt.Errorf("must not contain a colon")
		}
		if unicode.IsSpace(r) {
			return fmt.Errorf("must not contain whitespace")
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("must not contain a control character")
		}
	}
	return nil
}

func isBcryptHash(hash string) bool {
	return strings.HasPrefix(hash, "$2y$") ||
		strings.HasPrefix(hash, "$2a$") ||
		strings.HasPrefix(hash, "$2b$")
}

// tlsVersions lists the TLS versions Traefik's TLSOption accepts in
// minVersion and maxVersion.
var tlsVersions = map[string]bool{
	"VersionTLS10": true,
	"VersionTLS11": true,
	"VersionTLS12": true,
	"VersionTLS13": true,
}

// tlsCipherNameRE matches a TLS cipher suite name (TLS_ECDHE_..., upper case)
// and tlsCurveNameRE a curve name (CurveP256, X25519, X25519MLKEM768). The
// values are rendered into the YAML file Traefik loads, so anything else is
// rejected.
var (
	tlsCipherNameRE = regexp.MustCompile(`^[A-Z0-9_]+$`)
	tlsCurveNameRE  = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// clientAuthTypes lists the values Traefik's TLSOption accepts in
// clientAuth.clientAuthType. An empty value means Traefik's default,
// NoClientCert.
var clientAuthTypes = map[string]bool{
	"":                           true,
	"NoClientCert":               true,
	"RequestClientCert":          true,
	"RequireAnyClientCert":       true,
	"VerifyClientCertIfGiven":    true,
	"RequireAndVerifyClientCert": true,
}

// validateTLSOption checks the supported TLSOption subset. The API calls it
// on create, update, patch and apply, so it is the single choke point. As for
// Middleware, the strict decoder has already rejected fields outside the
// subset.
func validateTLSOption(opt *traefik.TLSOption) error {
	if err := validateLabels("metadata.labels", opt.Labels); err != nil {
		return err
	}
	if opt.Spec.MinVersion != "" && !tlsVersions[opt.Spec.MinVersion] {
		return fmt.Errorf("spec.minVersion %q is invalid: must be one of VersionTLS10, VersionTLS11, VersionTLS12 or VersionTLS13", opt.Spec.MinVersion)
	}
	if opt.Spec.MaxVersion != "" && !tlsVersions[opt.Spec.MaxVersion] {
		return fmt.Errorf("spec.maxVersion %q is invalid: must be one of VersionTLS10, VersionTLS11, VersionTLS12 or VersionTLS13", opt.Spec.MaxVersion)
	}
	for i, suite := range opt.Spec.CipherSuites {
		if !tlsCipherNameRE.MatchString(suite) {
			return fmt.Errorf("spec.cipherSuites[%d] %q is invalid: must contain only A-Z, 0-9 and '_'", i, suite)
		}
	}
	for i, curve := range opt.Spec.CurvePreferences {
		if !tlsCurveNameRE.MatchString(curve) {
			return fmt.Errorf("spec.curvePreferences[%d] %q is invalid: must contain only letters, digits and '_'", i, curve)
		}
	}
	for i, protocol := range opt.Spec.ALPNProtocols {
		if err := validateALPNProtocol(protocol); err != nil {
			return fmt.Errorf("spec.alpnProtocols[%d] %q is invalid: %w", i, protocol, err)
		}
	}
	if auth := opt.Spec.ClientAuth; auth != nil {
		if !clientAuthTypes[auth.ClientAuthType] {
			return fmt.Errorf("spec.clientAuth.clientAuthType %q is invalid: must be one of NoClientCert, RequestClientCert, RequireAnyClientCert, VerifyClientCertIfGiven or RequireAndVerifyClientCert", auth.ClientAuthType)
		}
		for i, secretName := range auth.SecretNames {
			if msgs := validation.IsDNS1123Subdomain(secretName); len(msgs) > 0 {
				return fmt.Errorf("spec.clientAuth.secretNames[%d] %q is invalid: %s", i, secretName, strings.Join(msgs, "; "))
			}
		}
		// Traefik verifies a client certificate against the CAs from these
		// Secrets. Without any, every client would be rejected, which is a
		// configuration mistake worth catching at admission time rather
		// than as a mysterious handshake failure.
		if (auth.ClientAuthType == "VerifyClientCertIfGiven" || auth.ClientAuthType == "RequireAndVerifyClientCert") && len(auth.SecretNames) == 0 {
			return fmt.Errorf("spec.clientAuth.clientAuthType %q requires at least one entry in spec.clientAuth.secretNames", auth.ClientAuthType)
		}
	}
	return nil
}

// validateALPNProtocol checks Traefik's ALPN value rules: 1 to 255 bytes of
// printable ASCII without spaces, backtick, quote or backslash. The value is
// written into the generated YAML, so the quote and backslash are excluded
// rather than escaped.
func validateALPNProtocol(value string) error {
	if len(value) == 0 || len(value) > 255 {
		return fmt.Errorf("must be between 1 and 255 bytes")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c < 0x21 || c > 0x7e {
			return fmt.Errorf("must contain only printable ASCII characters without spaces")
		}
		switch c {
		case '`', '\'', '"', '\\':
			return fmt.Errorf("must not contain a backtick, quote or backslash")
		}
	}
	return nil
}

func validateIPAllowList(list *traefik.IPAllowList) error {
	// An allowlist with no sources is almost certainly a mistake in the
	// manifest (an unset variable), and what Traefik does with it is not
	// what anyone protecting an admin UI wants to rely on.
	if len(list.SourceRange) == 0 {
		return fmt.Errorf("spec.ipAllowList.sourceRange must list at least one IP or CIDR")
	}
	for _, source := range list.SourceRange {
		if err := validateIPOrCIDR("sourceRange", source); err != nil {
			return err
		}
	}
	if list.IPStrategy != nil {
		if list.IPStrategy.Depth < 0 {
			return fmt.Errorf("spec.ipAllowList.ipStrategy.depth %d is invalid: must be >= 0", list.IPStrategy.Depth)
		}
		for _, ip := range list.IPStrategy.ExcludedIPs {
			if err := validateIPOrCIDR("ipStrategy.excludedIPs", ip); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateIPOrCIDR(field, value string) error {
	if value == "" {
		return fmt.Errorf("spec.%s contains an empty IP or CIDR", field)
	}
	if net.ParseIP(value) != nil {
		return nil
	}
	if _, _, err := net.ParseCIDR(value); err != nil {
		return fmt.Errorf("spec.%s value %q is invalid: must be an IP address or CIDR", field, value)
	}
	return nil
}

func validateRedirectRegex(redirect *traefik.RedirectRegex) error {
	if redirect.Regex == "" {
		return fmt.Errorf("spec.redirectRegex.regex is required")
	}
	if _, err := regexp.Compile(redirect.Regex); err != nil {
		return fmt.Errorf("spec.redirectRegex.regex %q is invalid: %s", redirect.Regex, err.Error())
	}
	return nil
}

func validateRedirectScheme(redirect *traefik.RedirectScheme) error {
	if redirect.Scheme != "http" && redirect.Scheme != "https" {
		return fmt.Errorf("spec.redirectScheme.scheme %q is invalid: must be http or https", redirect.Scheme)
	}
	if redirect.Port != "" {
		for _, r := range redirect.Port {
			if r < '0' || r > '9' {
				return fmt.Errorf("spec.redirectScheme.port %q is invalid: must contain digits only", redirect.Port)
			}
		}
	}
	return nil
}

func validateReplacePath(replace *traefik.ReplacePath) error {
	return validateAbsolutePath("replacePath.path", replace.Path)
}

func validateReplacePathRegex(replace *traefik.ReplacePathRegex) error {
	if err := validateRegex("replacePathRegex.regex", replace.Regex); err != nil {
		return err
	}
	if containsControlChar(replace.Replacement) {
		return fmt.Errorf("spec.replacePathRegex.replacement %q contains a control character", replace.Replacement)
	}
	return nil
}

func validateStripPrefix(strip *traefik.StripPrefix) error {
	if len(strip.Prefixes) == 0 {
		return fmt.Errorf("spec.stripPrefix.prefixes must list at least one prefix")
	}
	for i, prefix := range strip.Prefixes {
		if err := validateAbsolutePath(fmt.Sprintf("stripPrefix.prefixes[%d]", i), prefix); err != nil {
			return err
		}
	}
	return nil
}

func validateStripPrefixRegex(strip *traefik.StripPrefixRegex) error {
	if len(strip.Regex) == 0 {
		return fmt.Errorf("spec.stripPrefixRegex.regex must list at least one regular expression")
	}
	for i, expression := range strip.Regex {
		if err := validateRegex(fmt.Sprintf("stripPrefixRegex.regex[%d]", i), expression); err != nil {
			return err
		}
	}
	return nil
}

func validateAddPrefix(prefix *traefik.AddPrefix) error {
	return validateAbsolutePath("addPrefix.prefix", prefix.Prefix)
}

func validateAbsolutePath(field, value string) error {
	if value == "" {
		return fmt.Errorf("spec.%s is required", field)
	}
	if containsControlChar(value) {
		return fmt.Errorf("spec.%s %q contains a control character", field, value)
	}
	if !strings.HasPrefix(value, "/") {
		return fmt.Errorf("spec.%s %q is invalid: must start with \"/\"", field, value)
	}
	return nil
}

func validateRegex(field, value string) error {
	if value == "" {
		return fmt.Errorf("spec.%s is required", field)
	}
	if containsControlChar(value) {
		return fmt.Errorf("spec.%s %q contains a control character", field, value)
	}
	if _, err := regexp.Compile(value); err != nil {
		return fmt.Errorf("spec.%s %q is invalid: %s", field, value, err.Error())
	}
	return nil
}

func validateHeaders(headers *traefik.Headers) error {
	for field, values := range map[string]map[string]string{
		"customRequestHeaders":  headers.CustomRequestHeaders,
		"customResponseHeaders": headers.CustomResponseHeaders,
	} {
		for name, value := range values {
			if !httpTokenRE.MatchString(name) {
				return fmt.Errorf("spec.headers.%s name %q is invalid: must be an HTTP header token", field, name)
			}
			if containsCRLFOrNUL(value) {
				return fmt.Errorf("spec.headers.%s[%q] value contains a CR, LF or NUL character", field, name)
			}
		}
	}
	if headers.STSSeconds < 0 {
		return fmt.Errorf("spec.headers.stsSeconds %d is invalid: must be >= 0", headers.STSSeconds)
	}
	return nil
}

func containsCRLFOrNUL(value string) bool {
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\r', '\n', 0:
			return true
		}
	}
	return false
}

func containsControlChar(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return true
		}
	}
	return false
}

// validateIngressRouteTCP checks the supported IngressRouteTCP subset.
func validateIngressRouteTCP(irt *traefik.IngressRouteTCP) error {
	if err := validateLabels("metadata.labels", irt.Labels); err != nil {
		return err
	}
	if len(irt.Spec.EntryPoints) == 0 {
		return fmt.Errorf("spec.entryPoints is required and must contain at least one entrypoint")
	}
	for _, entryPoint := range irt.Spec.EntryPoints {
		if !traefikNameRE.MatchString(entryPoint) {
			return fmt.Errorf("spec.entryPoints value %q is invalid: must start with an alphanumeric character and contain only alphanumeric characters, '.', '_' or '-'", entryPoint)
		}
	}
	if len(irt.Spec.Routes) == 0 {
		return fmt.Errorf("spec.routes is required and must contain at least one route")
	}
	if tls := irt.Spec.TLS; tls != nil {
		if tls.CertResolver != "" && !traefikNameRE.MatchString(tls.CertResolver) {
			return fmt.Errorf("spec.tls.certResolver value %q is invalid: must start with an alphanumeric character and contain only alphanumeric characters, '.', '_' or '-'", tls.CertResolver)
		}
		if tls.Options != nil {
			if !traefikNameRE.MatchString(tls.Options.Name) {
				return fmt.Errorf("spec.tls.options.name %q is invalid: must start with an alphanumeric character and contain only alphanumeric characters, '.', '_' or '-'", tls.Options.Name)
			}
			if tls.Options.Namespace != "" {
				if err := validateName("namespace", tls.Options.Namespace); err != nil {
					return fmt.Errorf("spec.tls.options.namespace: %w", err)
				}
			}
		}
		for i, domain := range tls.Domains {
			if err := validateHost(domain.Main); err != nil {
				return fmt.Errorf("spec.tls.domains[%d].main: %w", i, err)
			}
			for j, san := range domain.SANs {
				if err := validateHost(san); err != nil {
					return fmt.Errorf("spec.tls.domains[%d].sans[%d]: %w", i, j, err)
				}
			}
		}
	}
	for i, route := range irt.Spec.Routes {
		if route.Match != tcpCatchAllMatch {
			hosts, err := parseHostSNIMatch(route.Match)
			if err != nil {
				return fmt.Errorf("spec.routes[%d].match %q is not supported: only HostSNI(`*`) or HostSNI(`host1`, `host2`, ...) with literal hosts is supported: %s", i, route.Match, err.Error())
			}
			for _, host := range hosts {
				if err := validateSNIHost(host); err != nil {
					return fmt.Errorf("spec.routes[%d].match %q: %w", i, route.Match, err)
				}
			}
			if irt.Spec.TLS == nil {
				return fmt.Errorf("spec.routes[%d].match %q requires spec.tls: Traefik cannot read SNI from a plain TCP stream", i, route.Match)
			}
		}
		if len(route.Services) != 1 {
			return fmt.Errorf("spec.routes[%d].services must contain exactly one service, got %d", i, len(route.Services))
		}
		svc := route.Services[0]
		if err := validateName("service name", svc.Name); err != nil {
			return fmt.Errorf("spec.routes[%d].services[0].name: %w", i, err)
		}
		switch svc.Port.Type {
		case intstr.String:
			if err := validateName("service port name", svc.Port.StrVal); err != nil {
				return fmt.Errorf("spec.routes[%d].services[0].port: %w", i, err)
			}
		default:
			if err := validatePort(svc.Port.IntVal); err != nil {
				return fmt.Errorf("spec.routes[%d].services[0].port: %w", i, err)
			}
		}
		if svc.ProxyProtocol != nil && svc.ProxyProtocol.Version != 1 && svc.ProxyProtocol.Version != 2 {
			return fmt.Errorf("spec.routes[%d].services[0].proxyProtocol.version %d is invalid: must be 1 or 2", i, svc.ProxyProtocol.Version)
		}
	}
	return nil
}

// ingressRouteTCPHosts returns the literal HostSNI hosts of an
// IngressRouteTCP and whether it has a catch-all route.
func ingressRouteTCPHosts(irt *traefik.IngressRouteTCP) (hosts []string, catchAll bool) {
	for _, route := range irt.Spec.Routes {
		if route.Match == tcpCatchAllMatch {
			catchAll = true
			continue
		}
		parsed, err := parseHostSNIMatch(route.Match)
		if err != nil {
			continue
		}
		hosts = append(hosts, parsed...)
	}
	return hosts, catchAll
}

// ingressRouteTCPConflict returns an error when another IngressRouteTCP (in any
// namespace) already owns one of obj's entrypoints for the same traffic. A
// catch-all HostSNI route occupies the whole entrypoint, and two routers that
// list the same HostSNI host would shadow each other in Traefik's TCP router
// table.
func (s *Server) ingressRouteTCPConflict(obj *traefik.IngressRouteTCP) error {
	objHosts, objCatchAll := ingressRouteTCPHosts(obj)
	for _, other := range s.config.Store.AllIngressRouteTCPs() {
		if other.Namespace == obj.Namespace && other.Name == obj.Name {
			continue
		}
		entryPoint := sharedEntryPoint(obj.Spec.EntryPoints, other.Spec.EntryPoints)
		if entryPoint == "" {
			continue
		}
		otherHosts, otherCatchAll := ingressRouteTCPHosts(other)
		if objCatchAll || otherCatchAll {
			return fmt.Errorf("entryPoint %q is already used by IngressRouteTCP %s/%s (catch-all)", entryPoint, other.Namespace, other.Name)
		}
		for _, host := range objHosts {
			for _, used := range otherHosts {
				if strings.EqualFold(host, used) {
					return fmt.Errorf("entryPoint %q is already used by IngressRouteTCP %s/%s for host %q", entryPoint, other.Namespace, other.Name, host)
				}
			}
		}
	}
	return nil
}

func sharedEntryPoint(a, b []string) string {
	for _, entryPoint := range a {
		for _, used := range b {
			if entryPoint == used {
				return entryPoint
			}
		}
	}
	return ""
}
