# q8s Architecture

## How it works

```
kubectl  ─── HTTPS/mTLS ──▶  q8s serve  ──▶  Quadlet files (.container / .network / .volume / .timer)
                                              └──▶  systemd daemon-reload  ──▶  Podman
```

When you `kubectl apply` a Pod, q8s writes a Podman Quadlet `.container` file (a `.pod` file plus one `.container` per member for a multi-container pod) and tells systemd to reload. systemd then starts the container via Podman. Every resource maps directly to a native Linux primitive:

| Kubernetes resource | Linux primitive |
|---|---|
| Namespace | Podman network (`q8s-{ns}.network`) |
| Pod | Quadlet `.container` unit, plus a `.pod` unit when the pod has more than one container |
| Deployment | N indexed pods (`{name}-0` … `{name}-N`), each a `.container` unit or, when multi-container, a `.pod` unit with its containers, with `Restart=on-failure` |
| PersistentVolumeClaim | Quadlet `.volume` unit (named Podman volume) or host bind mount |
| ConfigMap | Directory of files bind-mounted into containers |
| Secret | Directory of files (mode 0600) bind-mounted into containers |
| Job | Quadlet `.container` unit with `Restart=no` |
| CronJob | Quadlet `.container` unit + systemd `.timer` unit |
| Service | nftables `inet q8s` DNAT rules plus synthetic aardvark-dns records |
| Node | Synthetic — real machine stats (hostname, CPU, RAM, disk, kernel) |

## Package layout

```
cmd/
  q8s/            Single binary: serve / install / uninstall / status

internal/
  server/
    server.go     HTTP server, TLS setup, route registration
    handler.go    All resource handlers (Pod, Service, PVC, ConfigMap, Secret, Deployment, Job, CronJob)
    discovery.go  API discovery, /version, /api/v1/nodes, storage.k8s.io/v1/storageclasses, apiextensions.k8s.io
    crds.go       CustomResourceDefinition API: embedded read-only Traefik CRDs and user CRDs
    custom_resources.go  User API group discovery, custom resource handlers, table output
    traefik.go    traefik.io/v1alpha1 Middleware, TLSOption and IngressRouteTCP handlers, rendering
    traefik_validate.go  Validation for the Traefik CRD subset
    gc.go         Owner-reference garbage collection and owner resolvers
    propagation.go  DELETE propagationPolicy parsing and orphan handling
    apply.go      Server-side apply translation to create/merge-patch
    openapi_v2.json  Generated Swagger 2.0 schema for client-side validation
    openapi_v3.json  Generated OpenAPI v3 per-group-version documents
    crds.json     Generated Traefik CRD list
    metrics.go    metrics.k8s.io (kubectl top), coordination.k8s.io (lease)
    auth.go       mTLS client certificate middleware and request identity
    authorizer.go Per-request RBAC authorization
    rbac.go       Role, RoleBinding, ClusterRole and ClusterRoleBinding handlers
    rbac_defaults.go  Built-in ClusterRoles
    authz.go      SelfSubjectAccessReview, SelfSubjectRulesReview, SubjectAccessReview and SelfSubjectReview
    impersonation.go  Impersonate-User and Impersonate-Group handling
    revocation.go Revoked certificate cache
    requestinfo.go    Request path to RBAC attributes
    workload.go   ServiceAccount credential socket
    hooks.go      Unit hook socket and host-side pre/post actions
    svcproxy.go   Rootless Service proxy: host listeners and helper lifecycle
    table.go      Table response rendering for kubectl get
    selector.go   Label selector filtering
    exec.go       kubectl exec WebSocket handler
    validate.go   Request validation

  traefik/
    types.go      Traefik v1alpha1 Middleware, TLSOption and IngressRouteTCP subset types
    deepcopy.go   Hand-written DeepCopy/DeepCopyObject for runtime.Object

  store/
    store.go      In-memory resource store with synchronous JSON persistence and snapshots

  crstore/
    crstore.go    User CRDs and custom resources, one JSON file per object, watch history

  fsutil/
    fsutil.go     Atomic file writes (temporary file, fsync, rename)

hack/
  gen-openapi/    Generator for internal/server/openapi_v2.json, openapi_v3.json and crds.json

  quadlet/
    generator.go  Quadlet file generators (Container, JobContainer, CronContainer, CronTimer, Volume, Network)
    hooks.go      ExecStartPre/Post/Stop hook lines and lifecycle validation
    validate.go   Input sanitization for generated unit files

  systemd/
    manager.go    D-Bus Manager: start/stop/enable/disable/reload units
    watch.go      D-Bus PropertiesChanged subscription: triggers the sync loop
    activation.go Socket activation (LISTEN_FDS, API and hook streams) and default listeners

  podman/
    podman.go     Thin wrapper around `podman ps --format json`, inspect and network commands

  svcnet/
    plan.go       Service endpoints and targetPort resolution from the store objects
    ruleset.go    Deterministic nftables ruleset rendering
    aardvark.go   Synthetic Service records in an aardvark-dns config file
    applier.go    Rootless/rootful nft and DNS applier behind Runner

  svcproxy/
    framing.go    Length-prefixed JSON headers and SCM_RIGHTS file descriptors
    helper.go     `q8s svc-proxy`: accepts host listeners and dials ClusterIPs

pkg/
  install/
    install.go    One-shot installer: cert generation, systemd unit creation
```

## State persistence

Every main-store mutation is written to `{dataDir}/store.json` before the API
answers. The write is synchronous and atomic: a temporary file in the same
directory, `fsync`, then `rename`. Each save logs one line with the
resourceVersion that reached disk:

```text
store: saved rv 42 (128 KB, 3 ms, snapshot 12 KB)
```

Mutations are serialized with their save: no other change can happen between
a mutation and its write. A failed write (full disk, I/O error) answers 500
`InternalError` and rolls the in-memory state back to the last state that
reached disk. Deletes stop the units and remove their files first, then
delete from the store. If that final save fails, nothing is restored: the
object stays in the store with its units stopped and its files gone, and the
request answers 500 `InternalError` with `<kind> "<name>" was stopped but
could not be removed from the store (<err>); retry the delete`. A retried
DELETE stops nothing new and removes the store entry. The resourceVersion
keeps moving forward, so a version already handed to a client is never
reused.

A successful save also keeps a gzip copy in `{dataDir}/snapshots` as
`store.<rv>.json.gz` when the newest snapshot is at least a minute old (the
log line then says `no snapshot`); the newest 20 are kept, so they reach back
at least 20 minutes. When a save skips its snapshot, one timer is armed for
the rest of the interval and then snapshots the last state that reached disk,
so the end of a burst is not lost. A snapshot failure is logged but
does not fail the save. If `store.json` is missing or does not parse while
snapshots exist, startup loads the newest readable snapshot, renames the
broken file to `store.json.corrupt-<unix time>` and rewrites `store.json`.
Each delete advances the resourceVersion as well, so a version names exactly
one state.

A write that produces the same object as the stored one is not a mutation. The
update paths copy the server-owned fields (resourceVersion, uid,
creationTimestamp, generation, managedFields and, for a main-resource write,
the status of a kind with a status subresource), apply the usual defaulting
and compare the result with the stored object. When they are equal the stored
object is returned unchanged: nothing is written to `store.json`, the
resourceVersion does not advance and no watch event is sent. This is the
Kubernetes behaviour behind `kubectl patch` printing `patched (no change)`, and
it keeps a controller that re-applies the objects it owns from reconciling
itself in a loop. Custom resources and CRDs follow the same rule in
`internal/crstore`, including `/status` writes.

Generated files are written atomically too, through `internal/fsutil`
(temporary file in the same directory, `fsync`, `rename`): Quadlet units,
systemd units, ConfigMap and Secret data files, Secret-derived env files,
Traefik files, the workload kubeconfig and the workload binary copy. A crash
or a full disk therefore never leaves a truncated file. ConfigMap and Secret
volumes are directory mounts, so a running container sees the replaced files.
The stale file cleanup ignores leftover dot-prefixed temporary files.

On startup q8s also re-renders the quadlet file of every stored Pod and Deployment instance. A file whose rendering is unchanged is left alone. A file that changed (typically after a q8s upgrade that renders units differently) is rewritten, and if its service is running it is restarted so the upgrade reaches it; a stopped or finished unit only gets the new file. A file that differs only in the pod's own user `Label=`/`Annotation=` lines is rewritten without a restart: the running container keeps the labels it started with, as in Kubernetes. To apply a change to a running pod without restarting q8s, use `kubectl rollout restart deployment/<name>`.

A Deployment pod template change (PUT, PATCH, server-side apply or the
`restartedAt` annotation of `kubectl rollout restart`) replaces each instance
as a whole, as a rollout does in Kubernetes: every unit of the instance stops
first, the `.pod` service and the init containers included, q8s waits until
they are inactive, and then starts them again from the new files, so every
container runs the new template and the init containers run again before the
app containers. The stored Pod keeps its name but gets a new creation
timestamp and an empty status, which is what makes `kubectl rollout status`
wait for the new containers. An unchanged re-apply touches no unit, and a
pure replica count change only creates or removes instances.

## Disk guard

While any filesystem q8s writes to has less free space than
`min(100 MiB, 5% of its size)`, `POST`, `PUT` and `PATCH` answer 507
`InsufficientStorage` with the low path, its free space and the threshold.
The check covers the store, Quadlet, systemd, ConfigMap and Traefik
directories, is cached for 2 seconds, and walks up to the nearest existing
ancestor of a path that does not exist yet. `DELETE`, pod `exec`, `attach` and
`portforward` are not blocked, so space can still be freed.

The node's `DiskPressure` condition comes from the same check instead of being
hard-coded: `True` with reason `KubeletHasDiskPressure` and the low path in
the message while the guard is active, `False` with reason
`KubeletHasNoDiskPressure` otherwise. The node then carries the
`node.kubernetes.io/disk-pressure:NoSchedule` taint, as a kubelet would set
it. `q8s doctor` reports the same state through the same threshold code; see
[docs/doctor.md](doctor.md#disk).

## Sync loop

A background goroutine reconciles state from Podman/systemd every 30 seconds, plus immediately when systemd reports a unit property change. Those changes arrive as `PropertiesChanged` D-Bus signals from the systemd manager, on a dedicated connection that subscribes with a narrow match rule (unit objects only); no child process is spawned and the journal is never read. Only units whose quadlet source exists in the quadlet directory trigger a pass, and a 200 ms debounce collapses the burst of changes one container transition produces. The 30 s ticker stays as a correctness backstop in case a signal is missed (for example during a bus reconnect).

| systemd `ActiveState` | Pod phase |
|---|---|
| `active` | Running |
| `activating` (with restarts) | Running (shows CrashLoopBackOff) |
| `inactive` + result `success` | Succeeded |
| `inactive` + result `exit-code/signal/…` | Failed |
| `failed` | Failed |
| anything else | Pending |

A unit that systemd marked failed, including `Result=start-limit-hit`, is not
left failed for a Pod or Deployment pod whose `restartPolicy` allows another
start. The sync loop schedules one retry per unit after kubelet's crash-loop
backoff, computed from the container's `restartCount` and last termination
time, then runs `systemctl reset-failed` and starts the unit. While the
backoff waits, the container status is waiting with reason `CrashLoopBackOff`
and the kubelet back-off message. A Podman pod resets and starts the failed
member service, or the `.pod` service when that is the failed unit. Jobs,
CronJob runs, `restartPolicy: Never` pods, init containers and deleted objects
are left alone.

A `restartPolicy: Never` pod whose container exits quickly still reaches
`Succeeded`. Its `--rm` container can already be gone when the next status
sync runs, and systemd then reports inactive with `Result=success`, exactly
like a unit that has not started. q8s compares the unit's
`ExecMainStartTimestamp` with the pod's creation time: a unit that started at
or after the pod was created ran for this pod. The same rule applies to init
containers: a run that started before the pod was created belongs to the pod
it replaced and does not make the pod initialized.

Deployment-owned pods are restored from container labels on startup if the deployment is missing from the store.

## Service data plane

A Service with an IPv4 ClusterIP gets two pieces of state outside the store:

- A synthetic record in the aardvark-dns config of network `q8s-<namespace>`
  (`$XDG_RUNTIME_DIR/containers/networks/aardvark-dns/q8s-<ns>` rootless,
  `/run/containers/networks/aardvark-dns/q8s-<ns>` rootful). The record maps
  the Service names to the ClusterIP. q8s keeps the gateway line and every
  foreign line unchanged, removes old q8s lines, appends the current records
  in sorted order, writes through a temporary file and rename, and sends
  SIGHUP to `aardvark.pid`.
- Rootless namespace networks are rendered with `DNS=169.254.1.1`, podman's
  default pasta `--dns-forward` address. aardvark-dns forwards external queries
  to its network's DNS servers, and pasta sends DNS for that address to the
  host's resolver. This matters when the host's `/etc/resolv.conf` names a
  local resolver (`127.0.0.1`, `127.0.0.53`, dnsmasq): that address would be
  the rootless network namespace's own loopback, so every external lookup from
  a pod would time out. Rootful networks are unchanged because aardvark-dns
  runs in the host network namespace there. At startup q8s also updates an
  existing network whose `network_dns_servers` lacks the address, because
  `podman network create --ignore` never changes an existing network.
- The nftables table `inet q8s`, which q8s owns completely. `prerouting`
  (nat, priority `dstnat - 1`) maps destination address, protocol and port to
  a chain per Service port. That chain either sends traffic straight to the
  one backend, picks one of several backends with `numgen random mod N`, or
  rejects when no backend is ready. `postrouting` (nat, priority `srcnat - 1`)
  masquerades DNATed traffic destined for a namespace subnet. The table is
  replaced in one `nft -f -` transaction, so a reader never sees half a
  ruleset.

The desired state is rebuilt from the store: Services, the ready pods that
match each selector and have a `status.podIP` on `q8s-<ns>`, and the resolved
`targetPort` per pod. The sync loop records `status.podIP` from the same
Podman observation it already makes (`podman inspect` for the address on
network `q8s-<ns>`; a Podman pod falls back to its infra container). Applying
happens on Service writes, from the sync loop, on q8s start after the namespace
networks exist, and best effort from a pod's `hook post`. One Applier runs at a
time; a 200 ms debounce collapses bursts. The applier keeps the last rendered
text and the last written DNS content, applies only on change, and also
reapplies when `nft list table inet q8s` shows the table disappeared (typically
because the rootless netns was recreated). Rootless uses
`podman unshare --rootless-netns nft -f -` and disables the bridge netfilter
sysctls in that netns once; rootful uses `nft -f -`, leaves the host sysctls
untouched, and sets `hairpin_mode=1` on every port of each q8s namespace
bridge so a pod reaches its own Service through the bridge. No rootless netns
yet means no containers are running, so
the apply is skipped and the first post hook or sync pass retries.

Headless Services (`clusterIP: None`) are not in the data plane and keep their
pod-level `NetworkAlias`. A Service with a ClusterIP has no such alias, so its
name cannot resolve to a single pod behind the virtual address.
Rootless hostNetwork pods need one more piece: the host network namespace
cannot reach the rootless network namespace, so the `AddHost=` entries of a
`ClusterFirstWithHostNet` pod point at `127.53.A.B` instead of the ClusterIP.
For every TCP port of every Service in such a namespace q8s creates a listener
with `net.Listen("tcp4", "127.53.A.B:<port>")` in the host namespace and hands
a duplicate of its descriptor to one helper process over the unix socket
`<runtime dir>/q8s/svc-proxy.sock` (mode 0600, SCM_RIGHTS). The helper lives
in the rootless network namespace. When that namespace already exists, q8s
starts it with `nsenter` into podman's user and mount namespaces and then the
netns, so the helper is the only process left; otherwise (or without
`nsenter`) it runs as `podman unshare --rootless-netns <q8s binary> svc-proxy
--socket <path>`, which creates the netns but keeps a podman parent of about
50 MB alive. The helper accepts a host connection and dials
`<clusterIP>:<port>` there, where the `output` chain translates it to a pod
backend. The manager accepts exactly one connection, checks `SO_PEERCRED` for
its own uid, diffs the desired listener set on Service and hostNetwork pod
changes and from the sync loop, and restarts the helper with a 1 s doubling to
30 s backoff when it exits or the applier finds the nft table gone in an
existing rootless netns. The helper exits when the control connection closes,
so it never outlives q8s. TCP only in this step; UDP Services are not proxied.
A port below the host's `net.ipv4.ip_unprivileged_port_start` cannot be bound
and is reported as a `HostProxyBindFailed` Warning event on the Service.

## Garbage collection

Every sync-loop pass also runs a garbage collection pass, in its own
goroutine so a slow unit stop cannot delay pod status updates. The pass reads
the store once, builds an index of every stored UID and owner reference, and
finds dependents whose owners are gone. It then deletes at most one object at
a time through the same kind-specific delete the API handlers use, so units
are stopped and Quadlet, ConfigMap, Secret and Traefik files are removed
exactly as with `kubectl delete`. A pass already in flight makes a new one a
no-op.

A dependent is collected when every owner reference matches a UID that no
longer exists. A namespaced owner must have been in the dependent's namespace;
a cluster-scoped owner (Namespace, ClusterRole, ClusterRoleBinding, or a
cluster-scoped custom resource) matches by name and UID. An owner reference
with no UID is never treated as gone. If only
some owners are gone, those owner references are removed and the dependent is
kept, as in Kubernetes. An owner kind the store does not know is kept unless a
registered `OwnerResolver` reports the kind as known and missing; this is the
extension point the custom resource store uses.

A newly created dependent gets a grace period: an owner must have been absent
on two consecutive passes, or the dependent must be older than 10 seconds,
before it is deleted. This protects a dependent created just before its owner
is written.

Deployment and Job replica pods are skipped. Their owner references carry the
real Deployment or Job UID, but their workload delete path owns their
lifecycle; collecting one here would fight scale-down, rollout and delete.
CronJob run objects are derived rather than stored, so the pass never sees
them.

`DELETE` accepts `propagationPolicy` in the query string or in a
`DeleteOptions` body. `Orphan` removes the deleted owner's references from its
dependents before deleting it, so they survive; a Deployment is then removed
without stopping its replica pods. `Foreground` is accepted and treated as
`Background`, which relies on the next garbage collection pass.

## Node endpoint

`/api/v1/nodes` returns a single synthetic node built from real system data:

- Hostname: `os.Hostname()`
- Internal IP: first non-loopback IPv4 from `net.Interfaces()`
- Kernel: `unix.Uname()`
- OS image: `PRETTY_NAME` from `/etc/os-release`
- Podman version: `podman --version`
- CPU: `runtime.NumCPU()`
- Memory: `unix.Sysinfo().Totalram`
- Disk: `unix.Statfs("/")`
- Machine ID: `/etc/machine-id`
- Boot ID: `/proc/sys/kernel/random/boot_id`
- Boot time (age): `unix.Sysinfo().Uptime`
- Pod network: `spec.podCIDR` and `spec.podCIDRs`, derived from the
  `q8s-{ns}` namespace network subnets (a covering `default_subnet_pools`
  base from `containers.conf`, else the smallest covering IPv4 CIDR), cached
  for at most 60 seconds and invalidated when a namespace network is created
  or deleted. See [Nodes](resources.md#nodes).

The node also has a watch endpoint. Its object gets a resourceVersion derived
from a hash of the object content mapped to a monotonic counter, so unchanged
reads keep the same version. A watch with `resourceVersion=0` or
`sendInitialEvents=true` emits `ADDED` first, and `sendInitialEvents` finishes
with the `k8s.io/initial-events-end` bookmark. While a watch is open the node
is rebuilt at a short interval (and whenever the store changes), and a content
change is sent as `MODIFIED`. Bookmarks are sent periodically when
`allowWatchBookmarks=true`, `timeoutSeconds` is honored, `fieldSelector`
filters on `metadata.name` and `spec.unschedulable`, and Table watches serve
`kubectl get nodes -w`.
No polling runs when no node watch is open.

## Version endpoint

`/version` derives the Kubernetes API version from the `k8s.io/apimachinery` module version embedded in the binary via `runtime/debug.ReadBuildInfo()`. Go version, compiler, and platform come from `runtime.*`. The version is suffixed with `+q8s`.

## Metrics

`/apis/metrics.k8s.io/v1beta1/nodes` provides real CPU and memory usage:
- CPU: samples `/proc/stat` twice (100ms apart), computes nanocores
- Memory: `MemTotal - MemAvailable` from `/proc/meminfo`

`/apis/metrics.k8s.io/v1beta1/pods` runs `podman stats --no-stream` per container.
The list forms return `NodeMetricsList`/`PodMetricsList`; a GET of one node or
pod returns the corresponding `NodeMetrics`/`PodMetrics` object, and an
unknown name is a Kubernetes Status 404, matching metrics-server.

## Security

All API traffic uses mutual TLS (mTLS). No certificate = 401. Certificates are
ECDSA P-256. The administrator certificate from `q8s install` and user
certificates from `q8s kubeconfig --user` default to 1 year; a pod's
ServiceAccount certificate is valid for 1 hour.

The client certificate is the identity: CommonName is the user, Organization
entries are groups, and `system:authenticated` is added. Members of
`system:masters` or `q8s-user` are administrators and bypass authorization.
Every other request is authorized against Roles, RoleBindings, ClusterRoles
and ClusterRoleBindings, with the review endpoints and impersonation described
in [RBAC and user identities](rbac.md). Revoked certificates are refused with
401 before authorization runs. The workload credential socket is local and
unix domain only, and the API itself stays mTLS-only.

## User namespaces (rootful)

Rootful q8s runs every pod in its own user namespace, the podman equivalent of
Kubernetes `pod.spec.hostUsers: false` (KEP-127). Standalone containers, Jobs
and CronJobs get `UserNS=auto:size=65536` in their `[Container]` section; a
multi-container pod gets it once in its `[Pod]` section, because podman rejects
a user namespace on a container that joins a pod and members inherit the pod's
namespace.

`UserNS=auto` makes podman allocate a fresh, unprivileged host uid range for the
pod from the `containers` entry in `/etc/subuid` and `/etc/subgid`. Root inside
the container is therefore not host root, and two containers using the same uid
no longer share a host identity. `size=65536` asks for 65536 ids per pod. The
size is explicit because podman's auto sizing otherwise takes the highest uid
and gid in the image's `/etc/passwd` and `/etc/group` with a minimum of 1024, so
a small image such as `python:alpine` gets only 1024 ids and a job that chowns a
shared volume file to uid 2000 fails with `EINVAL`.

On startup rootful `q8s serve` ensures the range exists
(`containers:2147483647:2147483648`) by appending it when missing. The choice is
deliberately high so it cannot collide with ordinary login users, and existing
lines are never rewritten. The pool holds 2^31 ids, so 65536 per pod costs
nothing in practice.

Override the size with the `q8s.io/userns-size` annotation on the pod (for
Deployments, Jobs and CronJobs, on the pod template metadata):

```yaml
metadata:
  annotations:
    q8s.io/userns-size: "200000"
```

The value must be a decimal integer between 1024 and 16777216. The default is
65536, and the API rejects an invalid value instead of silently using the
default.

Every `Volume=` line of a unit in a user namespace gets the `idmap` mount option
(named volumes, hostpath binds, ConfigMap and Secret binds, with or without
`:ro`). Without it the shifted uids would see the host owners of existing data
as unmapped; with it, files owned by host uid 0 or 2000 appear as 0 or 2000
inside the container. Data keeps its host owners and no chown is needed.

The memory-backed emptyDir at `/dev/shm` is not a `Volume=` line and stays as
rendered (`ShmSize=` when a size limit is set).

Two exceptions stay in the host user namespace:

- `hostNetwork: true` pods. A user namespace with the host network namespace
  gains no isolation and cannot bind host ports below 1024.
- `hostUsers: true` pods, the Kubernetes opt-out. `hostUsers: false` is the
  same as leaving it unset: the pod gets a user namespace. This is the way to
  opt out completely; the `q8s.io/userns-size` annotation only changes the
  size.

Rootless mode is unchanged: rootless podman containers already run inside the
user's subordinate uid range.

## Directory layout

```
~/.local/share/q8s/                  # dataDir (rootless; rootful: /etc/q8s/)
  config.json                        # persistent install config (name, port, serverURL, SANs, serviceCIDR, devices)
  store.json                         # persisted resource state
  store.json.corrupt-<time>          # kept after a recovery from a snapshot
  snapshots/store.<rv>.json.gz       # newest 20 snapshots
  crs/                               # user CRDs and custom resources
    rv                               # custom resource store resourceVersion
    crds/<name>.json                 # one file per CRD
    objects/<group>/<plural>/<namespace>/<name>.json
    objects/<group>/<plural>/_cluster/<name>.json  # cluster-scoped CRs
  certs/                             # TLS certificates
  revoked.json                       # revoked users and serials, after a revocation
  workload-bin/q8s                   # exec credential plugin copy
  traefik/                           # generated Traefik dynamic configuration

~/.config/containers/systemd/        # Podman quadlet directory
  q8s-default.network
  default_nginx.container

~/.config/systemd/user/              # systemd user unit directory
  q8s.socket
  q8s-api.service
  default_my-cron__cron.timer

$XDG_RUNTIME_DIR/q8s/               # runtime (tmpfs)
  api.sock
  hook.sock                          # unit hook socket, mode 0600
  svc-proxy.sock                     # rootless Service proxy control, mode 0600
  configmaps/{ns}/{name}/{key}
  secrets/{ns}/{name}/{key}          # mode 0600
  workload/ns/{ns}/kubeconfig
  workload/sock/sa.sock              # ServiceAccount credential socket
```

Generated host names join the namespace and object name with `_`, which
cannot occur in a Kubernetes name: `default_nginx.container`, a Job
`my-job` becomes `default_my-job__job.container`, and a CronJob `my-cron`
becomes `default_my-cron__cron.timer`. PVCs created before this release keep
their old `<namespace>-<claim>` volume name.

Rootful uses `/etc/q8s` for the data directory and `/run/q8s` for the runtime
directory. `q8s-api.service` sets `RuntimeDirectoryPreserve=yes`, so a q8s
restart or upgrade keeps `/run/q8s` in place. Running pods keep their bind
mounts on the ConfigMap and Secret directories under it; without the setting
systemd would delete the tree on stop and the next start would create new
directories, leaving those pods with empty volumes.

## Unit hooks

Every `[Service]` section q8s writes for a container carries
`ExecStartPre=<q8s> hook pre` and `ExecStartPost=<q8s> hook post`. A container
with `lifecycle.preStop` also carries `ExecStop=-<q8s> hook prestop`, and one
with `lifecycle.postStart` carries `ExecStartPost=<q8s> hook poststart`. The
helper carries no manifest argument: it connects to the hook socket and the
server identifies the unit from the peer pid's cgroup, refuses a `libpod-`
scope (a process inside a container) and maps the unit name back to a stored
Pod, Job or CronJob. `q8s.socket` activates the hook socket as a third stream
next to the TCP and Unix API streams, so connecting starts q8s when needed; a
hand-started server creates the socket itself. The pre and post actions are
creating named-volume subPath directories and refreshing the Service data
plane; the lifecycle phases run the container's exec, httpGet or sleep hook.
Adding another pre/post action is a server change only, so the rendered unit
bytes stay stable. See [the unit hooks design](design-unit-hooks.md).

## Design boundary: translate, don't operate

q8s is deliberately controller-like but minimal. It *translates* Kubernetes
API objects into local primitives (quadlets, systemd units, Traefik config
files) and reconciles them; it does not take ownership of lifecycles that
another component already owns. Consequences:

- **Public TLS** is Traefik's (`secretName` on Ingress is accepted, not read).
- **Service fan-out** is Traefik's `loadBalancer.servers`, kept in sync from
  selectors — q8s doesn't proxy traffic itself.
- **DNS/ACME/cert renewal, scheduling, multi-node**: out of scope by
  design; if a feature needs q8s to become a participant in a runtime path,
  the default answer is no.
