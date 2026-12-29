# Supported Resources

Pods and Deployments accept one or more app containers and any number of `initContainers`; multiple containers run as one Podman pod. Jobs and CronJobs accept any number of `initContainers` (including native sidecars) and exactly one app container. Pods also accept ephemeral containers through the `ephemeralcontainers` subresource; the other kinds reject them.

## Image pulls

q8s pulls the images a workload needs before it writes or starts or restarts the units, with no total time limit. It reads the `Image=` and `Pull=` lines of the rendered `.container` files: `always` and `newer` always pull, `missing` (also when `Pull=` is absent) pulls only when the image is not present locally, and `never` never pulls and leaves the pod waiting with `ErrImageNeverPull` when the image is missing. Refs ending in `.image` or `.build` are ignored. The unit files are written only once every image the units need is present. If q8s restarts during a pull, the workload is left as it was: a Deployment rollout keeps its old instance running with its old files, and a new pod has no unit file yet. The startup reconcile pulls again before it writes the files, the same way.

A failed pull is retried with the kubelet backoff: 10 seconds, doubling, capped at 5 minutes. q8s records the events `Pulling`, `Pulled`, `Failed` (with `Error: ErrImagePull`), `BackOff` (with `Error: ImagePullBackOff`) and `ErrImageNeverPull`. On a new Pod or Deployment instance whose containers are not running yet, the waiting containers show `ErrImagePull`, `ImagePullBackOff` or `ErrImageNeverPull` until the image is present, then return to `ContainerCreating`. A Deployment rollout whose old instance is still running leaves that pod Running and records the events only. Jobs and CronJobs get the events only.

A Deployment pulls the new image before it writes the new unit files and before it stops the old instance, so the old instance keeps serving while the new image downloads.

Deviation: starts systemd makes on its own, such as boot, `Restart=always` after a crash, or a CronJob timer firing later, still pull inside the unit as before and are subject to its start timeout. Deploying a CronJob pre-pulls its image so the first timer run finds it locally; the deviation only matters if the image was removed in the meantime.

## Termination grace period

Every app container unit renders the pod's `terminationGracePeriodSeconds` as
`PodmanArgs=--stop-timeout=<grace>` in `[Container]` and
`TimeoutStopSec=<grace+15>` in `[Service]`. This covers single-container Pods,
Pod and Deployment instances, Job and CronJob containers, and native sidecars.
Plain init containers and ephemeral containers get no stop timeout lines. The
Podman pod's `.pod` unit carries `[Service] TimeoutStopSec=<grace+15>`. The
default grace of 30 renders `--stop-timeout=30` and `TimeoutStopSec=45`;
a grace of 0 renders `--stop-timeout=0` and `TimeoutStopSec=15`. A grace value
other than the default is part of the template hash, so changing it rolls a
Deployment, while the default keeps the pre-upgrade hash and adding the new
lines to an existing unit does not restart it.

`kubectl delete pod --grace-period=<N>` stops each app container of the pod
with `podman stop -t <N>` in parallel before the existing unit stop. Without
the option the unit's own stop timeout is used. A query parameter wins over
the DeleteOptions body.

Deviations from Kubernetes:

- `--grace-period` does not apply to a container with a preStop hook: the hook
  runs in the unit's stop, before SIGTERM, so that container stops through
  its unit with the pod's own grace period.
- After upgrading q8s, a running container keeps podman's previous 10 second
  stop timeout until its next restart. The new systemd `TimeoutStopSec` takes
  effect immediately after the daemon reload.
- A preStop hook runs before SIGTERM and does not consume the grace period, so
  the total stop can reach the preStop duration plus the grace period, still
  bounded by `TimeoutStopSec` at grace + 15 seconds.

## Init containers and native sidecars

A Pod or Deployment pod template may set `spec.initContainers`. They run one at a time, in spec order, before any app container starts. A pod with any init container renders as a Podman pod even when it has a single app container: every init container gets its own `.container` unit, a plain init container is a systemd `Type=oneshot` service with `RemainAfterExit=yes`, and every later init container and every app container has `Requires=`/`After=` on the last plain init service before it. If a plain init container fails, the app containers do not start; `restartPolicy: Never` makes the pod Failed, while `Always` and `OnFailure` retry the init container, and once a retry succeeds the init unit starts the units after it (`ExecStartPost=`), because systemd does not queue the start jobs that failed with it again. The `.pod` gets `--exit-policy=continue` (through `PodmanArgs`, so podman older than 5.5 accepts it), since while an init container runs it is the only container in the pod and the default policy would stop the pod when it exits.

An init container with `restartPolicy: Always` is a native sidecar. It starts in spec order like an init container, but it keeps running for the pod's lifetime and is restarted when it exits, so the next init container or the app containers start as soon as it has started. Later units order after it with `Wants=`/`After=`, not `Requires=`: systemd restarts the dependents of a `Requires=` unit together with it, while in Kubernetes a sidecar restart leaves the app containers running. Kubernetes accepts only `Always` as a container-level restartPolicy; any other value is rejected with 422. Probes are allowed on a native sidecar and rejected on a plain init container.

`status.initContainerStatuses` lists every init container in spec order. `kubectl get pods` shows `Init:N/M` while init containers run, and `Init:Error` or `Init:CrashLoopBackOff` when one fails; the READY count covers app containers only. Restarting an app container does not rerun init containers, but a rollout, a recreated pod or a host reboot does. A recreated Deployment replica restarts its units instead of issuing a plain start, because the deleted pod's plain init unit is a `Type=oneshot` service with `RemainAfterExit=yes` that may still be active, and starting an already active oneshot unit is a no-op. When systemd has already unloaded that unit, or still reports the run of the pod it replaced, a running app container proves the init container completed: `initContainerStatuses` reports it as `Terminated` with reason `Completed` and the pod becomes `Running`, `Initialized` and Ready, as in Kubernetes.

A Job or CronJob with `spec.initContainers` (or `spec.jobTemplate.spec.template.spec.initContainers`) also renders as a Podman pod. The pod has its own generated name, `<ns>_<job>__jobpod` or `<ns>_<cronjob>__cronpod`, so it can never collide with a Pod or Deployment instance. The init containers use the same `<ns>_<job>__jobpod_<container>` units and the same ordering as a Pod. The app container keeps exactly the unit file, service and container name it had without init containers, so the CronJob timer, the run history in the journal and the log selection do not change. Starting that app unit brings up the pod and its init containers.

Every run, including every CronJob trigger, runs the init containers again. The run ends when the app container exits: its exit code is the run's result. The app unit then stops the pod, which stops the native sidecars; a sidecar never keeps a run alive and its exit code does not count. A native sidecar unit of a Job or CronJob pod therefore carries `SuccessExitStatus=137 143`, so a SIGKILL after the stop timeout does not mark the sidecar failed. A sidecar of a plain Pod or a Deployment keeps the default: there a kill, an OOM kill for example, still counts as a failure. A plain init container that fails is retried under `restartPolicy: OnFailure` or `Always`. Under `restartPolicy: Never` the app container never starts, no journal invocation exists for the app unit, and the Job becomes Failed with `status.failed: 1` and a Failed condition; the init unit also stops the pod so a later CronJob trigger starts init from scratch. The derived Job or CronJob run pod carries `initContainerStatuses`, and `kubectl logs <job pod> -c <init or sidecar>` selects that container's unit and run in the journal.

A Pod, Deployment, Job or CronJob owns every Podman container, systemd unit,
EnvironmentFile and emptyDir volume name it generates. Creating one, or
updating one so that it adds a name, is refused with 409 Conflict when another
workload in any namespace already generates that name. See
[RBAC and user identities](rbac.md) for the cross-namespace rule.

## Container capabilities

A container's `securityContext.capabilities.add` and
`securityContext.capabilities.drop` are rendered in its `.container` unit as
`AddCapability=` and `DropCapability=` lines. This applies to app containers,
init containers, native sidecars, single-container Pods, Podman pod members,
Deployment pod templates and Job and CronJob pod templates. A container
without capabilities renders no capability lines, so its unit and template
hash stay unchanged.

```yaml
securityContext:
  capabilities:
    drop: [ALL]
    add: [NET_BIND_SERVICE]
```

renders

```ini
DropCapability=ALL
AddCapability=NET_BIND_SERVICE
```

Drop lines come first, then add lines. Podman applies `--cap-drop` before
`--cap-add` in that order, so the example leaves the container with only
`NET_BIND_SERVICE`. Dropping `ALL` without an add leaves no capabilities.

Each name must be `ALL` or a known Linux capability in the Kubernetes
spelling: upper case, with or without the `CAP_` prefix (`NET_ADMIN` and
`CAP_NET_ADMIN` are both accepted, `net_admin` is not). `ALL` may be dropped
or added. An unknown name, a lower-case name, or a value containing whitespace,
`=`, a newline or another control character is rejected with 422. The same
validation runs when the unit is rendered, so an object that bypassed the API
cannot put an unsafe value into a quadlet line.

Adding a capability outside the Kubernetes Pod Security Standards baseline set
is refused by the `baseline` level. The baseline set is exactly `AUDIT_WRITE`,
`CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `MKNOD`,
`NET_BIND_SERVICE`, `SETFCAP`, `SETGID`, `SETPCAP`, `SETUID` and `SYS_CHROOT`.
`add: [ALL]` violates it too. Dropping a capability is never a violation. An
administrator, or a namespace labelled
`pod-security.kubernetes.io/enforce: privileged`, may add any capability; see
[Pod Security Admission](pod-security.md).

### allowPrivilegeEscalation

`securityContext.allowPrivilegeEscalation: false` renders
`NoNewPrivileges=true`, so the kernel's no_new_privs flag is set and setuid
binaries or file capabilities cannot raise the process's privileges. Unset or
`true` renders nothing, which is podman's default and the Kubernetes behaviour.
As in Kubernetes, `false` together with `privileged: true` or with
`capabilities.add` `SYS_ADMIN` is rejected.

A container whose ports are bound by systemd (`q8s.io/socket-activation`)
needs no capability for them, so an ingress proxy can run with
`drop: [ALL]` and `allowPrivilegeEscalation: false`.

### seLinuxOptions

`spec.securityContext.seLinuxOptions` and container
`securityContext.seLinuxOptions` set the SELinux context of the container
process. A container-level `user`, `role`, `type` or `level` overrides the
pod-level field of the same name and keeps the other pod-level fields. `type`
renders as `SecurityLabelType=` and `level` as `SecurityLabelLevel=`; `user`
and `role` render as `PodmanArgs=--security-opt label=user:<user>` and
`PodmanArgs=--security-opt label=role:<role>`. These apply to app containers,
init containers, native sidecars, single-container Pods, Podman pod members,
Deployment pod templates and Job and CronJob pod templates. A container
without `seLinuxOptions` renders no SELinux lines, so its unit and template
hash stay unchanged.

`user`, `role` and `type` may contain only letters, digits, `_` and `.`;
`level` may also contain `:`, `,` and `-` (for example `s0`, `s0:c1,c2` or
`s0-s0:c0.c1023`). Each value is limited to 256 characters, and whitespace,
newlines, `=`, quotes, `%`, `$`, `\` and other characters are rejected with
422. Pod Security Admission checks the same field: the `baseline` level allows
only `container_t`, `container_init_t`, `container_kvm_t`,
`container_engine_t` and the empty type, and forbids `user` and `role`, so a
log reader with `type: container_logreader_t` needs a privileged namespace or
an exempt caller. On a host without SELinux the label is ignored, as the
container runtime does in Kubernetes.

## Pod security context

`runAsUser` and `runAsGroup` are rendered as `User=` and `Group=` on every
container unit (standalone Pod, Pod and Deployment pod members, init
containers, native sidecars and Job and CronJob run units). A container-level
value overrides the pod-level value field by field. Ephemeral containers get
the same effective identity passed to `podman run` as `--user` and
`--group-add`.

Deviation: Quadlet's `Group=` is the group half of Podman's `--user uid:gid`
and requires `User=` on the same unit. Kubernetes allows `runAsGroup` without
`runAsUser`, so q8s rejects a container whose effective `runAsGroup` has no
effective `runAsUser` with 422
(`Unsupported value: runAsGroup requires runAsUser on q8s`).

`spec.securityContext.fsGroup` and every entry of `supplementalGroups` render
as one `GroupAdd=<gid>` line on every container of the pod, sorted and
deduplicated. `supplementalGroupsPolicy: Merge` (the default) is Podman's
behaviour and is accepted; `Strict` is rejected with 422 because Podman cannot
drop the groups defined in the image. Negative uids, gids and group entries are
rejected with 422.

The pod's `fsGroup` also sets the group and mode bits of volume files, like
the kubelet:

- Secret, ConfigMap, projected and downwardAPI volumes are read-only: files
  get group `fsGroup` and `mode |= 0440`, directories get `mode |= 0550` plus
  the setgid bit.
- emptyDir and PVC volumes (including the `hostpath` storage class) are
  writable: files get group `fsGroup` and `mode |= 0660`, directories get
  `mode |= 0770` plus the setgid bit. The owner uid is not changed. A PVC
  mounted with `subPath` is adjusted as a whole volume, as in Kubernetes.
  An fsGroup pod's emptyDir is created with the fsGroup as its volume gid,
  because Podman otherwise chowns an empty volume's root to the container's
  uid and primary gid on every mount until the volume has content. An empty
  emptyDir that was created without that option (by an older q8s, or before
  the pod had an fsGroup) is removed and created again with it. Deviation: a
  PVC volume is created before q8s knows which pod mounts it, so while a new
  PVC is still empty its root is the container's uid and primary gid (files
  are unaffected); once it has content the next start sets the root group to
  `fsGroup`.
- `hostPath` volumes are never modified, matching Kubernetes.
- `fsGroupChangePolicy: Always` (the default) walks the volume on every
  setup; `OnRootMismatch` skips the walk when the volume root already has the
  group and required directory bits. Projected Secret and ConfigMap files have
  their group, mode bits and owner reapplied after every atomic rewrite so a
  refresh keeps them.
- `configMap`, `secret`, `downwardAPI` and `projected` volumes accept
  `defaultUser` and item/projection `user` (`user` overrides `defaultUser`),
  setting the owner uid of the projected files; a uid must be `>= 0`. A plain
  Secret or ConfigMap volume with `defaultUser`, or mounted by a pod with
  `fsGroup`, gets its own per-workload projected directory so ownership stays
  per pod.

Rootful q8s changes the host files directly; a rootful `UserNS=auto` pod uses
idmapped mounts, so host ids match container ids and the same direct walk
applies (named emptyDir and PVC volumes also carry `idmap`). Rootless q8s
runs the ownership and mode walk inside `podman unshare` so the container gid
and uid map to the subordinate ids.

## Kubernetes 1.38 pod fields

Implemented fields:

- `spec.podNetwork`: `Default` or `Isolated`; `Isolated` renders `Network=none`, gets no pod IP or Service endpoints, forbids `hostPort`, httpGet probes and httpGet lifecycle handlers, must be unset with `hostNetwork`, and is immutable on Pods.
- `containers[].hostCgroupNamespace` and `initContainers[].hostCgroupNamespace`: `true` renders `PodmanArgs=--cgroupns=host`, `false` renders `PodmanArgs=--cgroupns=private`, and unset renders nothing. `true` is host access (Pod Security `baseline` forbids it) and cannot be `true` when `spec.hostUsers` is `false`; ephemeral containers reject the field.
- `volumeMounts[].bindMountOptions`: accepts exactly `noexec`, `nodev` and `nosuid` without duplicates, appended to the generated `Volume=` or `Mount=` options; rejected for image volumes.
- `emptyDir.mode`: accepts permission bits from `0` to `01777` and applies them to the named emptyDir volume mountpoint in the pre hook; rejected for the memory-backed emptyDir mounted at `/dev/shm`.
- `httpGet.protocol` on probes and lifecycle handlers: unset or `HTTP1` works as before, `HTTP2` is rejected because the in-container probe cannot guarantee HTTP/2, and any other value is rejected.
- `defaultUser` and item or projection `user` fields on `configMap`, `secret`, `downwardAPI` and `projected` volumes: owner uid of the projected files (`user` overrides `defaultUser`, uid `>= 0`); see [Pod security context](#pod-security-context).
- Node `status.nodeInfo.runningInUserNamespace`: `true` when q8s runs rootless and `false` rootful.

Rejected with 422:

- `securityContext.cgroupOptions` on containers, init containers and ephemeral containers: cgroupOptions is not supported by q8s.
- `securityContext.seccompProfile.type: OCI` and `securityContext.seccompProfile.oci`: OCI seccomp profiles are not supported by q8s. Other seccomp profile values are accepted and ignored as before.
- `spec.evictionResponders`: evictionResponders is not supported by q8s.
- Deployment `spec.scheduling` and Job `spec.scheduling` (and CronJob `spec.jobTemplate.spec.scheduling`): gang scheduling is not supported by q8s on a single node.

## core/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `nodes` | get, list, watch, patch, update | Synthetic single node with real machine stats and the pod network CIDR |
| `namespaces` | get, list, create, patch, delete | Creates a `q8s-{ns}.network` Podman network; delete stops `q8s-{ns}-network.service`, removes the `.network` Quadlet and runs `podman network rm q8s-{ns}`; patch updates labels and annotations |
| `pods` | get, list, create, patch, delete | Writes a `.container` Quadlet, or `.container` units plus a `.pod` unit for a multi-container pod; allocates the fixed pod IP on the namespace network; patch rewrites and restarts for a spec change, while a plain label or annotation change on the pod is metadata-only (see below); also lists derived CronJob runs |
| `services` | get, list, create, patch, delete | Allocates an immutable ClusterIP from the Service CIDR; ClusterIP DNAT and Service DNS; headless Services keep pod aliases; ingress backend resolution; never binds a host port except `type: NodePort` |
| `endpoints` | get, list, watch | Read-only view derived from Services and Pods, short name `ep`; no object is stored; writes answer 405 |
| `persistentvolumeclaims` | get, list, create, update, patch, delete | Named Podman volume; storageClass selects mount mode |
| `persistentvolumes` | get, list, delete | Read-only cluster-scoped view derived from Podman PVC volumes, short name `pv`; no object is stored; create, update, patch, watch and deletecollection answer 405 |
| `configmaps` | get, list, create, update, patch, delete | Files at `{configDir}/{ns}/{name}/`; `data` and `binaryData` values, 1 MiB total; every namespace also serves the virtual read-only `kube-root-ca.crt` |
| `secrets` | get, list, create, patch, delete | Files at `{secretDir}/{ns}/{name}/` (mode 0600); `data` and `stringData` values, 1 MiB total |
| `serviceaccounts` | get, list, create, update, patch, delete | Identity for pod credentials; no token Secrets |
| `events` | get, list, watch | In-memory, last 500, server-generated |

A `kubectl label pod` or `kubectl annotate pod` change (a PATCH of
`metadata.labels` or `metadata.annotations`) rewrites the pod's Quadlet files
and runs `systemctl daemon-reload`, but does not restart the unit. Podman
cannot change labels on a running container, and Kubernetes never restarts a
pod for a metadata change. The API and `store.json` are the source of truth,
so Service selection, Endpoints and Ingress backends see the new labels
immediately; `podman inspect` and `podman ps --filter label=...` keep showing
the labels the container was started with until it restarts for another
reason. A change to a Deployment pod-template label or annotation is a
rollout and still replaces the instance pods, as in Kubernetes. A label change
that alters which Services select the pod also changes the rendered
`NetworkAlias=` lines, which only take effect on the next start, so that
change does restart the unit. The same holds for a `q8s.io/*` annotation that
changes the rendered container, such as `q8s.io/ulimits` or
`q8s.io/userns-size`: it is not user metadata.

### Nodes

The single synthetic node reports the pod network in `spec.podCIDR` and the
one-entry list `spec.podCIDRs` (Kubernetes allows at most one CIDR per IP
family). `status.nodeInfo.runningInUserNamespace` is `true` when q8s runs
rootless and `false` when it runs rootful. The node does not fill
`status.runtimeHandlers`, so no runtime handler feature flags are reported.
The CIDR value is derived from the subnets of the existing `q8s-{ns}`
namespace networks:

- If podman's `containers.conf` sets `default_subnet_pools` (or the older
  single `default_subnet`), the first pool base that covers every namespace
  subnet is reported. Reporting the pool
  rather than today's smallest covering CIDR keeps the value stable while
  namespaces and their subnets come and go. The file is read from the usual
  system, user and `CONTAINERS_CONF` paths, with the highest-precedence file
  winning.
- Otherwise the smallest IPv4 CIDR covering every namespace subnet is
  reported. For example, `10.89.0.0/24` and `10.89.3.0/24` produce
  `10.89.0.0/22`.
- Both fields are absent until the first namespace network exists.

The result is cached and refreshed when a namespace network is created or
deleted, and at most every 60 seconds otherwise, so a node GET does not run
`podman network inspect` for every namespace.

Node watches follow the same protocol as the other built-in kinds. A watch
with `resourceVersion=0` or `sendInitialEvents=true` starts with an `ADDED`
event for the node, and `sendInitialEvents` ends with the `BOOKMARK` carrying
the `k8s.io/initial-events-end` annotation. While a watch is open the node is
rebuilt at a short interval, so a change to its conditions, addresses,
capacity or allocatable resources, pod CIDRs or labels arrives as `MODIFIED`.
With no watcher there is no polling. `allowWatchBookmarks=true` adds periodic
`BOOKMARK` events, `timeoutSeconds` closes the stream, and `fieldSelector`
matches `metadata.name` and `spec.unschedulable`. A watch on
`/api/v1/nodes/<name>?watch=true` is the same stream restricted to that node,
and `kubectl get nodes -w` uses Table watch events.

The node's `resourceVersion` advances only when the object content changes.
Repeated reads of an unchanged node return the same version, so a client can
resume a watch from the version returned by its list call. The condition
`lastHeartbeatTime` is the host boot time rather than the request time, so a
read does not change the object by itself.

Node metadata is writable as in Kubernetes:
`kubectl label node <name> example.com/x=1`,
`kubectl label node <name> example.com/x-` and
`kubectl annotate node <name> example.com/note=demo` all work, as does an
operator's PATCH of `metadata.labels` or `metadata.annotations`, using a merge
patch, a strategic merge patch or a JSON patch. A PUT that carries the whole
node is accepted as well, and a PUT whose `metadata.resourceVersion` is stale
is refused with 409 Conflict.

Only `metadata.labels` and `metadata.annotations` can change. The built-in
labels `kubernetes.io/hostname`, `kubernetes.io/os`, `kubernetes.io/arch` and
`node.kubernetes.io/instance-type` are fixed: changing or removing one is
refused with 422 Invalid and a message such as `label "kubernetes.io/os" is
managed by q8s`. An invalid label or annotation key is refused with 422, as
is any change under `spec` or `status`, including `spec.unschedulable` and
taints. User labels and annotations are stored in `store.json`, so they
survive a restart, and the built-in labels always win over a stored value
with the same key.

Every configured host device also appears in `status.capacity` and
`status.allocatable` with quantity `1` (see
[Extended resources and host devices](#extended-resources-and-host-devices)).

### Services

A Service gets a ClusterIP from the IPv4 range configured by `serviceCIDR`
(default `172.30.0.0/16`, see [configuration](configuration.md#service-cidr)).
Allocation uses only the Services already in the store: the lowest free
address wins, the network address and the first host address of the range are
never used, and deleting a Service releases its address. No separate
allocation file exists, so a restart keeps every address exactly as stored.

- `spec.clusterIP` unset or `""` on create gets the next free address, in both
  `spec.clusterIP` and `spec.clusterIPs`.
- A requested address inside the range is honoured when it is free. A taken
  address is rejected with 422 `spec.clusterIPs: Invalid value: ["x"]: failed
  to allocate IP x: provided IP is already allocated`. An address outside the
  range is rejected with 422 `spec.clusterIPs: Invalid value: ["x"]: provided
  IP is not in the valid range. The range of valid IPs is <cidr>`.
- `spec.clusterIP: None` stays headless. q8s records the request in the
  `q8s.io/cluster-ip-requested-none` annotation so the startup migration never
  turns that Service into a ClusterIP Service.
- `type: ExternalName` has no ClusterIP; Kubernetes and q8s clear the field.
- The ClusterIP is immutable. A PUT or patch that changes it answers 422
  `spec.clusterIP: Invalid value: "...": field is immutable`. An update that
  omits `clusterIP` keeps the stored address, as Kubernetes does. Headless
  stays headless.

Existing Services created by q8s before v0.17 were stored with
`clusterIP: None` because no allocator existed. On the first v0.17 start, a
stored Service that is not ExternalName and has no
`q8s.io/cluster-ip-requested-none` annotation gets an address and the
`q8s.io/cluster-ip-migrated` annotation. A Service whose user asked for
`clusterIP: None` is left alone. The migration runs once per Service: an
address is no longer `None`, and the second start changes nothing.

A Service with an IPv4 `spec.clusterIP` is addressed as a virtual IP on the
namespace network. q8s writes one synthetic record per Service into the
aardvark-dns config of network `q8s-<namespace>` and DNATs the ClusterIP to the
Service's ready pods with nftables:

- The DNS record maps `svc`, `svc.ns`, `svc.ns.svc` and
  `svc.ns.svc.cluster.local` to the ClusterIP. The record id is
  `q8ssvc` plus 58 hexadecimal characters derived from the Service UID, so it
  changes only when the Service is recreated. Existing non-q8s lines and the
  gateway line of the file are kept byte for byte.
- Backends are the pods in the Service's namespace whose labels match
  `spec.selector`, that are Ready and have a `status.podIP` on the namespace
  network. That is the fixed address q8s allocated when the pod was created,
  so a backend address does not change when its container restarts.
  `targetPort` may be numeric or a named container port; a pod where
  a named port does not resolve is skipped for that Service port. TCP and UDP
  are supported, SCTP is ignored.
- A ready `hostNetwork` pod selected by a Service is a backend at the node
  address and its `targetPort`. Rootful the address is the node `InternalIP`;
  rootless it is `hostGatewayIP`, the address podman maps to the host (see
  [configuration](configuration.md#host-gateway-address)). Named target ports
  resolve from the pod's container ports like any other pod.
- nftables table `inet q8s` is replaced as a whole from `prerouting` (nat,
  priority `dstnat - 1`) and `output` (nat, priority `dstnat - 1`) to the
  per-Service-port chain, then in `postrouting` (nat, priority `srcnat - 1`)
  masquerades traffic whose destination is a namespace subnet, so replies and
  hairpin traffic return through the correct network namespace. The `output`
  chain DNATs locally generated traffic, including traffic from host processes
  and from hostNetwork pods rootful.
- One backend is a direct `dnat ip to <podIP>:<targetPort>`. Several backends
  are chosen with `numgen random mod N`. A Service with no ready backend is
  rejected, as with kube-proxy.

A **headless** Service (`clusterIP: None`) has no DNAT. Its name remains a
podman `NetworkAlias` on the matching pods, so DNS resolves it to the pod
addresses. A Service with a ClusterIP drops that alias: its name must resolve
to the ClusterIP, never directly to a pod.

The ruleset and DNS files are re-rendered on Service create, update and delete,
when a pod becomes ready or changes address, on q8s start after the namespace
networks exist, from the sync loop, and best effort from the `hook post` of
every pod unit. Creating or deleting a Service with a ClusterIP also
re-renders the hostNetwork `ClusterFirstWithHostNet` pods of its namespace, so
their `AddHost=` entries follow the Service names; only a unit whose content
changed outside its `AddHost=` lines is restarted, while an `AddHost=`-only
change updates the running pod's `/etc/hosts` in place. Applies are debounced
(200 ms) and serialized.
Rootless hosts apply with `podman unshare --rootless-netns nft -f -` after turning off
`net.bridge.bridge-nf-call-iptables` and `bridge-nf-call-ip6tables` in that
network namespace; rootful hosts use `nft -f -` and leave the host sysctls
alone. A rootful apply also sets `hairpin_mode=1` on every port of the
namespace network's bridge, so a pod reaches its own Service through the
bridge when bridge netfilter is enabled. A bridge or port that does not exist
yet is skipped; the next apply retries. The nft table is not reapplied when
its rendered text is unchanged and the table still exists, so the periodic
pass is cheap. A rootless network
namespace that does not exist yet (no container running) is skipped silently.

On a rootless host q8s also listens in the host network namespace for every TCP
Service port of a namespace that has a hostNetwork `ClusterFirstWithHostNet`
pod. The address is the loopback address derived from the ClusterIP
(`127.53.A.B`, see [Pod IP addresses](#pod-ip-addresses)), so the `AddHost=`
entries of those pods point at a socket q8s owns. One helper process,
`q8s svc-proxy`, runs with `podman unshare --rootless-netns`; q8s starts it when
the first listener is needed and hands it the listening sockets over a unix
socket in its runtime directory with SCM_RIGHTS. The helper accepts a
connection in the host namespace, dials `<clusterIP>:<port>` inside the
rootless network namespace where the `output` chain of table `inet q8s`
translates it, and copies both directions with proper half-close. Listeners are
added and removed as Services and hostNetwork pods change. The helper is
restarted with a 1 s doubling to 30 s backoff when it exits or the rootless
network namespace is recreated.

Rootless hostNetwork pods reach Services through those listeners for **TCP
only**; a UDP Service has no proxy in this step. Ports below the host's
`net.ipv4.ip_unprivileged_port_start` cannot be bound by the q8s user, the same
limit rootless Kubernetes has. q8s logs the failed bind once per Service port
and records a Warning event on the Service with reason `HostProxyBindFailed`;
`q8s doctor` warns before it happens. The fix is to raise the sysctl, for
example `sysctl net.ipv4.ip_unprivileged_port_start=<port>` plus a
`/etc/sysctl.d/` file so it survives a reboot.

Service data plane limitations:

- Only IPv4 ClusterIPs. IPv6 ClusterIPs, `externalIPs` and `loadBalancerIP` are
  not implemented.
- A Service only reaches pods in its own namespace. Cross-namespace Service
  access is not implemented because namespace networks are isolated.
- `sessionAffinity: ClientIP` is ignored; backends are chosen randomly.
- `type: ExternalName` is not part of the data plane. It stays Traefik-only.
- The aardvark file exists only while the namespace network has a running
  container. When it is absent, applying DNS records is skipped and a later
  pod hook or sync pass retries.
- A hostNetwork pod reaches a Service through the `AddHost=` entries described
  in [Pod IP addresses](#pod-ip-addresses). Rootful the entries point at the
  ClusterIP and the `output` chain translates it. Rootless they point at
  `127.53.A.B` and the `q8s svc-proxy` helper carries the connection into the
  rootless network namespace. UDP Services are not proxied in this step.

### Endpoints and EndpointSlices views

`endpoints` in core v1 and `endpointslices` in `discovery.k8s.io/v1` are
derived read-only views. They are computed from the current Services and Pods
on every request; q8s stores no Endpoints or EndpointSlice object and runs no
endpoint controller or cache. The address and target-port decisions come from
the same code as the Service DNAT plan, so the views and the data plane cannot
disagree.

One Endpoints object and one EndpointSlice are derived for every Service whose
`spec.selector` is non-empty and whose `type` is not `ExternalName`. A headless
Service (`clusterIP: None`) with a selector gets them too, as in Kubernetes. A
Service without a selector gets no derived object at all, so a GET for it
answers 404. Hand-written Endpoints for selector-less Services are not
supported: every write (POST, PUT, PATCH, DELETE and deletecollection) answers
405 MethodNotAllowed with a Status message saying the resource is a read-only
view derived from Services in q8s.

The content follows the Service data plane:

- A matching pod is included when it has the address the data plane uses: its
  pod IP on the namespace network. A `hostNetwork` pod uses the node
  `InternalIP` rootful and `hostGatewayIP` rootless. The rootless address is a
  q8s deviation: Kubernetes reports the pod address, which is the node address
  for a hostNetwork pod, while a rootless namespace network reaches the host
  only through `hostGatewayIP`.
- Readiness is the data plane rule: a Running pod with `Ready=True`. A pod
  with `metadata.deletionTimestamp` set stays visible but is never ready; in
  Endpoints it is in `notReadyAddresses`, and in an EndpointSlice its
  conditions are `ready: false`, `serving: false`, `terminating: true`.
- A named `targetPort` is resolved per pod from its container ports. A pod
  where it does not resolve is left out for that Service port.
- Endpoints groups addresses by their identical resolved port set, as
  Kubernetes does, and shows ready addresses in `addresses` and the rest in
  `notReadyAddresses`. Each address carries `targetRef` to the Pod and the
  pod's node name. `hostname` is set only when the pod sets `spec.hostname`
  and a `spec.subdomain` equal to the Service name.
- One EndpointSlice is derived per Service with `addressType: IPv4`, the
  labels `kubernetes.io/service-name` and
  `endpointslice.kubernetes.io/managed-by=endpointslice-controller.k8s.io`,
  and an owner reference to the Service. Its name is the Service name plus a
  hyphen and five lowercase alphanumeric characters derived from the Service
  UID, so it is stable for the Service's lifetime. Its `metadata.uid` is a
  UUID v5 of the Service UID and the kind, and its creation timestamp is the
  Service's.
- An EndpointSlice has one port list for the whole slice. When pods resolve a
  named target port to different numbers, the slice uses the port list of its
  first endpoint. Endpoints in the same situation keeps the exact per-pod port
  sets in separate subsets.

Neither view has a resourceVersion of its own. Every object returned by get or
list, and the list metadata, carries the current store resourceVersion. A
watch therefore cannot detect changes by comparing resourceVersion: it
compares object content while ignoring `metadata.resourceVersion`, and each
emitted event carries the current store resourceVersion. A change to an
unrelated object wakes the watch loop but emits nothing. `resourceVersion=0`
replay, `sendInitialEvents` with its BOOKMARK, Table responses and watches over
WebSocket work as they do for the other built-in kinds. `labelSelector` and the
`metadata.name` and `metadata.namespace` field selectors are supported; for
example `kubectl get endpointslices -l kubernetes.io/service-name=web`.

Authorization uses the ordinary resources: `endpoints` in group `""` and
`endpointslices` in group `discovery.k8s.io`. The built-in `view`, `edit` and
`admin` ClusterRoles grant them like upstream Kubernetes; because writes are
always refused, a write allowed by `edit` still answers 405.

A ServiceAccount is only an identity: q8s stores no token Secret for it and
runs no token controller. See
[ServiceAccounts in pods](rbac.md#serviceaccounts-in-pods).

A Secret or ConfigMap change reaches the next CronJob run: q8s re-renders the
CronJob's EnvironmentFile and `.container` unit when a Secret or ConfigMap it
reads through `env[].valueFrom` or `envFrom[]` changes, without starting a run
or changing a suspended timer. Pods, Deployments and running Jobs keep their
environment until they are recreated, as in Kubernetes.

A `restartPolicy: Never` pod whose container exits quickly reaches
`Succeeded`. q8s compares the unit's `ExecMainStartTimestamp` with the pod's
creation time, so a unit that ran for this pod is not mistaken for one that
has not started yet.

## apps/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `deployments` | get, list, create, patch, delete, scale | Indexed `.container` units, plus a `.pod` unit per instance for a multi-container pod; scale, rollout restart, set env |
| `daemonsets` | get, list, create, update, patch, delete | Stored as a Deployment; one pod or none, following the node labels |
| `statefulsets` | get, list | Empty stub |
| `replicasets` | get, list | Empty stub |

A change to the pod template (PUT, PATCH, server-side apply, or the
`restartedAt` annotation of `kubectl rollout restart`) replaces every instance
as a whole: all of its units stop first, the `.pod` service and the init
containers included, and start again from the new files, so every container
runs the new template and the init containers run again before the app
containers. A re-apply that changes nothing restarts nothing, and a replica
count change alone only creates or removes instances. A write that changes
both the template and `spec.replicas` also rolls the instances that stay.

### DaemonSets

q8s runs on a single node, so a DaemonSet is one pod or none. It is stored and
run as a Deployment with an internal marker, and its replica count is a pure
function of the node labels:

```
replicas = nodeSelectorMatches(pod template) ? 1 : 0
```

The template's `spec.nodeSelector` and its required node affinity are matched
against the labels of the synthetic node, so `kubectl label node` and
`kubectl label node --overwrite` decide whether the pod runs. The count is
recomputed whenever the DaemonSet is written (create, update, patch,
server-side apply) and whenever the node labels are written; startup
reconciliation recomputes it too, so a label changed while q8s was down is
honoured. There is no controller, timer or watcher.

The pod is named `<name>-0`, not a random suffix as in Kubernetes. A template
change replaces the pod through the same path a Deployment rollout uses: the
old units stop and the new template starts. Deleting the DaemonSet removes the
pod. `status` is computed on read from the stored replica count and the pod,
and `kubectl get daemonsets` shows DESIRED, CURRENT, READY, UP-TO-DATE,
AVAILABLE and NODE SELECTOR.

DaemonSets follow the same Pod Security rules as Deployments: a pod template
that violates the namespace's `enforce` level is stored with a Warning and no
unit is rendered until it passes; see
[Pod Security Admission](pod-security.md#workloads).
`serviceAccountName` escalation, name generation, quota of generated names,
socket and hostPort conflicts, validation and dry-run deletion behave exactly
as for a Deployment. A DaemonSet and a Deployment cannot share a namespace and
name; the second create answers 409 AlreadyExists. DaemonSets are never listed,
read, scaled, rolled out, patched or deleted through the Deployment API.
Tolerations and taints are not modelled: there is one node and no taint logic.

## batch/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `jobs` | get, list, create, update, patch, delete | `Restart=no`, oneshot; pod template is immutable; also lists derived CronJob runs |
| `cronjobs` | get, list, create, update, patch, delete | `.container` + `.timer` unit; every run appears as a derived Job and Pod |

A Job's pod template is immutable: a PUT that changes `spec.template` is
rejected with 422, matching Kubernetes.

A stored Job gets `spec.selector` matching `job-name=<name>` and the
`job-name` and `batch.kubernetes.io/job-name` template labels when it is
created without them; updates keep them. Its `status.startTime` is set from
the Job's first systemd unit start and never moves afterwards.
`status.completionTime` is set from the app unit's exit time once the Job
succeeded; a failed Job has no completion time. Complete and Failed are
final: once stored, the status no longer follows the units, which systemd
may unload after the run's pod stops. One Pod named `<job name>-run` is
derived from it on read, with its phase taken from the Job's systemd unit
state (and the newest run in the journal when that is available).
`kubectl logs job/<name>` uses the job unit's output. Deleting the Job
removes the derived Pod, and writes to that Pod answer 405.

A CronJob run appears as a Job named `<cronjob>-<start unix minutes>` and a
Pod named `<job name>-run`; older runs in the same minute get a `-2`, `-3`
suffix. Nothing new is stored: both objects are derived from the systemd
journal on every request. `successfulJobsHistoryLimit` (default 3) and
`failedJobsHistoryLimit` (default 1) select how many finished runs are
listed, and running runs are always shown. `kubectl logs job/<name>` reads
the run's output from the journal, which needs Podman's journald log driver
(the default under systemd). Deleting or updating a run is not implemented
and answers 405; delete the CronJob itself instead. Runs that started before
the CronJob was created (an earlier CronJob with the same name) are not
shown. Runs are never part of a
watch response.

## rbac.authorization.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `roles` | get, list, create, update, patch, delete | Namespaced; rules need verbs and resources (`nonResourceURLs` only in a ClusterRole) |
| `rolebindings` | get, list, create, update, patch, delete | Namespaced; `roleRef` is immutable; a RoleBinding may point at a Role or a ClusterRole |
| `clusterroles` | get, list, create, update, patch, delete | `cluster-admin`, `admin`, `edit` and `view` are built-in and read-only |
| `clusterrolebindings` | get, list, create, update, patch, delete | `roleRef` must be a ClusterRole and is immutable |

Writes to these objects are administrator-only. Deleting a namespace deletes
its Roles and RoleBindings. See [RBAC and user identities](rbac.md).

## authorization.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `selfsubjectaccessreviews` | create | `kubectl auth can-i` |
| `selfsubjectrulesreviews` | create | `kubectl auth can-i --list` |
| `subjectaccessreviews` | create | Administrators only |

## authentication.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `selfsubjectreviews` | create | `kubectl auth whoami` |

## networking.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `ingresses` | get, list, create, patch, delete | Traefik dynamic config per ingress; backends resolved from the Service selector (one server per matching pod's hostPort, like Endpoints) |

## discovery.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `endpointslices` | get, list, watch | Read-only view derived from Services and Pods; no object is stored; writes answer 405 |

See [Endpoints and EndpointSlices views](#endpoints-and-endpointslices-views)
for the derivation rules and resourceVersion semantics.

## traefik.io/v1alpha1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `middlewares` | get, list, create, update, patch, delete | HTTP `ipAllowList`, `redirectRegex`, `redirectScheme`, `headers`, `replacePath`, `replacePathRegex`, `stripPrefix`, `stripPrefixRegex`, `addPrefix` and `forwardAuth` subsets; one type per object, rendered as a Traefik file-provider middleware. In-namespace forwardAuth Service addresses resolve to pod backend addresses; other addresses are administrator-only |
| `tlsoptions` | get, list, create, update, patch, delete | `minVersion`, `maxVersion`, `cipherSuites`, `curvePreferences`, `alpnProtocols`, `sniStrict` and `preferServerCipherSuites`, rendered as a Traefik file-provider TLS option |
| `ingressroutetcps` | get, list, create, update, patch, delete | `HostSNI` TCP routers (catch-all or literal host lists) with optional PROXY protocol, TLS passthrough or TLS termination via `certResolver`, `domains` and `options`; objects conflict on the same entrypoint when either is catch-all or they share a host |

See [Traefik Middleware, TLSOption and IngressRouteTCP](traefik.md) for the
supported subsets, generated files and the `@kubernetescrd` to `@file`
reference rewrite.

## metrics.k8s.io/v1beta1

| Resource | Notes |
|---|---|
| `nodes` | Real CPU (from /proc/stat) and memory usage; GET of one node returns a `NodeMetrics` object, unknown names are 404 |
| `pods` | Per-pod stats from podman stats; GET of one pod returns a `PodMetrics` object, unknown pods are 404, lists unchanged |

## coordination.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `leases` | get, list, create, update, patch, delete | In-memory only, lost on a q8s restart; no watch; strategic merge patch is treated as a merge patch; the synthetic node lease stays in `kube-node-lease` |

### Leases

Leases exist only in memory. A q8s restart drops every lease, so a leader
election client simply elects again; nothing is written to `store.json` or any
other file. Renewals arrive every 2 to 10 seconds per operator, so persisting
them would be pure disk churn. `metadata.resourceVersion` is the optimistic
concurrency lock: an update with a stale resourceVersion is refused with 409
Conflict, and an empty resourceVersion is an unconditional update.

Deliberate deviations from the Kubernetes API:

- Leases are not persisted, so every lease is gone after a q8s restart.
  Clients run leader election again and re-create it.
- `watch` is not supported. `GET .../leases?watch=true` answers 405
  MethodNotAllowed with the message `watch is not supported for leases in q8s`.
- `application/strategic-merge-patch+json` is treated as a merge patch, because
  a Lease has no keyed lists that strategic merge would handle differently.
  `application/apply-patch+yaml` is not supported and answers 415
  UnsupportedMediaType.

The synthetic node lease of `kubectl describe node` is unchanged: GET of
`kube-node-lease/<node name>` returns it, `GET` of the `kube-node-lease` lease
list includes it, and it is not stored in the in-memory map. Deleting a
namespace removes that namespace's leases.

## storage.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `storageclasses` | get, list | Fixed set: `standard`, `standard-shared`, `hostpath` |

### Storage classes

| Class | Volume type | SELinux | Use case |
|---|---|---|---|
| `standard` (default) | Podman named volume | `:z` (shared) | Volumes for one or more pods |
| `standard-shared` | Podman named volume | `:z` (shared) | Same as `standard`, kept for existing claims |
| `hostpath` | Bind mount from host | `:Z` (exclusive) | Pre-existing host directories |

PVCs bind immediately at creation (`status.phase: Bound`) — the backing
volume is a quadlet file, so there is no asynchronous provisioner to wait
on. A claim without `storageClassName` is defaulted to `standard`, matching
the `is-default-class` annotation on that class. For `standard`/`standard-shared`
the named Podman volume is created right away (the volume unit is started at
PVC creation); `hostpath` claims bind to the directory named in their
annotation.

Named volumes are namespace-scoped as `{namespace}_{claim}_{uid8}` (also
surfaced in `spec.volumeName`), where `uid8` is the first 8 hexadecimal
characters of the claim UID without dashes. The extra underscore cannot occur
in a Kubernetes namespace or claim name. A new claim created after an old one
with the same name is deleted gets a new UID and therefore a new empty volume;
it never silently reuses the retained volume or its data. A claim created
before this naming keeps its stored `spec.volumeName` forever, whether that is
the legacy `{namespace}-{claim}` form, the previous `{namespace}_{claim}`
form or the UID form. Every renderer takes the name from `spec.volumeName`, so
existing data is not abandoned. New `.volume` files also label the Podman
volume with `q8s.io/claim-namespace`, `q8s.io/claim-name` and
`q8s.io/claim-uid`.

Deleting a PVC that no workload uses stops the generated volume unit and
removes its `.volume` quadlet file, but keeps the Podman volume
`<spec.volumeName>` and the data in it: q8s never deletes PVC data
automatically. A namespace delete stops the namespace's workloads first and
removes every claim the same way. A deleted PVC's retained volume appears as a
`Released` `PersistentVolume`; see below.

A PVC still mounted by a stored Pod or a running Job is protected with the
`kubernetes.io/pvc-protection` finalizer. DELETE then only sets
`metadata.deletionTimestamp`, so `kubectl` shows the claim as Terminating,
and keeps the volume unit and its `.volume` file. The sync loop deletes the
claim as soon as the last Pod or running Job that mounts it is gone. A Pod
created while the claim is Terminating waits with `persistentvolumeclaim
"<claim>" is being deleted`, like a Pod waiting for a missing claim. Removing
the finalizer, for example with `kubectl patch pvc <claim> -p
'{"metadata":{"finalizers":[]}}' --type=merge`, deletes the claim right away,
as in Kubernetes. Remove the leftover volume manually when its data is no
longer needed: `podman volume rm <spec.volumeName>`. `q8s doctor` lists such
a leftover as `data of deleted PVC` and prints that command.

### PersistentVolumes and static binding

`kubectl get pv` lists the cluster-scoped `persistentvolumes` view (short name
`pv`). Every request derives the objects from the Podman volumes labelled
`app.kubernetes.io/managed-by=q8s` and the stored claims; q8s stores no
PersistentVolume objects. Only PVC volumes are listed: a volume named in a
stored claim's `spec.volumeName`, a volume labelled with
`q8s.io/claim-namespace`, or an unlabelled volume whose name follows the PVC
name rules. EmptyDir volumes are never listed.

A volume a stored claim uses has phase `Bound`, a `claimRef` to that claim,
the claim's storage class, access modes and storage request, and reclaim
policy `Retain`. Any other listed volume has phase `Released`, reclaim policy
`Retain`, `ReadWriteOnce` access mode and no capacity; its `claimRef` comes
from the `q8s.io/claim-namespace`, `q8s.io/claim-name` and `q8s.io/claim-uid`
labels when present, or from the volume name when that parses unambiguously,
or is omitted. Deleting a `Released` PV runs `podman volume rm <name>` without
`--force` and removes the volume and its data. Deleting a `Bound` PV answers
409 Conflict and asks you to delete the claim first.

A new claim can bind an existing retained volume on purpose by setting
`spec.volumeName` at create time, for example a claim `data` in namespace
`demo` with `spec.volumeName: demo_data_5f3a9c21`. The volume must exist, be
labelled `app.kubernetes.io/managed-by=q8s`, belong to the claim's namespace
(its name is `demo_<claim>` or `demo_<claim>_<uid8>`, or the legacy
`demo-data` name of that exact claim; a `q8s.io/claim-namespace` label naming
another namespace is refused) and not be used by another stored
claim in any namespace. An invalid value is rejected with 422 and the message
`PersistentVolumeClaim "data" is invalid: spec.volumeName: Invalid value: "<value>": <reason>`.
`spec.volumeName` is immutable after create.

Deviations from Kubernetes:

- PersistentVolumes are a derived view, not stored objects.
- A `Released` volume can be bound again directly with `spec.volumeName`; Kubernetes needs the old `claimRef` cleared first.
- Deleting a `Bound` PV answers 409; Kubernetes marks it Terminating through the pv-protection finalizer.
- There is no watch on PersistentVolumes; it answers 405 MethodNotAllowed.
- A `hostpath` claim has no `spec.volumeName` and no PV: its data is the host directory named in its `q8s.io/host-path` annotation.

The `hostpath` class requires a `q8s.io/host-path` annotation on the PVC specifying the absolute host directory. It also honours an optional `q8s.io/selinux-label` annotation: `private` (the default, `:Z`) relabels the host directory for one container, while `shared` (`:z`) lets several containers mount it without locking each other out. Any other value is rejected.

Mounts with `readOnly: true`, or PVC volume sources with `persistentVolumeClaim.readOnly: true`, get the Podman `ro` mount option (`:ro,Z`, `:ro,z`, or `:ro`).

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-data
  annotations:
    q8s.io/host-path: "/srv/data/myapp"
spec:
  storageClassName: hostpath
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
```

### Pod volumes

A Pod or pod template accepts these volume sources: `persistentVolumeClaim`,
`configMap`, `secret`, `emptyDir`, `hostPath`, `projected` and `downwardAPI`.
Any other source such as `nfs` or `csi` is rejected with 422.

### Projected and downwardAPI volumes

A `projected` volume materializes its `sources` into one directory, in source
order. `configMap`, `secret` and `downwardAPI` sources are supported. When two
sources name the same relative path the later source wins, as in Kubernetes.
`items`, `defaultMode` and per-item `mode` are honoured; `defaultUser` and a
per-item or projection `user` set the owner uid of the written files (see
[Pod security context](#pod-security-context)). A source without
`items` projects every ConfigMap or Secret key at its own name. A missing
source object contributes no file (the mount can stay partly or completely
empty), and `optional` is accepted. When any source is a `secret`, the whole
directory follows the Secret rules: a 0700 Secret base and namespace directory
and the per-workload directory below the Secret tree.

A standalone `downwardAPI` volume, and a `downwardAPI` projection source,
supports these item field paths:

- `metadata.name`, `metadata.namespace` and `metadata.uid`;
- `metadata.labels` and `metadata.annotations`, written as a whole-map file:
one `key="value"` line per entry, keys sorted, the value quoted like Go `%q`;
- `metadata.labels['<KEY>']` and `metadata.annotations['<KEY>']`, written as the
single unquoted value;
- `resourceFieldRef` for `limits.*` and `requests.*`. As in Kubernetes,
`containerName` is required in a volume (it is optional in env).

A Deployment instance gets its own instance pod name and UID, exactly like the
downward API env values. The pod `status` and `spec` fields that env supports
(`status.podIP`, `status.hostIP`, `spec.nodeName`, `spec.serviceAccountName`)
are not allowed in a volume; they are rejected with 422 and the Kubernetes
supported-values message. A CronJob's run pod name and UID are only known when
the run starts, so those volume items are rejected like their env equivalents.

When a ConfigMap or Secret source changes, every projected directory that reads
it is rewritten. When a pod's labels or annotations change, the affected
downwardAPI files are rewritten in the same PATCH request, without re-rendering
or restarting the container. A Deployment pod-template change reaches the
files through the replicas the update re-renders. Files are written with an
atomic rename, so a container never reads a partial file.

A `serviceAccountToken` projection source is accepted but writes **no file**:
q8s deliberately has no bearer token. It is the pod's opt-in to the q8s
workload credentials (the read-only workload mount and `KUBECONFIG` with the
exec credential plugin), so the `kube-api-access` pattern works together with
`automountServiceAccountToken: false`. `audience` and `expirationSeconds` are
accepted and ignored. See
[ServiceAccounts in pods](rbac.md#serviceaccounts-in-pods) for the credential
mechanism. `clusterTrustBundle` and `podCertificate` sources are not supported
and are rejected with 422.

### The kube-root-ca.crt ConfigMap

`kube-root-ca.crt` is a virtual, read-only ConfigMap present in every
namespace. Its `data` contains one key, `ca.crt`, with the q8s CA certificate
in PEM form. It has a deterministic UID and the namespace's creation
timestamp, it is never stored in `store.json`, and it appears in every
ConfigMap GET, LIST and watch. Writing, patching or deleting it answers 422
with `kube-root-ca.crt is managed by q8s`. It can be mounted as a `configMap`
volume or used as a `configMap` source in a `projected` volume; the files are
rewritten on the next q8s start when the CA certificate changes.

A `hostPath` volume violates the `baseline` Pod Security level, like a
privileged container, `hostPID` or `hostNetwork`: a non-administrator who
creates such a Pod gets 403 Forbidden, and a workload template that uses one
is stored but not started. An administrator, or a namespace labelled
`pod-security.kubernetes.io/enforce: privileged`, may use it; see
[Pod Security Admission](pod-security.md). It is
rendered as a plain host bind mount, `Volume=<path>:<mountPath>`, plus `:ro`
when the volume mount is read-only. q8s never adds an SELinux relabel option
(`z` or `Z`) to a `hostPath` volume, because relabelling `/` or a system
directory would break the host. Under SELinux a non-privileged container sees
the host labels as they are; the node debugger works because it is
privileged, which disables SELinux labelling.

`hostPath.path` must be absolute and clean (no `..`, and no trailing slash
except for `/` itself), must pass the same unit-file field validation as every
other generated path, and must not contain `:` or `,` because those separate
the source, destination and options of the `Volume=` line. A `subPath` on a
`hostPath` mount appends the validated relative path to the host path and keeps
the same options (`:ro` when the mount is read-only, and never an SELinux
relabel option). `hostPath.type` accepts an unset or empty value, `Directory`,
`DirectoryOrCreate`, `File`, `FileOrCreate`, `Socket`, `CharDevice` and
`BlockDevice`; any other value is rejected with 422. The type is intent only:
q8s does not check it against the host. `DirectoryOrCreate` renders nothing
special, so podman fails to start the container when the source is missing,
and that is the visible error.

A Pod or Deployment replica that references a missing non-optional
`configMap` or `secret` through `env[].valueFrom`, `envFrom[]`, a volume or a
`projected` volume source is
stored and visible in `kubectl get pods`, but no quadlet or unit is written.
Its STATUS is `CreateContainerConfigError` for an env reference and
`ContainerCreating` for a volume, with the Kubernetes message (`secret
"demo-creds" not found`, `couldn't find key token in Secret default/demo-creds`
and the ConfigMap equivalents). `optional: true` references never wait. As
soon as the object, or the listed key, exists the unit is rendered and the
container starts without a rollout restart; creating or updating the Secret
or ConfigMap triggers the retry directly, and the sync loop retries as a
safety net. A Job gets the same wait marker on its status and is started when
its references appear.

### subPath

A `volumeMounts[].subPath` selects one entry inside a volume instead of
mounting the whole volume. q8s implements it for every volume source it
renders: Pods, Deployments, Jobs, CronJobs, init containers and native
sidecars. The path must be relative and clean: no leading `/`, no `..`
element, no empty element (so no `//` or trailing `/`), no `.` element, no
control characters or `"`, and no `:` or `,`. Invalid values are rejected
with 422. `subPathExpr` is not implemented and is also rejected with 422
instead of being ignored.

On a `persistentVolumeClaim` or `emptyDir` mount the subPath also names a
directory q8s creates inside the named volume before the container starts (see
below), so it must match `^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`. A space,
quote, `$`, `%`, backtick or another shell metacharacter is rejected with 422
there, as Kubernetes does for a subPath that is not a valid path element. A
`configMap`, `secret` or `hostPath` subPath keeps the wider rule above, because
it only becomes part of a `Volume=` source path.

For a `configMap` or `secret` volume the source is `<projected directory>/<subPath>`
and the line is a read-only bind mount, for example:

```yaml
volumeMounts:
- name: options
  mountPath: /data/options.json
  subPath: options.json
volumes:
- name: options
  configMap:
    name: demo-options
```

renders `Volume=/run/q8s/configmaps/<namespace>/demo-options/options.json:/data/options.json:ro,z`.
When the volume lists `items`, the projection directory is the per-workload
one and `subPath` refers to the projected item path below it. As in
Kubernetes, q8s does not update a `subPath` mount when the ConfigMap or Secret
changes; the container sees the content from the time it started. If the
selected file is missing from the projection, podman fails the container
start. Kubernetes creates an empty directory in that case, so this is a
deliberate difference.

For a `hostPath` volume or a `hostpath` class PVC, the source is
`<host path>/<subPath>` with the same options as without `subPath`. A
`hostPath` volume violates the `baseline` Pod Security level (creating the
`hostpath` PVC itself stays administrator-only), and the SELinux relabel
behaviour of the PVC class is unchanged.

For a standard or `standard-shared` PVC, for a PVC with an unknown storage
class, and for an `emptyDir`, the volume is a named Podman volume. Quadlet's
`Volume=` syntax has no subpath option, so a `subPath` is rendered as
`Mount=type=volume,source=<volume name>,destination=<mountPath>,subpath=<subPath>`
with the usual `ro`, `z`/`Z` and `idmap` options. This relies on podman 5's
`subpath` support for `--mount type=volume`; podman 5 is the minimum q8s
requires. A `subPath` on a memory-backed `emptyDir` mounted at `/dev/shm` is
rejected with 422, because that volume is rendered as `ShmSize=` and has no
mount point of its own.

The `source=` value is the volume's exact `VolumeName=`, not the bare file
base. A PVC unit therefore also gets
`Requires=<base>-volume.service` and `After=<base>-volume.service`, the
service quadlet derives from its `<base>.volume` file, so the volume exists
and carries the name and labels of that unit before the container starts.
An `emptyDir` has no `.volume` file and gets no such dependency.

Kubernetes has the kubelet create a missing subPath directory inside the
volume before the container starts; podman does not. q8s does it in the unit's
pre hook. Every container unit q8s renders carries two fixed lines in its
`[Service]` section:

```ini
ExecStartPre=/path/to/q8s hook pre
ExecStartPost=/path/to/q8s hook post
```

The lines contain no value from the manifest. The helper connects to the local
hook socket, the server identifies the unit from the caller's cgroup, and only
then computes and creates the missing directories: one per distinct (volume,
subPath) pair of that unit's container, with `podman volume create --ignore`,
`podman volume inspect` for the mountpoint and `mkdir -p` there. A rootless
host runs the mkdir through `podman unshare`, so it can write a volume `_data`
directory owned by a mapped uid. The action is required: if it fails, the unit
start fails and systemd retries it. No subPath value reaches a shell. See
[the unit hooks design](design-unit-hooks.md) for the protocol, the socket
and the failure semantics.

`kubectl debug node/<node> --image=busybox -it` creates this shape for an
administrator, with `/` mounted at `/host` and `hostPID`, `hostNetwork`,
`hostIPC` and a privileged container:

```bash
kubectl debug node/<node> --image=busybox -it
```

An `emptyDir` is a Podman named volume. A bare Pod uses
`q8s_{namespace}_{pod}_{volume}`. Each replica of a Deployment uses its own
volume, `q8s_{namespace}_{deployment}_{replica-index}_{volume}`, so a file
written by one replica is not visible in another, as in Kubernetes. Job and
CronJob runs keep the per-workload name
`q8s_{namespace}_{job-or-cronjob}_{volume}`. The underscore separator cannot
appear in a Kubernetes name, so a bare-pod name and a replica name can never
collide (they have four and five underscore-separated parts), and an
emptyDir can never collide with another namespace's emptyDir or with a PVC
volume, which is named `{namespace}_{claim}` (or the legacy `{namespace}-{claim}`
for a claim created before this release). An `emptyDir` with
`medium: Memory` mounted at `/dev/shm` is rendered as `ShmSize=` instead, as
described above under Pods.

A bare Pod's emptyDir lives as long as the Pod. A Deployment replica's
emptyDir belongs to that replica incarnation: it is removed, after the
container is stopped and removed, when the replica pod is deleted through the
API, when a scale-down drops that replica, and when the Deployment or its
namespace is deleted. A container restart, including a Podman restart, keeps
the volume, as in Kubernetes. A rollout or template change keeps the volume
because the existing redeploy path restarts the unit in place rather than
stopping it and starting a new pod. Deleting a single Deployment replica pod
through the API also recreates that replica in the same request when the
Deployment still exists and its index is below `spec.replicas`; there is no
controller that would do it later. The recreated pod restarts its units, so it
runs its init containers again instead of inheriting the deleted pod's
finished oneshot units. A volume that stays behind is reported by
`q8s doctor`, which prints the `podman volume rm` command to clean it up.

Only `metadata.labels` values that satisfy the Kubernetes label rule are
stored, because pod labels are copied onto the generated container as a
whitespace-separated `Label=` list.

### Downward API (env)

An env `valueFrom` must set exactly one of `configMapKeyRef`, `secretKeyRef`,
`fieldRef` or `resourceFieldRef`. Any other shape, including two sources in
one `valueFrom` or a `valueFrom` with no source, is rejected with 422.

`valueFrom.fieldRef.fieldPath` accepts the same values Kubernetes accepts for
env:

- `metadata.name`, `metadata.namespace`, `metadata.uid`
- `metadata.labels['<key>']`, `metadata.annotations['<key>']`
- `spec.nodeName`, `spec.serviceAccountName`
- `status.hostIP`, `status.hostIPs`, `status.podIP`, `status.podIPs`

`fieldRef.apiVersion`, if set, must be `v1`. The list forms (`status.podIPs`
and `status.hostIPs`) are comma-separated, as the kubelet renders them. A
Deployment replica reads its own name, UID and pod address, not the
Deployment's. A hostNetwork pod reports the node InternalIP as its pod IP. An
unset `spec.serviceAccountName` resolves to `default`.

`valueFrom.resourceFieldRef.resource` accepts `limits.cpu`, `limits.memory`,
`limits.ephemeral-storage`, `requests.cpu`, `requests.memory` and
`requests.ephemeral-storage`. `divisor` defaults to `1` (cores for CPU, bytes
for memory and ephemeral-storage), and the value is the quantity divided by
the divisor, rounded up to an integer. `containerName` defaults to the
container the env belongs to and otherwise must name a container of the same
pod. A missing request defaults to the limit, and a missing limit falls back
to the node capacity.

A Job run pod is named `<job>-run` and its UID and fixed address are derived
before the unit is rendered, so every supported field resolves for a Job. A
CronJob run pod is only named and addressed when the timer fires, so
`metadata.name`, `metadata.uid`, `status.podIP` and `status.podIPs` are
rejected with 422 for a CronJob template (a hostNetwork CronJob still resolves
its pod IP, which is the node InternalIP). Labels and annotations resolve from
the pod or pod template at render time; a later patch of a running pod's
labels or annotations is not propagated into env, as in Kubernetes.

A `downwardAPI` volume supports its own field path rules, described under
[Projected and downwardAPI volumes](#projected-and-downwardapi-volumes).
The pod status and spec paths that env accepts are not allowed there. A pod
label or annotation patch rewrites the mounted downwardAPI files, although a
running container's env keeps the value it started with.

## Variable references

q8s expands `$(NAME)` references in `containers[].env[].value`,
`containers[].command` and `containers[].args` with the Kubernetes algorithm.
`$(NAME)` becomes the variable's value, an undefined reference stays literally
`$(NAME)`, `$$` becomes one literal `$`, `$$(NAME)` becomes the literal text
`$(NAME)`, a `$` not followed by `(` or `$` stays unchanged, and an
unterminated `$(` stays literally. The same rules apply to init containers,
native sidecars, Job and CronJob pod templates and ephemeral containers.

Environment entries are processed in order. Variables from `envFrom` come
first, then each explicit `env[]` entry; an explicit value may reference
`envFrom` variables and earlier `env` entries, but a reference to a later entry
stays literal. `valueFrom` values (`configMapKeyRef`, `secretKeyRef`,
`fieldRef`, `resourceFieldRef`) are data and are not expanded. `command` and
`args` are expanded against the container's final environment after all env
expansion. Probes and lifecycle hooks are not expanded.

A value that uses a Secret-derived variable (`secretKeyRef` or an `envFrom`
`secretRef`, or an env value derived from one) is itself Secret-derived. It is
kept out of the world-readable quadlet `.container` file and written to the
0600 `EnvironmentFile` instead, never to an `Environment=` line. A non-secret
env value that only references non-secret variables is expanded into the unit
as before.

When `command` or `args` reference a Secret-derived variable, q8s does not put
the value in the unit. Each distinct referenced variable gets a synthetic
systemd variable `Q8S_ARG_<n>` (numbered from 0 in order of first use), written
with its value to a 0600 `<pod>.args.env` file next to the pod env file, and
that file is loaded by the unit's `[Service] EnvironmentFile=`. The `Exec=`
line carries `${Q8S_ARG_<n>}` references, expanded by systemd verbatim, while
all other text in the word keeps the normal escaping. When a command element
references a Secret-derived variable, `Entrypoint=` is written as a plain
string with `command[0]`, and `command[1:]` followed by `args` goes into
`Exec=`. q8s rejects with 422 a `command[0]` that references a Secret-derived
variable
(`spec.containers[i].command[0]: Unsupported value: the executable must not
reference a Secret-derived variable on q8s`), or that cannot be a plain
`Entrypoint` (a space, quote, `[` or empty value) when the command references
a Secret-derived variable. If no element references a Secret-derived
variable, the existing JSON `Entrypoint=` form is unchanged. No `.args.env`
file is written when nothing references a Secret-derived variable.

Ephemeral containers run from a direct `podman run` argv rather than a unit
file, so their env, command and args are expanded fully, including Secret
values, as in Kubernetes.

Deviation: Kubernetes reads Secret values again on every container start.
For a Pod or Deployment q8s writes the Secret-derived env file and `.args.env`
when it renders the workload (create, template change, `kubectl rollout
restart`), so a Secret change reaches env values and arguments only after the
next render, not on a plain container restart. This is the same as for
Secret-derived env values without references. A CronJob re-renders its env
files and unit when the Secret changes, so its next run uses the new value.

## Container lifecycle hooks

`lifecycle.preStop` and `lifecycle.postStart` are supported on the app
containers and native sidecars of Pods, Deployment replica pods, Jobs and
CronJobs. A plain init container cannot carry a lifecycle, as in Kubernetes
(422). Each hook must set exactly one action: `exec`, `httpGet` or `sleep`.
`tcpSocket` is deprecated for lifecycle hooks in Kubernetes and rejected with
422 instead of being ignored, and a lifecycle with no action or more than one
action is rejected too.

The hook lines contain no value from the manifest. A container with
`lifecycle.preStop` gets

```ini
ExecStop=-/path/to/q8s hook prestop
TimeoutStopSec=<terminationGracePeriodSeconds + 15>
```

in its `[Service]` section, and a container with `lifecycle.postStart` gets
`ExecStartPost=/path/to/q8s hook poststart` after the fixed `hook post` line.
Quadlet appends its generated `ExecStop=podman rm ...` line after the section
q8s writes, so systemd runs the preStop hook while the container is still
running and only then stops and removes it. `TimeoutStopSec` is set only for a
container with a preStop hook; every other unit keeps its previous stop timeout.
The extra 15 seconds cover podman's stop and remove work after the hook.

`exec` runs `podman exec <container> <command...>` with the command as an argv
and no shell in between. `httpGet` uses the same in-container `sh` script as an
httpGet probe: it needs `/bin/sh` and curl, wget or python3 in the image, sends
the request to the container's own network namespace and treats an HTTP error
status as a failure. `sleep` runs on the q8s server and is limited to
`terminationGracePeriodSeconds`; it is useful for graceful drain without an
extra binary in the image.

A failed postStart answers FAIL, so the unit start fails and systemd stops the
unit; the normal `Restart=` policy and crash-loop backoff then apply, matching
Kubernetes killing a container whose postStart failed. A failed preStop only
warns and the termination continues, as in Kubernetes. Both record a Warning
event on the workload (`FailedPostStartHook` with a `PostStartHookError:`
message, or `FailedPreStopHook` with `PreStopHookError:`). A container whose
spec no longer sets the hook answers OK at once, so an old rendered unit line
is harmless.

## Ephemeral containers (kubectl debug)

`kubectl debug -it POD --image=IMAGE --target=CONTAINER` works. q8s serves
GET, PATCH and PUT on `pods/<name>/ephemeralcontainers`; the body is the whole
Pod. Only `spec.ephemeralContainers` changes: the list may only grow, and an
existing entry may neither be changed nor removed. A regular Pod PATCH or
apply keeps the stored ephemeral containers. `kubectl exec`, `kubectl attach`
and `kubectl logs -c <debugger>` use the same container selector as any other
pod container.

The debug container is started with `podman run -d`, never through systemd
or a quadlet file, and it is never restarted. A single-container pod has no
Podman pod, so the debug container joins the target's network, IPC and UTS
namespaces with `container:<target>`, and its user namespace too when a
rootful pod runs with `UserNS=auto`. A pod that renders as a Podman pod is
joined with `--pod`. With `--target`, the target's PID namespace is joined as
well, so the debugger sees the target's processes as in Kubernetes.

Joining with `container:` makes the debug container a Podman dependent of the
target, and Podman refuses to remove a container that still has dependents.
When the debug container exits, q8s records its exit code in the status and
then removes it. When the target's main process ends, everything in its PID
namespace is killed, so the debug container exits too and is removed before
the target's unit restarts (RestartSec is 5 s). Deleting the pod, a
Deployment replica or a namespace, and uninstalling, remove the debug
containers first. A debug container runs with the journald log driver, so its
logs stay readable with `kubectl logs <pod> -c <debugger>` after it is removed,
for the pod's lifetime (journald retention permitting).

Commands, args, environment and the working directory are passed as a plain
podman argv. The following fields are rejected with 422:
- ports, probes, lifecycle, resources, resize policy and restart policy;
- volume mounts, volume devices, `envFrom` and `env[].valueFrom`, which answer
  that they are not supported by q8s;
- a privileged security context, and any added capability other than
  `SYS_PTRACE`. kubectl debug's default profile adds `SYS_PTRACE`, and it is
  passed to podman as `--cap-add`.

A missing or stopped target answers 422 and stores nothing.

`status.ephemeralContainerStatuses` is refreshed from the same Podman listing
that updates the other containers. Ephemeral containers never count as app
containers, so they do not affect the pod phase, the READY column or
`containerStatuses`.

## Extended resources and host devices

The administrator configures host devices in `config.json` (see
[Host devices](configuration.md#host-devices)). Each configured device is one
extended resource with a quantity of `1` in the node's `status.capacity` and
`status.allocatable`. A workload requests it like any other extended resource:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: zigbee
spec:
  containers:
    - name: app
      image: demo-app:1
      resources:
        limits:
          example.com/ttyUSB0: 1
```

The container that requests the device gets `AddDevice=/dev/ttyUSB0` in its
quadlet. This works for app containers, init containers and native sidecars of
a Pod, Deployment, Job or CronJob. `resources.requests` is accepted too;
Kubernetes requires requests and limits to be equal for an extended resource.

Scheduling follows Kubernetes on the single node:

- a request for an extended resource that is not configured (and is not
  `nvidia.com/gpu` or `amd.com/gpu`), or a quantity greater than one, leaves the pod Pending
  with condition `PodScheduled=False`, reason `Unschedulable` and message
  `0/1 nodes are available: 1 Insufficient <name>.` Nothing is rendered or
  started for it. The sync loop retries the request and starts it when the
  configuration changes.
- one device has one consumer. A second pod that requests a device another
  existing pod holds stays Pending with the same condition and message until
  the first pod is deleted. Deployment replicas follow the same rule: the
  replica that gets the device runs and the others wait.
- device allocation ends when the pod is deleted, not when its container exits.
  A finished pod keeps its device until the pod object is deleted.

Device discovery, hot-plug, quantities greater than one and sharing one device
between pods are not implemented. `privileged` and `hostPath` violate the
`baseline` Pod Security level and are unrelated to this feature.

## Host ports and hostNetwork container ports

A container port with `hostPort` claims that port on the host. On a pod with
`spec.hostNetwork: true`, q8s applies the Kubernetes default when the object
is written: every port without `hostPort` gets `hostPort` equal to its
`containerPort`, and a `hostPort` that differs from `containerPort` is
rejected with 422. The stored object shows the defaulted value. Declare
`ports.containerPort` on hostNetwork pods so q8s can see the claim. A
hostNetwork pod gets no `PublishPort=`: it already listens on the host.

Host ports are checked when a pod is about to be rendered and started, not
when it is written. A pod whose port another pod already holds stays Pending
with condition `PodScheduled=False`, reason `Unschedulable` and message
`0/1 nodes are available: 1 node(s) didn't have free ports for the requested pod ports.`
Nothing is rendered or started for it, and the sync loop starts it as soon as
the port is free. Sibling replicas of one Deployment follow the same rule, so
only one replica with a given host port runs.

A finished pod (phase `Succeeded` or `Failed`) releases its ports, as does a
pod that is itself waiting for a device or a host port. A pod re-rendered
under its own name never conflicts with itself.

Two pods wanting the same host port are not rejected when written. Off the
host network a collision with a socket-activation port or a NodePort Service
still is; a hostNetwork pod is checked only when it starts. So a catalog of Deployments may declare the same port with
`replicas: 0`. Scaling one up and another down in either order starts
whichever pod finds the port free; the other waits.

## Pod IP addresses

A pod that is not `hostNetwork` gets one IPv4 address on its namespace
network when it is created, and keeps it for its lifetime: restarting its
container does not change the address, and `status.podIP` and `status.podIPs`
report it before the container starts. The address is rendered into the unit
as `Network=q8s-<namespace>.network:ip=<address>` on the `.container` for a
single-container pod and on the `.pod` for a multi-container pod, the same way
the attach-all-networks Traefik address is pinned.

Allocation is derived from the stored pods, so it survives a q8s restart and
an address is released when its pod is deleted. q8s walks the namespace
subnet from the top downward, which keeps fixed addresses away from the
addresses podman's own IPAM hands out from the bottom. The network address,
the subnet broadcast address, the gateway (the first host address) and the
last usable address are never assigned: the last usable address belongs to an
attach-all-networks pod such as Traefik on every namespace network. An
attach-all-networks pod keeps that existing pinning. When a namespace is
created, q8s waits for its network to exist before pinning the new address in
the pod's quadlet, and joining a new namespace network never restarts the pod.

A full namespace subnet does not fall back to a podman-assigned address. The
pod stays `Pending` with a `PodScheduled=False` condition, reason
`Unschedulable`, and a `FailedScheduling` event that names the namespace
network and its subnet; no unit is written until a free address appears. A
Deployment instance keeps its address when its pod template changes, even
though the container is replaced.

A `hostNetwork` pod reports the node's `InternalIP` in `status.podIP`, as in
Kubernetes. It is not attached to a namespace network. It is a Service
backend at the node address (rootful) or `hostGatewayIP` (rootless), as
described in [Services](#services).

Every pod q8s can place carries the single node's identity. `spec.nodeName` is
the node name (the local hostname, the same value as the node
`metadata.name`), and once the pod has a `status.podIP` its `status.hostIP`
and `status.hostIPs` (`[{ip: <hostIP>}]`) report the node `InternalIP`. This is
true for Pods, Deployment replica Pods, Job run Pods and CronJob run Pods, and
`kubectl get pods -o wide` shows the node in its NODE column. A `hostNetwork`
pod therefore has `status.hostIP` and `status.podIP` both equal to the node
`InternalIP`. A pod that cannot be scheduled, for example one waiting for a
host device or for a free address in a full namespace subnet, has a
`PodScheduled=False` condition, reason `Unschedulable`, and carries neither
`spec.nodeName` nor `status.hostIP`; it gets both once the wait is cleared.
`spec.nodeName` is immutable: an update or patch that tries to change a node
name q8s already set keeps the stored value.

A hostNetwork pod with `dnsPolicy: ClusterFirstWithHostNet` also gets
`AddHost=` entries for every Service with a ClusterIP in its namespace:
`svc`, `svc.ns`, `svc.ns.svc` and `svc.ns.svc.cluster.local`. Rootful the
entries point at the ClusterIP. Rootless they point at `127.53.A.B`, derived
from the low two octets of ClusterIP `x.y.A.B`; this mapping needs a service
CIDR of `/16` or longer, and q8s logs once and omits the entries when the
configured range is shorter. Pods with another `dnsPolicy` and pods that are
not hostNetwork render without these entries. The same `dnsPolicy` on a
Deployment, Job or CronJob pod template renders the same entries. A Service
create or delete re-renders the affected pods and Deployment instances. When
only the `AddHost=` entries changed, q8s writes the new unit files and updates
each running pod's `/etc/hosts` in place, without restarting the pod; a unit
whose file changed in any other way is still restarted. This is a deviation
from Kubernetes, which resolves these names through cluster DNS; q8s uses the
pod's hosts file instead. A pod's own `spec.hostAliases` are rendered first, in
spec order, and these Service entries follow, so a duplicate hostname keeps
both lines and the user's line wins in `/etc/hosts`.

Rootless those loopback addresses are where the Service proxy listens. q8s
binds one listener per TCP Service port in the host network namespace and hands
it to the helper in the rootless network namespace; a Service port below the
host's `net.ipv4.ip_unprivileged_port_start` cannot be bound and is reported
with a `HostProxyBindFailed` Warning event on the Service. See
[Services](#services) for the helper and its limits.

A Job gets a fixed address from the same range, kept in the server-owned
`q8s.io/pod-ip` annotation on the Job and used by its single run pod; deleting
the Job releases it. CronJob runs stay dynamic: q8s renders one unit per
CronJob and the run pod name only exists after the timer fires.

On start, a stored pod or Job without an address gets one. A running pod
keeps the address the store already observed for it when that address is
inside the allocatable range and free, so an upgrade does not move a running
pod. The unit is re-rendered with the fixed address and an active one restarts
once.

## Pod status

`status.containerStatuses[].restartCount` counts both automatic systemd
restarts (`Restart=`) and manual unit restarts (`systemctl restart` or
`systemctl start`). systemd resets `NRestarts` on a manual restart, so q8s
also counts a new container instance: `status.containerStatuses[].containerID`
is `podman://<id>`, and a new ID that no automatic restart explains is one
restart. The reported count never decreases while the pod exists.

A unit that systemd marked failed, including `Result=start-limit-hit`, is not
left failed for a Pod or Deployment pod whose `restartPolicy` allows another
start. q8s waits kubelet's crash-loop backoff before it retries: 10 s for the
first failed start, doubling for every consecutive failure and capped at
5 min. A container that ran for at least 10 min before it failed starts the
sequence again. The wait is measured from
`status.containerStatuses[].lastState.terminated.finishedAt`, so a unit that
has already been failed longer than its backoff is retried immediately.

While the backoff runs, the container is waiting with reason
`CrashLoopBackOff` and the kubelet message, for example
`back-off 40s restarting failed container=app pod=demo-app`, so
`kubectl get pods` shows `CrashLoopBackOff`. The retry clears the failed state
with `systemctl reset-failed` and starts the unit again. A Podman pod resets
and starts the failed member service; a failed `.pod` service is reset and
started itself. The restart count keeps counting: the next start is a new
container ID, which `UpdatePodRestartInfo` records. A unit whose object was
deleted, a `restartPolicy: Never` pod, a Job or CronJob run and init
containers of a running pod are never retried, and at most one retry is
pending per unit.

A Pod waiting for a Secret or ConfigMap keeps phase Pending, Ready false and
a container waiting state that carries the reason and message. The
`kubectl get pods` STATUS column shows the same reason. The marker is also a
`PodReadyToStartContainers=False` condition, so status sync preserves the
waiting state until the unit is rendered and the marker is cleared.

A replaced Deployment instance starts its status from scratch: phase Pending,
no container statuses, and then the new pod's own init and app containers. An
init container unit that still reports the run of the pod it replaced (its
start predates the pod's creation timestamp) does not count as initialized,
so the app containers are reported waiting with reason `PodInitializing`
until the init containers really ran again. The reset happens only after the
previous incarnation stopped, so a waiting state never describes a container
of the pod it replaced.

## apiextensions.k8s.io/v1

| Resource | kubectl verbs | Notes |
|---|---|---|
| `customresourcedefinitions` | get, list, watch, create, update, patch, delete | User CRDs are stored and served. The three Traefik CRDs `middlewares.traefik.io`, `tlsoptions.traefik.io` and `ingressroutetcps.traefik.io` stay read-only |

q8s stores user CRDs and their custom resources in a store of their own,
`{dataDir}/crs`, not in `store.json`. Frequent status writes from an operator
therefore never rewrite the main store. The API validates that the CRD name is
`<plural>.<group>`, that the group is a DNS subdomain not already served by
q8s, that the scope is `Namespaced` or `Cluster`, that exactly one version is
the storage version and that the conversion strategy is `None`. `spec.scope`
is immutable after creation. `Established` and `NamesAccepted` conditions and
`status.acceptedNames` are set on create. A CRD update keeps the stored status
and, when the spec is unchanged, keeps the resourceVersion without sending a
watch event; the status subresource changes only status. Deleting a CRD
deletes all of its objects.

For every served version q8s serves the namespaced resources at
`/apis/<group>/<version>/namespaces/<namespace>/<plural>` and the
all-namespaces list and watch at `/apis/<group>/<version>/<plural>`. A
cluster-scoped CRD is served at `/apis/<group>/<version>/<plural>` and
`/apis/<group>/<version>/<plural>/<name>` instead; discovery reports
`namespaced: false`, a namespaced path for it answers 404, and a cluster path
for a namespaced resource answers 404. A non-empty `metadata.namespace` on a
cluster-scoped object is cleared, as in Kubernetes. Cluster-scoped objects are
stored under `objects/<group>/<plural>/_cluster/<name>.json`; since namespaces
are DNS labels, `_cluster` can never collide with one. Create,
get, list, watch, update, patch, delete, label and field selectors,
optimistic concurrency, generation changes on spec edits, `additionalPrinterColumns`
for `kubectl get`, and the `status` subresource when the CRD declares it are
supported. A main-resource write keeps the stored status when the version
declares a status subresource, an update that changes nothing keeps the stored
resourceVersion and sends no watch event, and generation changes only on spec
edits. Custom resource `/status` writes follow the same no-op rule. Finalizers
are honored on delete, and deleting a namespace leaves cluster-scoped objects
alone. q8s does not validate custom resources against `openAPIV3Schema`, does
not apply schema defaults and does not render custom resources into Podman
units.

The embedded Traefik CRD list remains so clients that build type information
from CRD schemas (Terraform's `kubernetes_manifest`, for example) can plan
Traefik Middleware, TLSOption and IngressRouteTCP objects.

## Field selectors

List and watch requests accept `fieldSelector`, parsed with the Kubernetes
field selector parser. The operators `=`, `==` and `!=` work on every
supported field. An empty value selects everything. A malformed value, or a
term on a field the kind does not support, answers 400 BadRequest with the
message `field label not supported: <field>` for an unsupported field, as
kube-apiserver does.

Every kind supports `metadata.name` and `metadata.namespace`. In addition:

| Kind | Supported fields |
|---|---|
| Pod | `spec.nodeName`, `spec.restartPolicy`, `spec.schedulerName`, `spec.serviceAccountName`, `spec.hostNetwork` (`true`/`false`), `status.phase`, `status.podIP`, `status.nominatedNodeName` |
| Secret | `type` |
| Namespace | `status.phase` |
| Node | `spec.unschedulable` (`true`/`false`) |
| Job | `status.successful` (decimal string) |
| ReplicaSet | `status.replicas` (decimal string) |
| Event | `involvedObject.kind`, `involvedObject.namespace`, `involvedObject.name`, `involvedObject.uid`, `involvedObject.apiVersion`, `involvedObject.resourceVersion`, `involvedObject.fieldPath`, `reason`, `reportingComponent`, `source`, `type` |

Events accept `involvedObject.uid`, `involvedObject.resourceVersion` and
`involvedObject.fieldPath` but do not filter on them, because q8s records some
events before the object's UID is known. This keeps `kubectl describe pod`
working: it selects an object's events with `involvedObject.name`,
`involvedObject.namespace` and `involvedObject.uid`.

Custom resources and CustomResourceDefinitions support only `metadata.name`
and `metadata.namespace`; any other field answers 400.

## Pod subresources

| Subresource | kubectl command | Notes |
|---|---|---|
| `log` | `kubectl logs [-f] [--tail N] [--timestamps]` | Live containers stream `podman logs`; a finished or removed container is read from the journal (the pod's unit and `CONTAINER_NAME`), limited to lines since the pod was created |
| `exec` | `kubectl exec [-it] pod -- cmd` | WebSocket v5.channel.k8s.io |
| `attach` | `kubectl attach pod` | WebSocket attach to the container's main process |
| `ephemeralcontainers` | `kubectl debug -it pod --image=IMAGE --target=CONTAINER` | GET, PATCH and PUT of the whole Pod; starts one `podman run -d` container per new entry |

## Features

- **Watch**: all list endpoints support `?watch=true` (kubectl get -w, Freelens, k9s)
- **Label selectors**: `key=value`, `key==value`, `key!=value`, `key`, `!key` on all list endpoints
- **Field selectors**: the Kubernetes field label sets per kind (see [Field selectors](#field-selectors)); an unsupported field answers 400 instead of returning every object
- **Patch**: JSON merge patch and strategic merge patch (array-merge-by-name for containers/env/volumes); RFC 6902 JSON Patch (`application/json-patch+json`) on all resources; Terraform's provider patches Secret `data` keys and container/spec changes this way
- **Server-side apply**: `PATCH` with `Content-Type: application/apply-patch+yaml` is translated to a create or merge patch. q8s has no managed fields, so apply uses a single-manager model: the applier owns `spec`, `data`, `binaryData`, `stringData`, `metadata.labels` and `metadata.annotations`. `fieldManager` and `force` are accepted and ignored. Server-side apply honours
`dryRun=All` on new and existing objects.
- **Field validation**: create (`POST`), update (`PUT`) and every patch type (`PATCH`, including server-side apply) accept the `fieldValidation` query parameter. Values are `Strict`, `Warn` and `Ignore`; missing or empty means `Warn`, and any other value answers 400 BadRequest. `Strict` rejects unknown or duplicate fields with a 400 BadRequest strict decoding error and stores nothing. `Warn` succeeds and adds one `Warning: 299 - "..."` response header per unknown or duplicate field. `Ignore` succeeds silently. Unknown fields are never stored. Patches are checked on the patched result, and status subresource writes are not checked
- **Custom resource pruning**: custom resource create, update and patch prune unknown fields against the CRD version's structural schema, like kube-apiserver. Fields below `x-kubernetes-preserve-unknown-fields: true` or allowed by `additionalProperties` are kept, `apiVersion`, `kind` and `metadata` are always allowed, and `metadata` is checked against `ObjectMeta`. Duplicate JSON fields are reported like unknown fields. A version without a schema prunes nothing. `fieldValidation` controls whether unknown fields are rejected, warned about or silently pruned
- **No-op writes**: a `PUT`, patch or apply that produces the same object as the stored one (after server defaulting and copying server-owned fields) returns the stored object with the same resourceVersion and generation, writes nothing and sends no watch event. `metadata.generation` still changes only when the spec changes
- **Dry-run writes**: every resource q8s writes honours `?dryRun=All` on create (`POST`), update (`PUT`), patch (all patch types), delete (single and collection), status subresource writes, apply and the Deployment scale subresource. A dry-run request runs the same decoding, defaulting, validation, RBAC and host-access checks, conflict and ServiceAccount escalation checks, and returns the object as it would be stored (with server metadata and any generated name), but stores nothing, bumps no resourceVersion, records no event and writes no quadlet, ConfigMap or Secret file. Any other `dryRun` value is a 400. `kubectl diff`, `kubectl diff --server-side` and `kubectl apply --dry-run=server` work
- **Resource limits**: `resources.limits.memory` → `PodmanArgs=--memory=N --memory-swap=-1`, `resources.limits.cpu` → `PodmanArgs=--cpus=N` (via PodmanArgs for podman-version portability; skipped when cgroup controllers not delegated)
- **GPU**: `resources.limits["nvidia.com/gpu"]` of at least 1 → `AddDevice=nvidia.com/gpu=all` (CDI; podman resolves the GPU devices). The count is not allocated, so any request of 1 or more exposes every CDI GPU on the host.
- **AMD GPU**: `resources.limits["amd.com/gpu"]` of at least 1 → `AddDevice=/dev/kfd` and `AddDevice=/dev/dri`. Not allocated either; pick a GPU with `ROCR_VISIBLE_DEVICES` or `HIP_VISIBLE_DEVICES`.
- **Host devices**: a request of exactly 1 for a device configured in `devices` → `AddDevice=<host path>` (see [Extended resources and host devices](#extended-resources-and-host-devices)). The node advertises one of each and a second consumer waits until the first pod is deleted.
- **Shared memory**: an `emptyDir` with `medium: Memory` mounted at `/dev/shm` → `ShmSize=<bytes>` from `sizeLimit`; no `Volume=` line is generated for it. Without a `sizeLimit`, nothing is emitted.
- **Ulimits**: pod annotation `q8s.io/ulimits` (for example `memlock=-1:-1,nofile=65536`) → one `Ulimit=<item>` line per comma separated item. Items must match `name=soft[:hard]` and are rejected otherwise.
- **Sysctls**: `spec.securityContext.sysctls` accepts namespaced sysctls; whether a namespaced name outside the safe set is allowed depends on the namespace's Pod Security level (see [Pod Security Admission](pod-security.md)), and non-namespaced names (`vm.*`, `kernel.panic`) are rejected with 422. A single-container pod renders one `Sysctl=<name>=<value>` line per entry in `[Container]`; a multi-container pod renders `PodmanArgs=--sysctl=<name>=<value>` on the `.pod`, because the sysctl belongs to the namespaces its containers share. `net.*` with `hostNetwork: true` and IPC sysctls with `hostIPC: true` are rejected with 422.
- **Health checks**: `livenessProbe` owns the container's single podman health check (`HealthCmd=` in JSON exec form, plus `HealthOnFailure=kill` so the unit's `Restart=` actually restarts a failed container); otherwise `readinessProbe` supplies a status-only check. Both render `HealthInterval=` (from `periodSeconds`, default 10s), `HealthTimeout=` (from `timeoutSeconds`, default 1s), `HealthRetries=` (from `failureThreshold`, default 3) and `HealthStartPeriod=` (from `initialDelaySeconds`, only when set). An httpGet probe becomes a small `sh` script that requests `<scheme>://127.0.0.1:<port><path>` with the first client the image has (curl, else wget, else python3), so it needs `/bin/sh` and one of those in the image (distroless images need an exec probe); a named port is resolved against the container's ports and an unknown name is an error. `startupProbe` maps to `HealthStartupCmd=` and its own timing keys. `tcpSocket`, `grpc`, unsupported ports/headers/hosts and a `startupProbe` without a main probe are rejected with 422. See [configuration.md](configuration.md#health-checks-probes).
- **Port semantics**: `containerPort` is internal-only (namespace network); `hostPort` publishes to host via `PublishPort=`; a ClusterIP Service never binds a host port, its ClusterIP is DNATed to the selected pods and its name resolves through aardvark-dns (see [Services](#services)). Ingress backends still reach non-hostNetwork pods by their `<pod>.<ns>` DNS name on the namespace network; an explicit `hostPort` keeps its host publish.
- **Hostname**: a container's hostname is `spec.hostname`, otherwise the pod name cut to 63 characters, as the kubelet sets it (`HostName=`, or `--hostname` on the Podman pod); hostNetwork pods keep the node's hostname. Job and CronJob runs keep podman's default.
- **Host aliases**: `spec.hostAliases` renders one `AddHost=<hostname>:<ip>` line per hostname, in the order given, for Pods and Deployment, DaemonSet, Job and CronJob pod templates, both single-container and pod-shaped. A podman pod carries the lines on its `.pod` unit, where podman accepts `AddHost=`. User entries come before q8s's own `ClusterFirstWithHostNet` Service aliases; duplicate hostnames keep both lines and the user's line wins in `/etc/hosts`. `ip` must be an IPv4 or IPv6 literal and each hostname an RFC 1123 subdomain; an empty address, no hostnames or any invalid value is rejected with 422.
- **CrashLoopBackOff**: detected from restart count + non-zero exit, shown in pod status
- **Crash-loop retry**: a failed Pod or Deployment unit under `restartPolicy: Always` or `OnFailure` is reset with `reset-failed` and started again after kubelet's exponential backoff (10 s, 20 s, 40 s, ... up to 5 min); the waiting status carries `CrashLoopBackOff` and the back-off message
- **Bounded start retry**: an app container unit whose start job never happened (inactive with no queued job and no run for this pod) is started after 1, 2, 4, 8 and 16 s, then marked waiting `RunContainerError` until the pod is deleted or recreated; Kubernetes retries forever
- **StartLimitBurst=5**: systemd gives up after 5 failures within 60s; the sync loop retries such a unit instead of leaving it failed
- **Delete cascade**: deployment delete removes owned pods, stops units, removes quadlets; a background garbage collection pass deletes objects whose `metadata.ownerReferences` point at owners that no longer exist
- **Propagation policy**: `DELETE` accepts `propagationPolicy` (query or `DeleteOptions` body); `Orphan` strips the owner reference from dependents and keeps them, `Background` is the default and `Foreground` is treated as `Background`
- **Namespace delete**: stops the namespace's workload units, then stops its `{namespace}-{pvc}-volume.service` units, removes the `.volume` Quadlets and keeps the Podman volumes for `q8s doctor` to report; also stops `q8s-{ns}-network.service`, removes the `q8s-{ns}.network` Quadlet and runs `podman network rm q8s-{ns}`. The `rm` has no `--force`, so a container still joined to the network makes it fail and leaves the network for `q8s doctor` to report
- **Deployment restore**: on restart, deployment recreated from container labels if missing
- **command and args**: `command` replaces the image ENTRYPOINT (`Entrypoint=`) and `args` replaces CMD (`Exec=`), as in Kubernetes
- **Pod labels**: keys under `io.kubernetes.`, `io.podman.`, `io.containers.`, `PODMAN_` or `q8s.io/`, and `app.kubernetes.io/managed-by`, are rejected with 422
- **ConfigMap and Secret size**: the values of `data` plus `binaryData`, or `data` plus `stringData`, are limited to 1048576 bytes on create, update and patch
- **creationTimestamp**: set on create for every stored kind and preserved on update; a ConfigMap, Secret, PVC or Service loaded from an older store without one gets the store file's modification time
- **ServiceAccount credentials**: see [ServiceAccounts in pods](rbac.md#serviceaccounts-in-pods)
