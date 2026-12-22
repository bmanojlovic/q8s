# Ingress (Traefik integration)

q8s generates [Traefik file-provider](https://doc.traefik.io/traefik/providers/file/) dynamic config files when an Ingress is created, updated, or deleted. Traefik watches the directory and hot-reloads — no restart needed.

## Requirements

1. **Traefik** attached to every namespace podman network (`q8s-{ns}`), so it can resolve and dial pods by their cluster DNS name
2. Nothing published on the host for the common case: Traefik dials `<pod>.<ns>:<containerPort>` directly inside the namespace network. An explicit `hostPort` is still honored as a host-level publish and dialed on its host address.

For `Middleware`, `TLSOption` and `IngressRouteTCP` objects, see
[Traefik Middleware, TLSOption and IngressRouteTCP](traefik.md).

## Traefik static config

Add the file provider to your Traefik static configuration (`/etc/traefik/traefik.yaml` or equivalent):

```yaml
entryPoints:
  web:
    address: ":80"
  websecure:
    address: ":443"

providers:
  file:
    directory: /home/youruser/.local/share/q8s/traefik/
    watch: true
```

That's the only traefik-side configuration needed. `watch: true` means traefik picks up changes immediately when q8s writes/removes files.

For rootful q8s the directory is `/etc/q8s/traefik/`.

## Usage

```sh
# Create a deployment with a container port (no host publish needed)
kubectl create deployment myapp --image=myimage --port=8080

# Create an ingress routing to it
kubectl create ingress myapp --rule="app.example.com/*=myapp:8080"

# With TLS (see "TLS termination" below)
kubectl create ingress myapp --rule="app.example.com/*=myapp:8080,tls"

# Multiple hosts/paths
kubectl create ingress multi \
  --rule="api.example.com/v1*=api-svc:9090" \
  --rule="web.example.com/*=frontend:3000,tls"
```

## Generated config

For `kubectl create ingress myapp --rule="app.example.com/api*=backend:8080,tls"`:

```yaml
http:
  routers:
    default_myapp_0:
      rule: "Host(`app.example.com`) && PathPrefix(`/api`)"
      service: default_myapp_0
      tls: {}
  services:
    default_myapp_0:
      loadBalancer:
        servers:
          - url: "http://localhost:8080"
```

File location: `~/.local/share/q8s/traefik/{namespace}_{name}.yaml`

Path matchers follow `pathType`:

| pathType | path | Traefik matcher |
|---|---|---|
| `Exact` | `/x` (also `/`) | `` Path(`/x`) ``: only that path |
| `Prefix`, `ImplementationSpecific` | `/x` | `` PathPrefix(`/x`) `` |
| `Prefix`, `ImplementationSpecific` | `/` | none: every path on the host |

Deviation: `PathPrefix` matches by string, as in Traefik's own Kubernetes
Ingress provider, so `Prefix` `/foo` also matches `/foobar`; Kubernetes
matches whole path elements only.

## How it works

```
internet → traefik (in each q8s namespace network, :80/:443) → <pod>.<ns>:<containerPort>
```

1. q8s renders every pod with its `<pod>.<ns>` DNS alias on its namespace network. A headless Service also adds `<svc>`, `<svc>.<ns>` and `<svc>.<ns>.svc.cluster.local` as pod aliases; a Service with a ClusterIP resolves those names to the ClusterIP instead, and Traefik uses the `Ingress` backend resolution below. Deployment replicas are ordinary pods (`web-0`, `web-1`, ...), so each one is individually addressable with no host publish and no port allocation.
2. `kubectl create ingress` → q8s writes `{dataDir}/traefik/{ns}_{name}.yaml`
3. Traefik's file provider detects the new file, applies the routing
4. `kubectl delete ingress` → q8s removes the file, traefik drops the route

## Networking

Traefik sits IN each namespace's podman network and dials backends by DNS name on the kernel path (no pasta, no host publish). An explicit `hostPort` (optionally with `hostIP`) is still a host-level publish and is dialed on that host address, so hand-published backends keep working. A `hostNetwork` pod without a `hostPort` is dialed like its Kubernetes endpoint, at the host address and its container port (see "Port resolution").

## TLS termination

TLS is **Traefik's job, not q8s's**. Setting `tls` on an ingress rule makes q8s
emit `tls: {}` in the router. In Traefik v3 a router-level `tls` block
**replaces** the entrypoint's `http.tls` defaults, so `tls: {}` also drops a
`certResolver` configured on the entrypoint and Traefik serves its default
self-signed certificate instead of a Let's Encrypt one. To get ACME
certificates for a specific Ingress, set the
`traefik.ingress.kubernetes.io/router.tls.certresolver` annotation (see
"Traefik annotations" below): q8s then writes
`tls: {certResolver: ...}` for the router instead of an empty block.

### cert-manager annotations

q8s does not run cert-manager (it depends on admission webhooks, which q8s
does not call). An Ingress written for cert-manager still gets a real
certificate: when it has `spec.tls` and a `cert-manager.io/cluster-issuer` or
`cert-manager.io/issuer` annotation, q8s renders the Traefik certResolver of
the **same name** for its routers, and Traefik obtains and renews the
certificate itself (ACME against Let's Encrypt, step-ca or any other ACME
server configured as that resolver in Traefik's static config):

```yaml
metadata:
  annotations:
    cert-manager.io/cluster-issuer: internal   # -> tls: {certResolver: internal}
spec:
  tls:
    - hosts: [app.example.com]
      secretName: app-tls                      # not created on q8s
```

q8s is the target of this translation, never a certificate source: the Secret
named in `secretName` is not created, so a workload that mounts it gets
nothing (that case needs a real cert-manager). This deviation is returned as
an API warning on every write. `cluster-issuer` wins over `issuer`, and the
`traefik.ingress.kubernetes.io/router.tls.certresolver` annotation wins over
both. Without `spec.tls` the annotation has no effect, as with cert-manager.

### Secrets in spec.tls

`spec.tls[].secretName` is **accepted for manifest compatibility and
deliberately not read** (q8s warns about it on write). This is about server certificates only: a
`TLSOption.clientAuth` may read the CA keys (`tls.ca`, or `ca.crt`) of Secrets
for client certificate verification, see
[Traefik Middleware, TLSOption and IngressRouteTCP](traefik.md#tlsooption).
q8s does not participate in public-TLS lifecycles
(certificate renewal, rotation, ACME, cert-manager integration); that would
make q8s part of the trust chain for external traffic, which is exactly the
surface q8s tries not to have. For real certificates configure Traefik
itself: `tls.certificates` in its static/dynamic config, an ACME
`certificatesResolver` (Let's Encrypt), or the per-Ingress annotation above.
Containers that must own their certs (a Caddy sidecar, certbot) can terminate
TLS themselves.

## Traefik annotations

q8s honors the router annotations of Traefik's own KubernetesIngress provider,
with the same keys and the same meaning, so an Ingress manifest written for
real k8s + Traefik works here unchanged. Every router generated from the
Ingress (one per rule/path) gets the same settings.

| annotation | value | router output |
|---|---|---|
| `traefik.ingress.kubernetes.io/router.entrypoints` | comma-separated names | `entryPoints:` list |
| `traefik.ingress.kubernetes.io/router.middlewares` | comma-separated refs | `middlewares:` list, in the given order; a `@kubernetescrd` suffix becomes `@file` |
| `traefik.ingress.kubernetes.io/router.tls.options` | one TLSOption ref | `tls:` block with `options:`; a `@kubernetescrd` suffix becomes `@file` |
| `traefik.ingress.kubernetes.io/router.tls` | `"true"` / `"false"` | `"true"` adds a `tls` block even without `spec.tls` |
| `traefik.ingress.kubernetes.io/router.tls.certresolver` | resolver name | `tls:` block with `certResolver:` (implies tls) |
| `traefik.ingress.kubernetes.io/router.priority` | integer | `priority:` |

List items are split on commas, trimmed of surrounding spaces, and empty items
are dropped. `router.tls: "false"` without a certresolver and without
`spec.tls` means no `tls` block. Other
`traefik.ingress.kubernetes.io/*` annotations are ignored.

Example:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: myapp
  annotations:
    traefik.ingress.kubernetes.io/router.entrypoints: websecure
    traefik.ingress.kubernetes.io/router.middlewares: www-redirect@file,hsts@file
    traefik.ingress.kubernetes.io/router.tls.certresolver: le
    traefik.ingress.kubernetes.io/router.tls.options: default-http1@kubernetescrd
    traefik.ingress.kubernetes.io/router.priority: "10"
spec:
  rules:
    - host: app.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: myapp
                port:
                  number: 8080
```

q8s renders:

```yaml
http:
  routers:
    default_myapp_0:
      rule: "Host(`app.example.com`)"
      service: default_myapp_0
      entryPoints: ["websecure"]
      middlewares: ["www-redirect@file", "hsts@file"]
      priority: 10
      tls:
        certResolver: "le"
        options: "default-http1@file"
```

q8s can define the referenced middleware itself when it is a `Middleware`
object, or reference any middleware that already exists in Traefik's dynamic
configuration directory (the same directory q8s writes its Ingress files into:
`~/.local/share/q8s/traefik/`, or `/etc/q8s/traefik/` for rootful q8s).

Traefik's Kubernetes provider names a Middleware reference
`<namespace>-<name>@kubernetescrd`. This object key is deliberately unchanged
even though the Middleware file is now `middleware_<namespace>_<name>.yaml`. Because q8s serves `Middleware` objects
through Traefik's file provider, q8s rewrites that provider suffix to `@file`:

```yaml
metadata:
  annotations:
    traefik.ingress.kubernetes.io/router.middlewares: default-www-redirect@kubernetescrd,default-hsts@kubernetescrd
```

renders as:

```yaml
      middlewares: ["default-www-redirect@file", "default-hsts@file"]
```

The `router.tls.options` annotation follows the same rule: Traefik's
Kubernetes provider names a TLSOption `<namespace>-<name>@kubernetescrd`, and
q8s rewrites the suffix to `@file` because it serves TLSOption objects
through the file provider. The value must be one reference, not a list.

The referenced objects can then be ordinary `Middleware` or `TLSOption`
resources in the same manifest set (see
[Traefik Middleware, TLSOption and IngressRouteTCP](traefik.md)):

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: www-redirect
  namespace: default
spec:
  redirectRegex:
    regex: "^https://example\\.com/(.*)"
    replacement: "https://www.example.com/${1}"
    permanent: true
---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: hsts
  namespace: default
spec:
  headers:
    stsSeconds: 31536000
    stsIncludeSubdomains: true
```

A reference without a provider, and a reference with any other provider such
as `@file`, is passed through unchanged.

Annotation values are validated when the Ingress is created or updated: an
entrypoint or certresolver name must match `[A-Za-z0-9][A-Za-z0-9._-]*`, a
middleware reference must be `name` or `name@provider` (provider
`[a-z0-9][a-z0-9-]*`), `router.tls` must parse as a boolean, and
`router.priority` must be a non-negative integer. An invalid value is rejected
with HTTP 400 rather than written into the config file Traefik loads.

## Off-host backends (ExternalName)

A Service with `spec.type: ExternalName` points an Ingress path at a host
outside the q8s podman networks. q8s writes exactly one server URL,
`<scheme>://<externalName>:<port>`, and Traefik performs the DNS lookup and
dials the host itself. No controller and no DNS records are involved.

Creating an ExternalName Service, or changing a Service to that type, is
administrator-only. Traefik is attached to every namespace network, so an
external name could otherwise resolve to another namespace's internal
address. Reading, listing and deleting these Services stay governed by RBAC,
and an ordinary user may still change an ExternalName Service to another
type.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: backend
  annotations:
    traefik.ingress.kubernetes.io/service.serversscheme: https
    traefik.ingress.kubernetes.io/service.serverstransport: backend-ca@file
spec:
  type: ExternalName
  externalName: backend.example.com
  ports:
    - name: https
      port: 8443
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: app
spec:
  rules:
    - host: app.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: backend
                port:
                  name: https
```

renders:

```yaml
http:
  services:
    default_app_0:
      loadBalancer:
        servers:
          - url: "https://backend.example.com:8443"
        serversTransport: "backend-ca@file"
```

The port is the Ingress backend port number. When the Ingress names the port,
the matching `spec.ports[].port` of the Service is used. If the name does not
resolve, the path is skipped and a log line is written; an ExternalName
backend is never replaced by the `localhost` fallback. IPv6 literals are
bracketed (`http://[2001:db8::10]:8443`), and an IPv4 literal is accepted as
`externalName` just as Kubernetes accepts it (`externalName: 192.0.2.10`).

All three annotations are read from the backend Service and apply to
selector-based Services too:

| annotation | value | effect |
|---|---|---|
| `traefik.ingress.kubernetes.io/service.serversscheme` | `http`, `https` or `h2c` (default `http`) | scheme of every generated backend URL |
| `traefik.ingress.kubernetes.io/service.serverstransport` | `<name>@<provider>` | `serversTransport:` in the generated service |
| `traefik.ingress.kubernetes.io/service.passhostheader` | `true` or `false` | `passHostHeader:` in the generated load balancer |

`passhostheader: false` is what an ExternalName backend in front of a CDN
usually needs: Traefik then sends the upstream's own Host header instead of
the Ingress host. When the annotation is absent the key is omitted from the
generated file, so Traefik's default (send the request Host) applies.

`serverstransport` must name a transport that already exists in Traefik's
dynamic configuration; q8s only references it, it never generates one. An
invalid value of any of the three annotations is rejected with HTTP 422 on
Service create or patch, and an invalid value found in the store is ignored
when rendering.

**In-pod DNS is not provided for ExternalName.** q8s pods resolve names
through podman's aardvark-dns, which has no static-record feature, so a pod
cannot resolve `backend` to `backend.example.com` the way Kubernetes DNS
does. ExternalName is translated for Ingress traffic only; in-pod clients
should use the external name directly.

## Port resolution (selector-based, like Endpoints)

When the referenced Service exists, q8s resolves backends the way real k8s
builds Endpoints: the Service's **selector** picks the pods, and every
matching pod contributes **one Traefik server** for the Service's
`targetPort` (numeric or a container-port name). A pod with an explicit
`hostPort` is dialed on its host address; a `hostNetwork` pod without a
`hostPort` is dialed at `http://<host address>:<containerPort>`; every other
pod is dialed at `http://<pod>.<ns>:<containerPort>`. Traefik load-balances
(round-robin) across them.

```yaml
services:
  default_web_0:
    loadBalancer:
      servers:
        - url: "http://web-0.default:8080"   # Deployment replica, no hostPort
        - url: "http://web-1.default:8080"
        - url: "http://127.0.0.1:20001"      # standalone pod with hostPort 20001
```

Key points:

- Pods behind one Service **do not need the same port** — only matching
  labels and a container port matching `targetPort`.
- A `hostNetwork` pod with no `hostPort` is dialed the way Kubernetes
  Endpoints address it (`status.podIP:targetPort`, and its podIP is the node
  address): at the address the Service network also uses for hostNetwork
  backends, the node InternalIP on a rootful host and the host gateway address
  (`169.254.1.2` by default) on a rootless one, with the container port.
  Traefik on a namespace network reaches it there without NAT on a rootful
  host, so the backend sees Traefik's pod IP as the source; on a rootless host
  it sees the node address. With socket activation, X-Forwarded-For carries
  the real client address in both cases. Every other pod resolves by DNS.
- The config is regenerated whenever matching pods are created or deleted
  (including via Deployment scale), so the server list tracks reality the
  way Endpoints do.
- **Deployments scale out of the box**: each replica is an ordinary pod with
  its own `<pod>.<ns>` DNS name, so scale up/down just extends or shrinks the
  server list. Nothing is published on the host and no replica ports are
  allocated.
- If the Service doesn't exist (or no matching pod yields an address), q8s
  falls back to a single `localhost:{ingress port}` backend. An ExternalName
  Service never uses that fallback: it either renders its external URL or the
  path is skipped (see "Off-host backends (ExternalName)").
