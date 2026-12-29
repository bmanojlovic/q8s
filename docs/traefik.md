# Traefik Middleware, TLSOption and IngressRouteTCP

q8s serves a subset of Traefik's own `traefik.io/v1alpha1` resources, so the
same manifests that work on a real Kubernetes cluster with the Traefik
Kubernetes provider also work here:

- `Middleware` for the HTTP middlewares needed by web front ends: IP
  allowlists, redirects, path rewriting, security headers and forward
  authentication.
- `TLSOption` for TLS connection settings such as the minimum version, the
  advertised ALPN protocols and client certificate authentication (mTLS).
- `IngressRouteTCP` for TCP entrypoints such as mail ports, including the
  PROXY protocol, TLS passthrough and TLS termination with a certificate
  resolver and optional TLS options.

All three kinds are stored like any other q8s object, appear in discovery
under `traefik.io/v1alpha1`, and are accepted by `kubectl`, the Python client
and Terraform's `kubernetes_manifest`.

## Traefik version

q8s does not ship Traefik; you run it as an ordinary pod. Use **Traefik v3.7.17 or
newer** (e.g. `image: traefik:v3.7.17`): it is the first release with
andybalholm/brotli v1.2.7, which fixes CVE-2026-111497. Pin an exact tag rather than `traefik:v3` or `latest`, so the version
you run is the version you checked.

## Generated files

q8s translates these kinds into [Traefik file-provider](https://doc.traefik.io/traefik/providers/file/)
configuration in the same directory as Ingress files (`TraefikDir`:
`~/.local/share/q8s/traefik/`, or `/etc/q8s/traefik/` for rootful q8s):

| Object | File | Traefik object name |
|---|---|---|
| `Middleware default/allow` | `middleware_default_allow.yaml` | `default-allow` |
| `TLSOption default/http1` | `tlsoption_default_http1.yaml` | `default-http1` |
| `IngressRouteTCP default/smtp` | `tcp_default_smtp.yaml` | `default_smtp_0`, `default_smtp_1`, ... |
| `Ingress default/web` | `default_web.yaml` | `default_web_0`, `default_web_1`, ... |

Files are written atomically and are left untouched when their content has
not changed, because Traefik's file watcher reloads on every write. Deleting
the object or its namespace deletes the file. Startup reconciliation writes
any file that is missing.

## Middleware

The API accepts exactly one middleware type per object. Setting zero or more
than one type is rejected with HTTP 422, as is any field outside the subset
below. That includes Traefik types q8s does not render, such as `rateLimit`
or `chain`: a manifest is either fully supported or rejected, it is never
silently pruned.

### `ipAllowList`

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: admin-allow
  namespace: default
spec:
  ipAllowList:
    sourceRange:
      - 203.0.113.7/32
      - 10.0.0.0/8
    ipStrategy:
      depth: 1
      excludedIPs:
        - 192.0.2.10
    rejectStatusCode: 403
```

- `sourceRange` entries must be an IP address or CIDR.
- `ipStrategy.depth` must be zero or greater.
- `ipStrategy.excludedIPs` entries must be an IP address or CIDR.

### `redirectRegex`

```yaml
spec:
  redirectRegex:
    regex: "^https://www\\.example\\.com/(.*)"
    replacement: "https://example.com/${1}"
    permanent: true
```

`regex` must compile with Go's `regexp` package.

### `redirectScheme`

```yaml
spec:
  redirectScheme:
    scheme: https
    port: "443"
    permanent: true
```

`scheme` must be `http` or `https`. `port`, when set, must contain digits
only.

### `headers`

```yaml
spec:
  headers:
    customRequestHeaders:
      X-Real-IP: remoteAddr
    customResponseHeaders:
      X-Frame-Options: SAMEORIGIN
    stsSeconds: 31536000
    stsIncludeSubdomains: true
    stsPreload: true
    forceSTSHeader: true
    frameDeny: true
    contentTypeNosniff: true
    browserXssFilter: true
    referrerPolicy: no-referrer
    contentSecurityPolicy: "default-src 'self'"
    permissionsPolicy: "geolocation=()"
    customFrameOptionsValue: SAMEORIGIN
```

Custom header names must be valid HTTP token characters. Values may not
contain CR, LF or NUL. `stsSeconds` must not be negative.

### `replacePath`

```yaml
spec:
  replacePath:
    path: /new/path
```

`path` is required and must start with `/`.

### `replacePathRegex`

```yaml
spec:
  replacePathRegex:
    regex: "^/old/(.*)"
    replacement: "/new/${1}"
```

`regex` is required and must compile with Go's `regexp` package.
`replacement` may be empty.

### `stripPrefix`

```yaml
spec:
  stripPrefix:
    prefixes:
      - /api
      - /v1
```

`prefixes` must contain at least one entry. Every entry must be non-empty and
start with `/`. `forceSlash` is deprecated in Traefik v3 and is not accepted.

### `stripPrefixRegex`

```yaml
spec:
  stripPrefixRegex:
    regex:
      - "^/api/v[0-9]+"
      - "^/legacy"
```

`regex` must contain at least one entry. Every entry must be non-empty and
compile with Go's `regexp` package.

### `addPrefix`

```yaml
spec:
  addPrefix:
    prefix: /base
```

`prefix` is required and must start with `/`.

Path and regex fields may not contain control characters (anything below
0x20 or 0x7f).

### `forwardAuth`

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: demo-auth
  namespace: demo
spec:
  forwardAuth:
    address: http://auth.demo.svc.cluster.local/ingress/validate_session
    trustForwardHeader: true
    authResponseHeaders:
      - X-Ingress-Path
```

Supported fields are `address`, `trustForwardHeader`,
`authResponseHeaders`, `authResponseHeadersRegex`, `authRequestHeaders`,
`addAuthCookiesToResponse`, `forwardBody`, `maxBodySize`,
`preserveLocationHeader` and `headerField`. `tls` references Secrets and is
outside the subset, so it is rejected as an unknown field with HTTP 422,
as are unknown TLSOption fields. Other Traefik forwardAuth
fields that q8s does not render, such as `preserveRequestMethod` and
`maxResponseBodySize`, are rejected too.

`address` is required and must be an absolute `http` or `https` URL. It may
not contain user information (a `user:password@` part), control characters,
or a double quote, backtick or backslash. Header and cookie names must be
HTTP tokens, `authResponseHeadersRegex` must compile with Go's `regexp`
package, and `maxBodySize` must not be negative.

#### Address rule

An address whose host names a Service in the Middleware's own namespace is
resolved to the backend address Traefik can actually reach, using the same
Service selector and port resolution as an Ingress backend. All four of
these forms are in-namespace, where `demo` is the Middleware's namespace:

- `http://auth/...`
- `http://auth.demo/...`
- `http://auth.demo.svc/...`
- `http://auth.demo.svc.cluster.local/...`

A port is optional. When it is present it is the Service port; when it is
absent the scheme default (80 or 443) is used if the Service publishes it,
otherwise a single-port Service supplies its only port. A bridged pod is
reached at `<pod>.<namespace>:<containerPort>`; a hostNetwork pod is reached
at its published `hostIP:hostPort`; an ExternalName Service is reached at
its external name. The scheme, path and query from the Middleware are kept.
Anyone who may create Middlewares may use an in-namespace Service address.

If the Service does not exist or has no reachable endpoint, the file still
contains the Middleware, with the original path and query on a closed
loopback address (`127.0.0.1:1`). Traefik's forwardAuth then fails to connect
and denies the request, rather than forwarding it unauthenticated. The file
is re-rendered when the backing pods or Service change, just like an Ingress
backend.

Every other address is host access and only an administrator may configure
it: an IP address, an external host name, or a Service in another namespace.
It is rendered verbatim after URL validation. A non-administrator who tries
to create, update or patch such a Middleware gets HTTP 403.

For the example, if `auth` is backed by pod `auth-0` on container port 8080,
the generated file contains:

```yaml
http:
  middlewares:
    demo-demo-auth:
      forwardAuth:
        address: http://auth-0.demo:8080/ingress/validate_session
        authResponseHeaders:
        - X-Ingress-Path
        trustForwardHeader: true
```

### `basicAuth`

`basicAuth` protects an Ingress with users from a Secret in the same namespace.
The Secret's `users` key holds htpasswd lines, one `user:hash` per line. Empty
lines and lines starting with `#` are ignored.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: demo-auth-users
  namespace: demo
type: Opaque
stringData:
  users: |
    alice:$2y$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy
---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: demo-auth
  namespace: demo
spec:
  basicAuth:
    secret: demo-auth-users
    realm: Demo
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: demo-app
  namespace: demo
  annotations:
    traefik.ingress.kubernetes.io/router.middlewares: demo-demo-auth@kubernetescrd
spec:
  rules:
    - host: app.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: demo-app
                port:
                  number: 80
```

A second Ingress without the annotation is not protected by this Middleware.
Generate a bcrypt hash with:

```sh
htpasswd -nbB alice secret
```

Supported fields are `secret`, `realm`, `removeHeader` and `headerField`;
`users` and `usersFile` are rejected with HTTP 422, as is any other unknown
field. `secret` is required and must be a valid DNS-1123 subdomain name.
`headerField`, when set, must be a valid HTTP header field name (RFC 7230
token). `realm` may not contain control characters.

Only bcrypt hashes are accepted: each hash must start with `$2y$`, `$2a$` or
`$2b$`. A user name must be non-empty and contain no colon, whitespace or
control characters.

**bcrypt-only deviation.** Upstream Traefik also accepts MD5 (`$apr1$`) and
SHA1 (`{SHA}`) hashes. q8s accepts only bcrypt. When a Middleware in the
namespace references the Secret through `basicAuth` and the `users` key is
present but invalid, writing the Secret is rejected with HTTP 422 naming the
bad line number. The error never echoes the hash. A Secret that no Middleware
references is not checked.

**`removeHeader` default deviation.** When `removeHeader` is omitted q8s
renders `true`, so the backend never sees the credentials. Upstream Traefik
defaults this option to `false`. Set `removeHeader: false` explicitly to keep
the header.

The file contains the inline `users` list, not a Secret reference or a
`usersFile` path:

```yaml
http:
  middlewares:
    demo-demo-auth:
      basicAuth:
        realm: Demo
        removeHeader: true
        users:
        - alice:$2y$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy
```

Rendering is fail closed. If the Secret is missing, has no `users` key, has
zero valid users, or contains any invalid line, q8s does not render the
Middleware into the Traefik file. Traefik then disables every router that
references it, so requests get a 404 instead of reaching the backend without
authentication. q8s records a Warning event on the Middleware with reason
`BasicAuthUsersUnavailable` (the message contains no hashes) and logs one
line.

Creating, updating or deleting the Secret re-renders the `basicAuth`
Middlewares in that namespace that reference it, so rotating users takes
effect without changing the Middleware. Deleting the Secret makes them fail
closed. A Middleware can be created while its Secret is missing or invalid:
the object is stored, but it stays unrendered and records the Warning event
until a valid Secret appears. Because the middleware file contains password
hashes, it is written with mode `0600`; all other Traefik files keep `0644`.
Traefik must therefore read the directory as the user q8s runs as: root for a
rootful q8s, and for a rootless q8s a Traefik container that runs as root
inside its user namespace (the default for the official image). A Traefik
running as another user cannot read the file, so the middleware is missing and
its routers fail closed.

## TLSOption

```yaml
apiVersion: traefik.io/v1alpha1
kind: TLSOption
metadata:
  name: http1
  namespace: default
spec:
  alpnProtocols:
    - http/1.1
  minVersion: VersionTLS12
  maxVersion: VersionTLS13
  cipherSuites:
    - TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
  curvePreferences:
    - CURVEP256
  sniStrict: true
  preferServerCipherSuites: true
```

Supported fields:

- `minVersion` and `maxVersion` must be one of `VersionTLS10`, `VersionTLS11`,
  `VersionTLS12` or `VersionTLS13`.
- `cipherSuites` and `curvePreferences` entries must match `^[A-Z0-9_]+$`.
- `alpnProtocols` entries must be 1 to 255 bytes of printable ASCII without
  spaces, backtick, quote or backslash. Examples are `h2`, `http/1.1` and
  `acme-tls/1`.
- `sniStrict` and `preferServerCipherSuites` are booleans. The latter is
  deprecated upstream but accepted and rendered.

The file layout for the example is:

```yaml
tls:
  options:
    default-http1:
      alpnProtocols:
      - http/1.1
      cipherSuites:
      - TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
      curvePreferences:
      - CURVEP256
      maxVersion: VersionTLS13
      minVersion: VersionTLS12
      preferServerCipherSuites: true
      sniStrict: true
```

### `clientAuth`

`clientAuth` configures TLS client authentication (mTLS). Traefik's Kubernetes
provider takes the CA certificates from Secrets; the file provider takes their
PEM content instead, and q8s renders that translation.

```yaml
apiVersion: traefik.io/v1alpha1
kind: TLSOption
metadata:
  name: mtls
  namespace: default
spec:
  minVersion: VersionTLS12
  clientAuth:
    secretNames:
      - client-ca
    clientAuthType: RequireAndVerifyClientCert
```

- `secretNames` names Secrets in the same namespace as the TLSOption. For
  each one q8s reads the `tls.ca` key, and `ca.crt` when `tls.ca` is absent.
  The value must be one or more PEM `CERTIFICATE` blocks; a bundle with
  several certificates is accepted. Only those CA keys are read. `tls.key`,
  `tls.crt` and every other key of the Secret never reach a Traefik file.
- `clientAuthType` is one of `NoClientCert`, `RequestClientCert`,
  `RequireAnyClientCert`, `VerifyClientCertIfGiven` or
  `RequireAndVerifyClientCert`. An empty value means Traefik's default,
  `NoClientCert`. `VerifyClientCertIfGiven` and
  `RequireAndVerifyClientCert` require at least one `secretNames` entry;
  an object that sets one of them without a Secret is rejected with HTTP 422.
  `secretNames` entries must be valid DNS-1123 subdomain names.

Each CA bundle becomes one `caFiles` entry, written inline as PEM content:

```yaml
tls:
  options:
    default-mtls:
      clientAuth:
        caFiles:
        - |
          -----BEGIN CERTIFICATE-----
          ...
          -----END CERTIFICATE-----
        clientAuthType: RequireAndVerifyClientCert
      minVersion: VersionTLS12
```

The PEM is inline, not a host file path: Traefik runs in a container and q8s
cannot know where the file provider directory is mounted there.

Rendering is fail closed. If a referenced Secret is missing, has neither
`tls.ca` nor `ca.crt`, or does not hold valid PEM certificates, the file still
contains the `clientAuth` block with the configured `clientAuthType` and only
the CA bundles that were valid. When none is left for a verifying type
(`VerifyClientCertIfGiven`, `RequireAndVerifyClientCert`), q8s writes a
deny-all CA instead: a self-signed CA whose private key was discarded, so no
certificate chains to it. An empty `caFiles` would not be safe: Go's TLS stack
then verifies client certificates against the system roots of the Traefik
image, and any publicly issued client certificate would pass. Traefik
therefore rejects clients rather than accepting them. q8s records a Warning event on the TLSOption that
names the Secret and key, and logs one line. This is also what happens when a
Secret is deleted while a TLSOption still references it.

Creating, updating or deleting a Secret rewrites the TLSOption files in that
namespace whose `clientAuth.secretNames` contains it, so rotating a CA takes
effect without changing the TLSOption. Startup reconciliation rewrites a
missing TLSOption file as well.

Traefik selects a TLS option by SNI, so every router that serves one host must
use the same TLSOption: an Ingress annotation
`traefik.ingress.kubernetes.io/router.tls.options` and an IngressRouteTCP
`tls.options` reference have to agree for the same host name.

q8s reads only the CA keys of a Secret in the TLSOption's namespace for client
verification. It still does not read `spec.tls[].secretName` on an Ingress for
server certificates; see [Ingress](ingress.md#tls-termination).

## Ingress middleware references

Traefik's Kubernetes provider names middlewares `<namespace>-<name>@kubernetescrd`.
The Middleware object key stays in that form even though q8s writes the file
as `middleware_<namespace>_<name>.yaml`.
q8s serves `Middleware` objects through Traefik's file provider, so an
Ingress annotation reference ending in `@kubernetescrd` is rewritten to
`@file`:

```yaml
metadata:
  annotations:
    traefik.ingress.kubernetes.io/router.middlewares: default-admin-allow@kubernetescrd
```

renders as:

```yaml
      middlewares: ["default-admin-allow@file"]
```

References without a provider, or with another provider such as an existing
`@file` reference, are passed through unchanged. This means an Ingress
manifest written for real Kubernetes + Traefik works unchanged, and the
referenced `Middleware` can be created by the same manifest set. See
[Ingress](ingress.md) for the rest of the router annotations.

## IngressRouteTCP

```yaml
apiVersion: traefik.io/v1alpha1
kind: IngressRouteTCP
metadata:
  name: smtp
  namespace: default
spec:
  entryPoints:
    - smtp
  routes:
    - match: HostSNI(`*`)
      services:
        - name: stalwart
          port: 25
          proxyProtocol:
            version: 2
  tls:
    passthrough: true
```

Supported subset:

- `entryPoints` is required and must contain valid Traefik entrypoint names
  (`^[A-Za-z0-9][A-Za-z0-9._-]*$`).
- `routes` must contain at least one route. `match` is either exactly
  ``HostSNI(`*`)`` or a literal host list such as
  ``HostSNI(`app.example.com`)`` or
  ``HostSNI(`app.example.com`, `mail.example.com`)``. Hosts are separated by
  a comma and optional spaces. Operators such as `&&` and `||`,
  `HostSNIRegexp`, `ClientIP`, other quoting and an empty host list are
  rejected with HTTP 422. The match is written verbatim to the generated
  Traefik rule.
- A route with host matchers requires `tls` to be set, because Traefik cannot
  read the SNI from a plain TCP stream. The catch-all matcher does not need
  TLS.
- Each route must have exactly one `services` entry. `name` is a Service in
  the same namespace. `port` is the Service port number or its name.
  `proxyProtocol.version` is optional and must be 1 or 2.
- `tls` may contain `passthrough`, `certResolver`, `domains` and `options`.
  `certResolver` names a certificate resolver configured in Traefik's static
  configuration and follows the same name rules as an entrypoint. `domains`
  selects the names a certificate covers: each entry has a `main` domain and
  optional `sans`. Domain names must be valid DNS names, and a leading `*.`
  wildcard is accepted for DNS-01 resolvers. `options` is a `{name,
  namespace}` reference to a TLSOption; the namespace defaults to the route's
  own namespace. A reference to a TLSOption that does not exist is accepted,
  as Traefik accepts it. `secretName` and `store` are not supported and are
  rejected.

A TLS-terminating router looks like this:

```yaml
apiVersion: traefik.io/v1alpha1
kind: IngressRouteTCP
metadata:
  name: app
  namespace: demo
spec:
  entryPoints:
    - websecure
  routes:
    - match: HostSNI(`app.example.com`)
      services:
        - name: app
          port: 8443
          proxyProtocol:
            version: 2
  tls:
    certResolver: le
    domains:
      - main: app.example.com
        sans:
          - www.example.com
```

A TLS-terminating router hands the backend a plain TCP stream, even though
the client connection is encrypted. The `proxyProtocol` setting on a service
works the same way for catch-all, passthrough and terminating routers.

A TLS-terminating router can select a TLSOption:

```yaml
apiVersion: traefik.io/v1alpha1
kind: IngressRouteTCP
metadata:
  name: app
  namespace: demo
spec:
  entryPoints:
    - websecure
  routes:
    - match: HostSNI(`app.example.com`)
      services:
        - name: app
          port: 8443
  tls:
    certResolver: le
    options:
      name: http1
      namespace: demo
```

The router renders `options: demo-http1` next to `certResolver`, using the same
`<namespace>-<name>` key as the TLSOption file. `namespace` defaults to the
route's namespace when omitted. q8s does not check that the referenced
TLSOption exists; Traefik reports an unknown option itself.

Two `IngressRouteTCP` objects that share an entrypoint conflict when either
object has a catch-all route, or when they share a `HostSNI` host (compared
case-insensitively). The API returns HTTP 409 Conflict and names the
entrypoint, the other object and the host or `catch-all`. Different hosts on
the same entrypoint do not conflict.

The file layout for the catch-all example is:

```yaml
tcp:
  routers:
    default_smtp_0:
      entryPoints:
      - smtp
      rule: HostSNI(`*`)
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
        - address: mail-0.default:25
        serversTransport: default_smtp_0
```

`proxyProtocol` on the IngressRouteTCP service is rendered as a TCP
`serversTransport` of the same name, which the load balancer references.
Traefik v3 deprecates `proxyProtocol` directly on the load balancer.

Backends are resolved exactly like Ingress backends: the Service selector
selects the pods, the Service port resolves to its `targetPort`, and every
non-terminal matching pod contributes one server. A pod that is not
`hostNetwork` is dialed at `<pod>.<namespace>:<containerPort>`. A
`hostNetwork` pod is dialed on its `hostPort`, or, without one, at the host
address and its container port (see docs/ingress.md, "Port resolution"). The list is regenerated when pods or Services change.

A Service of type `ExternalName` is a single server at
`<externalName>:<port>`, where the port is the route's port number or the
matching named port in the Service's `spec.ports` (an IPv6 literal is
bracketed). This forwards raw TLS by SNI to a server outside q8s, which keeps
terminating TLS with its own certificates. A named port the Service does not
declare renders no server. Only admins can create ExternalName Services
(docs/ingress.md, "Off-host backends (ExternalName)"). An HTTP Ingress to the same
ExternalName Service on port 80 can sit next to the passthrough route, for
example for the backend's own ACME HTTP-01 challenge:

```yaml
apiVersion: v1
kind: Service
metadata: {name: lan-backend, namespace: edge}
spec:
  type: ExternalName
  externalName: 192.0.2.10
  ports: [{name: https, port: 443}, {name: http, port: 80}]
---
apiVersion: traefik.io/v1alpha1
kind: IngressRouteTCP
metadata: {name: lan-backend, namespace: edge}
spec:
  entryPoints: [websecure]
  routes:
    - match: HostSNI(`app.example.com`)
      services: [{name: lan-backend, port: 443}]
  tls: {passthrough: true}
```

renders `- address: 192.0.2.10:443`.

## Entrypoints must exist in Traefik's static config

Traefik entrypoints are static configuration; q8s writes routers that
reference them but does not create listeners. An `IngressRouteTCP` entrypoint
such as `smtp` only works if Traefik's static configuration defines it:

```yaml
entryPoints:
  web:
    address: ":80"
  websecure:
    address: ":443"
  smtp:
    address: ":25"
  submission:
    address: ":587"
  imaps:
    address: ":993"
```

For a rootless, socket-activated Traefik, q8s can pass the listening sockets
to the Traefik pod instead of publishing every port on the host. Annotate the
Traefik pod (or Deployment template) with `q8s.io/socket-activation`:

```yaml
metadata:
  annotations:
    q8s.io/socket-activation: "web=80,websecure=443,smtp=25,submission=587,imaps=993"
```

systemd then owns the sockets and passes them to Traefik, so Traefik needs no
`hostPort` for those entrypoints. The entrypoints must still be named the
same way in Traefik's static configuration.

A listen address may end in `/udp` to create a datagram socket. Without a
suffix the socket is TCP, so the example above is unchanged. For a UDP
entrypoint such as an ICE listener:

```yaml
metadata:
  annotations:
    q8s.io/socket-activation: "ice=10000/udp"
```

UDP and TCP on the same port are separate claims: `turn=3478/udp` and
`turntcp=3478` can be in one annotation, and a UDP socket does not collide
with a TCP `hostPort` or `nodePort` on the same port.

A socket port is exclusive on the host. q8s refuses (`409 Conflict`) a Pod,
Deployment or Service whose socket port, `hostPort` or `nodePort` overlaps
another object's socket port. Two claims overlap when they use the same port
and protocol and either one listens on all addresses or both use the same
address. The annotation is not limited to Traefik: any single-container pod or
Deployment template with at most one replica can use it.

## Terraform

`kubernetes_manifest` can create all three kinds. The read-only CRD API
serves their upstream schemas, and apply works through the normal create and
patch paths.

```hcl
terraform {
  required_providers {
    kubernetes = { source = "hashicorp/kubernetes" }
  }
}

provider "kubernetes" {
  config_path = "/tmp/q8s-tf/kubeconfig"
}

resource "kubernetes_manifest" "admin_allow" {
  manifest = {
    apiVersion = "traefik.io/v1alpha1"
    kind       = "Middleware"
    metadata = {
      name      = "admin-allow"
      namespace = "default"
    }
    spec = {
      ipAllowList = {
        sourceRange = ["203.0.113.7/32"]
      }
    }
  }
}

resource "kubernetes_manifest" "smtp" {
  manifest = {
    apiVersion = "traefik.io/v1alpha1"
    kind       = "IngressRouteTCP"
    metadata = {
      name      = "smtp"
      namespace = "default"
    }
    spec = {
      entryPoints = ["smtp"]
      routes = [{
        match = "HostSNI(`*`)"
        services = [{
          name          = "stalwart"
          port          = 25
          proxyProtocol = { version = 2 }
        }]
      }]
    }
  }
}
```
