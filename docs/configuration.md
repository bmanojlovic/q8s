# Configuration

## Port

The TCP port defaults to `6443`. To use a different one:

```sh
Q8S_PORT=8443 q8s install
```

The port is baked into the installed `q8s.socket` unit. Re-running `q8s install` without `Q8S_PORT` preserves the existing port.

## Service CIDR

Services get a ClusterIP from `serviceCIDR`, an IPv4 range that defaults to
`172.30.0.0/16`. Set it at install time or in `config.json`:

```sh
q8s install --service-cidr 192.0.2.0/24
```

```json
{
  "name": "myhost",
  "port": 6443,
  "serverURL": "https://myhost:6443",
  "serviceCIDR": "192.0.2.0/24"
}
```

The range must not overlap a podman subnet pool
(`internal/podman` `DefaultSubnetPools`, which includes podman's built-in
`10.89.0.0/16`, `10.90.0.0/15`, `10.92.0.0/14`, `10.96.0.0/11` and
`10.128.0.0/9`) or the subnet of an existing `q8s-{namespace}` network.
`q8s serve` refuses to start with a clear error when it does, and
`q8s doctor` reports the same overlap as a failing `service-cidr` check. Only
IPv4 is supported; an IPv6 range is rejected.

Allocation skips the network address and the first host address and always
picks the lowest free address. A requested free address inside the range is
honoured; a taken or out-of-range address is rejected with 422 and the
Kubernetes message. `clusterIP: None` stays headless, `type: ExternalName` has
no address, and the address is immutable after create. See
[Services](resources.md#services) for the exact rules and the migration of
Services stored by older q8s versions.

Traffic to the ClusterIP is DNATed to the Service's ready pods and its name
resolves through aardvark-dns; see the
[Service network design](design-service-network.md).

## Host gateway address

Rootless containers reach the host through the address podman maps to
`host.containers.internal`. q8s uses `hostGatewayIP` as the endpoint address
for a `hostNetwork` pod that a Service selects, and for the loopback
`AddHost=` names a hostNetwork pod gets from Services. It defaults to
`169.254.1.2` and must be an IPv4 address. Set it at install time or in
`config.json`:

```sh
q8s install --host-gateway-ip 169.254.1.2
```

```json
{
  "hostGatewayIP": "169.254.1.2"
}
```

Rootful mode ignores the value: hostNetwork backends use the node
`InternalIP` there. See [Services](resources.md#services) and
[Pod IP addresses](resources.md#pod-ip-addresses).

## Namespace network DNS

Each namespace gets a podman network `q8s-<namespace>`. In rootless mode the
generated `[Network]` unit sets `DNS=169.254.1.1`, podman's default pasta
`--dns-forward` address. pasta forwards DNS sent there to the host's resolver,
so pods can resolve external names even when the host's `/etc/resolv.conf`
points at a local resolver such as `127.0.0.1`, systemd-resolved
`127.0.0.53`, or dnsmasq. Without that setting aardvark-dns uses the host
resolver directly, and a loopback address is the rootless network namespace's
own loopback, so every external lookup times out while Service and pod names
still resolve.

Rootful mode leaves the network without a DNS server: aardvark-dns runs in
the host network namespace there and can use the host resolver directly.

`podman network create --ignore` never changes an existing network, so
`q8s serve` adds the forwarder to older namespace networks with
`podman network update --dns-add 169.254.1.1 q8s-<namespace>` on startup. The
same command fixes one by hand; a q8s restart applies it automatically.
`q8s doctor` warns when a rootless namespace network has no DNS server.

## Host devices

`devices` maps a Kubernetes extended resource name to one host device path.
A workload requests the device in `resources.limits` (or `resources.requests`)
and q8s writes the matching `AddDevice=<path>` into its quadlet, without
`privileged` or a `hostPath` volume:

```json
{
  "name": "myhost",
  "port": 6443,
  "serverURL": "https://myhost:6443",
  "serviceCIDR": "172.30.0.0/16",
  "devices": {
    "example.com/ttyUSB0": "/dev/ttyUSB0"
  }
}
```

The key must be a domain-prefixed Kubernetes extended resource name, for
example `example.com/ttyUSB0` or `smarter-devices/ttyUSB0`. Names without a
domain, names in the `kubernetes.io` namespace and names starting with
`requests.` are refused. The path must be absolute, below `/dev/`, clean, and
free of whitespace, `:`, newlines and control characters. An invalid entry
makes `q8s serve` refuse to start with a clear error, like an invalid
`serviceCIDR`.

The device is advertised once in the node's `status.capacity` and
`status.allocatable`. A request of exactly one is admitted; an unknown
resource or a quantity greater than one leaves the pod Pending with
`PodScheduled=False`, reason `Unschedulable`. One device has one consumer, so
a second pod that requests a device another existing pod holds waits until
that pod is deleted. See
[Extended resources and host devices](resources.md#extended-resources-and-host-devices)
for the workload view.

A device whose driver is a kernel module (for example `/dev/net/tun`, module
`tun`) must have the module loaded on the host. A container cannot trigger
the module autoload (on an SELinux host the request is denied), so opening
the device fails with "No such device". Load it at boot:

```sh
echo tun > /etc/modules-load.d/tun.conf
modprobe tun
```

The q8s user must be able to open each configured device read-write. Rootless
podman passes a device through only when the user can access it. For a serial
stick, add the user to the owning group (usually `dialout`) or install a udev
rule that grants the group read-write access:

```sh
sudo usermod -aG dialout alice
# log out and back in, then restart q8s
```

A udev rule can instead set the group and mode for a specific device:

```ini
SUBSYSTEM=="tty", ATTRS{idVendor}=="1234", ATTRS{idProduct}=="5678", GROUP="dialout", MODE="0660"
```

Reload rules with `sudo udevadm control --reload-rules` (and re-plug the
device). `q8s doctor` reports a configured device that is missing, is not a
character device, or is not read-write for the q8s user.

## Pod Security

q8s follows Kubernetes Pod Security Admission. Namespace labels
(`pod-security.kubernetes.io/enforce`, `warn` and `audit`, each with an
optional `-version`) choose the level for that namespace. A namespace without
labels uses the cluster defaults, which `q8s install` sets:

```sh
q8s install --pod-security-default=restricted
```

The defaults are `baseline` for enforce and `privileged` (no checks) for warn
and audit, as in the Kubernetes AdmissionConfiguration defaults, with version
`latest`. A `podSecurity` section in `config.json` can set each level and
version separately:

```json
{
  "podSecurity": {
    "enforce": "baseline",
    "enforceVersion": "latest",
    "warn": "privileged",
    "warnVersion": "latest",
    "audit": "privileged",
    "auditVersion": "latest"
  }
}
```

`warn` and `audit` default to `privileged` when they are not set. A workload
whose template violates the enforce level gets a Warning regardless. An invalid level or
version stops the server at startup with a message naming the field. See
[Pod Security Admission](pod-security.md) for the levels, the administrator
exemption, the q8s-only host access that requires `privileged`, and the
workload hold-back behaviour.

## kubectl setup

After `q8s install` prints the commands, run them:

```sh
kubectl config set-cluster q8s \
  --server=https://localhost:6443 \
  --certificate-authority=~/.local/share/q8s/certs/ca.crt \
  --embed-certs=true

kubectl config set-credentials q8s \
  --client-certificate=~/.local/share/q8s/certs/client.crt \
  --client-key=~/.local/share/q8s/certs/client.key \
  --embed-certs=true

kubectl config set-context q8s --cluster=q8s --user=q8s
kubectl config use-context q8s
```

This is the administrator kubeconfig. For additional users, certificates and
revocation, see [RBAC and user identities](rbac.md#user-kubeconfigs).

## Rootless vs rootful

| | Rootless | Rootful |
|---|---|---|
| Data dir | `~/.local/share/q8s` | `/etc/q8s` |
| Quadlet dir | `~/.config/containers/systemd/` | `/etc/containers/systemd/` |
| Systemd | `systemctl --user` | `systemctl` |
| Runtime | `$XDG_RUNTIME_DIR/q8s/` | `/run/q8s/` |
| Container IPs | private to the user netns (backends via published hostPorts) | routable from the host |

Rootless needs **lingering** so the systemd user manager (and with it every
q8s unit and container) keeps running after you log out:

```sh
q8s install          # enables linger automatically (falls back to a warning)
# or manually:
sudo loginctl enable-linger $USER
```

`q8s status` warns when lingering is off.

Rootful on a host with firewalld: `q8s install` also enables
`netavark-firewalld-reload.service`. firewalld drops netavark's runtime bridge
rules on `firewall-cmd --reload`, which cuts pod DNS and ingress until
`podman network reload --all` is run; the reload service listens for the
firewalld `Reloaded` signal and puts the rules back. If the unit is not
installed, install prints a warning instead of failing, and `q8s doctor` says
so. Rootless networks live inside the rootless network namespace and are not
affected.

## Certificates

`q8s install` creates a CA and the server and admin client certificates under
`{dataDir}/certs`. The server certificate always contains the DNS name
`host.containers.internal`; rootless installs also include the configured
`hostGatewayIP` (default `169.254.1.2`) as an IP SAN. These defaults are
computed at install time and are not written to `config.json`.

Re-running `q8s install` re-issues only what is needed and keeps `ca.crt`,
`ca.key` and every private key:

- the server certificate, when its effective SAN set changed, it expires
  within 30 days, it cannot be parsed, or `--reissue-server-cert` is passed;
- the admin client certificate, when it expires within 30 days.

A re-issued certificate never outlives the CA, and because the CA is
unchanged existing kubeconfigs keep working. If the CA itself expires within
30 days, install warns that `q8s install --rotate-ca` is needed and leaves the
CA alone.

`q8s install --rotate-ca` replaces the removed `--regenerate-certs` flag. It
creates a new CA, a new server key pair and a new admin client key pair, and
empties `revoked.json`. Every `q8s kubeconfig --user` kubeconfig and every
admin kubeconfig on other machines is then invalid and must be re-issued.
Pods that use ServiceAccounts keep the old CA in memory until they are
restarted; q8s rewrites their kubeconfig files on the next `q8s serve` start.

## Commands

```sh
q8s install    # generate certs, create dirs, install systemd units
q8s install --server https://myhost:6443  # set server URL for kubeconfig
q8s install --san-ip 10.0.0.5 --san-dns myhost  # add cert SANs (persisted)
q8s install --service-cidr 192.0.2.0/24  # ClusterIP range (persisted)
q8s install --host-gateway-ip 169.254.1.2  # rootless host address (persisted)
q8s install --reissue-server-cert  # re-issue the server certificate, keeping the CA
q8s install --rotate-ca  # new CA and all certificates (invalidates kubeconfigs)
q8s uninstall  # stop units and remove generated files, keeping store.json
q8s uninstall --yes    # no confirmation prompt
q8s uninstall --purge  # also remove the q8s data directory
q8s serve      # run API server directly (no systemd)
q8s start      # start q8s.socket (begin accepting connections)
q8s stop       # stop socket and service
q8s enable     # enable and start socket on boot
q8s disable    # disable socket
q8s status     # show socket/service state
q8s doctor     # read-only host capability report
q8s kubeconfig # print the administrator kubeconfig (uses persisted server URL)
q8s kubeconfig --user alice --group dev --days 90  # issue a user kubeconfig
q8s kubeconfig --name demo --server https://192.0.2.10:6443  # override cluster name and URL
q8s kubeconfig --revoke alice       # add a user to revoked.json
q8s kubeconfig --revoke-serial HEX  # add a certificate serial to revoked.json
q8s kubeconfig --revoked            # list revoked users and serials
q8s credential # exec credential plugin used inside pods
```

## Persistent configuration

`q8s install` writes `{dataDir}/config.json` with install-time settings:

```json
{
  "name": "myhost",
  "port": 6443,
  "serverURL": "https://myhost:6443",
  "extraSANIPs": ["10.0.0.5"],
  "extraSANDNS": ["myhost"],
  "serviceCIDR": "172.30.0.0/16",
  "hostGatewayIP": "169.254.1.2",
  "devices": {"example.com/ttyUSB0": "/dev/ttyUSB0"},
  "podSecurity": {
    "enforce": "baseline",
    "enforceVersion": "latest",
    "warn": "privileged",
    "warnVersion": "latest",
    "audit": "privileged",
    "auditVersion": "latest"
  }
}
```

- **Name** is the cluster and context name used by `q8s kubeconfig`; it defaults
  to the hostname and can be overridden with `--name`
- **Port** and **serverURL** are used by `q8s kubeconfig` and `q8s status`
- **ServiceCIDR** is the IPv4 range for ClusterIPs; it defaults to
  `172.30.0.0/16` when the key is absent and survives a re-install
- **HostGatewayIP** is the rootless address podman maps to the host; it
  defaults to `169.254.1.2` when the key is absent, must be IPv4 and survives
  a re-install
- **Devices** maps extended resource names to host device paths; it survives a
  re-install and is validated when `config.json` is loaded
- **PodSecurity** sets the Pod Security Admission defaults for namespaces
  without labels; it survives a re-install, `--pod-security-default` replaces
  the enforce level, and an invalid value is refused at startup
- **SANs** survive cert regeneration — no need to re-pass `--san-ip`/`--san-dns`
- Port can be overridden per-invocation with `Q8S_PORT` env var
- **Idempotency**: re-running `q8s install` or `q8s kubeconfig` with unchanged
  settings does not mint a fresh CA/client identity. `q8s install` keeps the
  CA and keys and re-issues only a certificate that is expiring or whose SAN
  set changed; `--rotate-ca` is the only operation that replaces the CA.
  Repeated `q8s kubeconfig` fetches are byte-identical and safe to merge.

## Pod-to-Quadlet mapping

A single-container Pod spec translates to a `.container` file; a multi-container pod gets a `.pod` file and one `.container` member file per container:

```ini
[Container]
Image=nginx:latest
ContainerName=default_nginx-0
Network=q8s-default.network
Label=io.kubernetes.pod.name=nginx-0
Label=io.kubernetes.pod.namespace=default
Label=io.kubernetes.pod.deployment=nginx
Label=app=nginx
Environment=KEY=value
Volume=default_my-pvc.volume:/data:Z
Volume=/run/q8s/configmaps/default/config:/etc/config:ro,z

[Unit]
Description=Pod nginx-0
StartLimitBurst=5
StartLimitIntervalSec=60

[Service]
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

Generated host names use `_` between the namespace and the object name and
before a fixed kind suffix: a Pod `nginx-0` in `default` is
`default_nginx-0`, a Job `batch` is `default_batch__job`, and a CronJob
`nightly` is `default_nightly__cron`. The API Pod name of a Deployment replica
stays `<deployment>-<index>`, and the Traefik Middleware and TLSOption
object keys stay `<namespace>-<name>` for manifest compatibility.

### command and args

`command` and `args` keep the Kubernetes meaning:

| Pod field | Quadlet key | Effect |
|---|---|---|
| `command` | `Entrypoint=` (JSON array) | replaces the image ENTRYPOINT |
| `args` | `Exec=` | replaces the image CMD |

With `command` and no `args`, the image CMD is dropped, as podman does when
the entrypoint is overridden. With only `args`, the image ENTRYPOINT stays.
With neither, the image defaults are unchanged. A container that sets
`command` renders differently from v0.8.x and restarts once on upgrade.

`command`, `args` and `env[].value` are passed to the container exactly as
written, newlines included, so a multi-line `sh -c` script is a normal
manifest. `$(VAR)` references are not expanded; the container sees that text
literally. The only character q8s refuses in these fields is a NUL byte
(422), because no unit file, argv array or environment file can carry it.

A value taken from a Secret through `env[].valueFrom.secretKeyRef` or
`envFrom` is the exception: it goes through podman's `--env-file`, which reads
one line per variable, so a Secret value with a newline is refused when the
pod is rendered.

A non-optional `env[].valueFrom` or `envFrom[]` reference to a missing Secret
or ConfigMap (or a missing key in one) does not fail the API request. The Pod
or Deployment replica is stored and waits with `CreateContainerConfigError`,
the same STATUS and message a kubelet reports, and its unit is written as soon
as the object or key exists. `optional: true` skips a missing reference. The
same retry runs when a referenced Secret or ConfigMap is created or updated
and in the sync loop.

Pod labels become `Label=` lines after the labels q8s sets. A label key under
`io.kubernetes.`, `io.podman.`, `io.containers.`, `PODMAN_` or `q8s.io/`, or
the key `app.kubernetes.io/managed-by`, is rejected with 422. A later label or
annotation change on a pod rewrites its Quadlet file without restarting it; see
[Supported Resources](resources.md#corev1).

A pod with `serviceAccountName` also gets two read-only workload mounts and
`KUBECONFIG`; see [ServiceAccounts in pods](rbac.md#serviceaccounts-in-pods).

## Storage classes

PVCs can specify a `storageClassName` to control how volumes are mounted:

| storageClassName | Quadlet Volume= | SELinux |
|---|---|---|
| `standard` (default) | `ns_name.volume:/mount:z` | Shared relabel |
| `standard-shared` | `ns_name.volume:/mount:z` | Shared relabel |
| `hostpath` | `/host/path:/mount:Z` | Exclusive relabel |

The `hostpath` class reads the host directory from the `q8s.io/host-path` annotation on the PVC. No `.volume` file is generated for hostpath PVCs. An optional `q8s.io/selinux-label` annotation selects the relabel mode for the host directory: `private` (default) emits `:Z`, `shared` emits `:z`, and any other value is rejected.

Named volumes use the shared label so that several pods can mount one claim, as Kubernetes allows for a ReadWriteOnce claim on one node. With the private label each pod that started relabelled the volume to its own SELinux categories, and the pods already running could no longer open files on it. A pod created before this change keeps `:Z` until its unit is rendered again, for example by `kubectl rollout restart`.

Deleting a `standard` or `standard-shared` PVC (or its namespace) stops the generated volume unit first and then removes only its `.volume` quadlet file. The Podman volume `{namespace}_{claim}_{uid8}` (or whichever name `spec.volumeName` records) and its data are kept, because q8s never deletes PVC data automatically. A new claim gets a new UID and therefore a new empty volume, never the retained volume of an earlier claim with the same name. A claim created before this release keeps its old `{namespace}-{name}` or `{namespace}_{name}` volume name and `.volume` file, which `spec.volumeName` records. A single PVC delete leaves the volume unit running while a stored Pod, Deployment, Job or CronJob still mounts the claim, since the container unit depends on the volume unit. Remove the volume by hand when the data is no longer needed, or delete its `Released` `PersistentVolume` with `kubectl delete pv <name>`: `podman volume rm <spec.volumeName>`. `q8s doctor` reports such a leftover as `data of deleted PVC` and prints that command. A `hostpath` claim has no Podman volume; deleting it only removes the claim and stops no unit.

Host path storage is available to administrators only: a non-administrator creating or patching a PVC with `storageClassName: hostpath` or the `q8s.io/host-path` annotation gets 403 Forbidden. See [Host access](rbac.md#host-access).

### Host access

The pod fields `securityContext.privileged: true`, `hostPID`, `hostIPC`,
`hostNetwork` and `hostUsers: true` reach host namespaces or switch off the
rootful user namespace. So do namespaced sysctls outside the Pod Security
Standards safe set and added capabilities outside the baseline set (see
[Container capabilities](resources.md#container-capabilities)). They are
rendered as podman flags and are checked by
[Pod Security Admission](pod-security.md): a Pod that violates the namespace's
`enforce` level gets 403 Forbidden, even when the change itself does not touch
the field, and a violating workload template is stored but not started.
`hostNetwork`, `hostPID` and `hostPath` are forbidden at the default
`baseline` level; `hostUsers: true` is allowed only at `privileged`. See
[Host access](rbac.md#host-access).

Namespaced sysctls are judged by the namespace's Pod Security level: an entry
outside the level's allowed set (for `baseline`, for example
`net.ipv4.tcp_sack`) is refused with 403 for a Pod and holds a workload
template back; see [Pod Security Admission](pod-security.md). q8s rejects
non-namespaced sysctls with 422, and rejects any `net.*` sysctl together with
`hostNetwork: true` or an IPC sysctl together with `hostIPC: true`. A single-container pod gets `Sysctl=<name>=<value>` lines; a
multi-container pod gets `PodmanArgs=--sysctl=<name>=<value>` on its `.pod`
unit, so the setting reaches the namespaces the containers share.

## Port semantics

| Mechanism | Effect | Quadlet output |
|---|---|---|
| `containerPort` | Internal only — reachable within the `q8s-{ns}` podman network via NetworkAlias | None |
| `hostPort` | Binds to the host | `PublishPort=hostPort:containerPort/proto` |
| `hostPort` + `hostIP` | Binds one interface (e.g. loopback only) | `PublishPort=hostIP:hostPort:containerPort/proto` |
| Deployment replicas | Addressed by cluster DNS name on the namespace network | None (no host publish) |
| Service `type: NodePort` | Binds `0.0.0.0:nodePort` on the single backing pod | `PublishPort=nodePort:targetPort/proto` |

A **ClusterIP** Service (the default) never binds a host port. Its name resolves to the ClusterIP through a synthetic aardvark-dns record, and nftables DNATs that address to the ready pods matching its selector and `targetPort` (see [Services](resources.md#services)). Its selector + `targetPort` still drive ingress backend resolution (one Traefik server per matching pod, by `<pod>.<ns>` DNS unless the pod declares a `hostPort`). Its ClusterIP is allocated from `serviceCIDR` and is immutable; `kubectl get svc` shows it (see [Service CIDR](#service-cidr)). For host reachability use `hostPort` or a `type: NodePort` Service.

A **NodePort** Service is a real host-level listener: q8s allocates a port in **30000–32767** (or honors an explicit in-range `spec.ports[].nodePort`) and publishes it on `0.0.0.0:nodePort → targetPort` on the Service's single backing pod. It is dumb L4 (protocol-blind, the same `podman -p` mechanism as `hostPort`), **not** load-balanced. Because one host socket can be bound by only one process, a NodePort has exactly one backing listener: for a Deployment only instance-0 carries it (extra replicas stay Ingress-reachable by DNS). For load-balanced multi-replica exposure use an Ingress. q8s rejects a NodePort whose number is out of range or already claimed, and rejects any Service whose port collides with a matching pod's `hostPort`, because those double-bind and can't work.

## Resource limits and cgroup delegation

q8s emits `PodmanArgs=--memory=N --memory-swap=-1` and `PodmanArgs=--cpus=N` in quadlet files when `resources.limits` are set. On cgroup v2, this requires the memory and cpu controllers to be delegated to the user session.

(Memory goes through `PodmanArgs` rather than the native quadlet `Memory=` key so it works on older podman whose quadlet generator rejects that key — same runtime effect, portable across versions.)

q8s detects whether these controllers are available at startup. If not, resource limits are **silently skipped** — the pod starts without limits rather than crashing.

To enable resource limits in rootless mode:

```sh
sudo mkdir -p /etc/systemd/system/user@.service.d
sudo tee /etc/systemd/system/user@.service.d/delegate.conf <<CONF
[Service]
Delegate=memory cpu pids
CONF
sudo systemctl daemon-reload
# re-login for the delegation to take effect
```

## GPU, shared memory and ulimits

`resources.limits["nvidia.com/gpu"]` with any value >= 1 emits `AddDevice=nvidia.com/gpu=all` for the first container. q8s does not try to count or allocate individual GPUs: podman resolves the CDI device name to every GPU the host exposes.

`resources.limits["amd.com/gpu"]` with any value >= 1 emits `AddDevice=/dev/kfd` and `AddDevice=/dev/dri`, so ROCm sees every AMD GPU on the host. No CDI spec is needed. To use one GPU, set `ROCR_VISIBLE_DEVICES` (or `HIP_VISIBLE_DEVICES`) in the container env. A rootless q8s user must be able to open `/dev/kfd` and `/dev/dri/renderD*` (a desktop session usually grants this through ACLs; otherwise add the user to the `render` and `video` groups).

An `emptyDir` volume with `medium: Memory` mounted at `/dev/shm` emits `ShmSize=<sizeLimit in bytes>` and no `Volume=` line for that mount. Without a `sizeLimit` it emits nothing. Other `emptyDir` volumes keep the normal named `Volume=` line.

A pod annotation, or a Deployment/Job/CronJob pod-template annotation, `q8s.io/ulimits` holds a comma separated list such as `memlock=-1:-1,nofile=65536`. Each item becomes one `Ulimit=` line. Items must look like `name=soft` or `name=soft:hard`, otherwise the resource is rejected.

## Health checks (probes)

Podman has one health check per container, so q8s maps the Kubernetes probes onto it:

1. `livenessProbe` when set. It drives restarts: the unit gets `HealthOnFailure=kill` and the container's `Restart=` policy (`Restart=always` for `RestartPolicy: Always`) brings it back, which is podman's documented restart pattern. Without `HealthOnFailure` podman only marks the container unhealthy and never restarts it.
2. Otherwise `readinessProbe`, rendered as a status-only check with no `HealthOnFailure`.
3. Otherwise no health check.

When both are set, liveness is rendered and readiness is not represented: podman cannot carry a second independent check, so `Ready` follows the liveness check. That combination is accepted rather than rejected.

Both handlers render the command in podman's JSON exec form, written verbatim as the `HealthCmd=` value (quadlet reads the array itself and passes it to podman's `--health-cmd`):

| Probe handler | Quadlet output |
|---|---|
| `exec` | `HealthCmd=[<command...>]` |
| `httpGet` | `HealthCmd=["sh","-c",<script>,"q8s-probe",<insecure>,<url>,<headers...>]` |

In every health command, a literal `$` is written as `$$` and a literal `%` as `%%`, so systemd does not expand variables or specifiers on the host before podman hands the command to the container.

- The array carries no `"CMD"` keyword. podman 5.4 mishandles a leading `"CMD"` (it keeps the whole JSON text as one string or re-splits the arguments on whitespace, so every check fails); without it podman 5.4 and 6 both store the array as `["CMD", <command...>]`. A one-element command is run through `/bin/sh` by podman (`CMD-SHELL`), so that image needs a shell.
- `exec` keeps argument boundaries: `["sh","-c","wget -qO- http://x"]` stays one argument list instead of being joined with spaces. An empty command is an error.
- `httpGet` runs a POSIX `sh` script inside the container that uses the first HTTP client the image provides: `curl`, else `wget`, else `python3`. Each `httpHeaders` entry is passed as a separate `Name: value` argument. `scheme: HTTPS` sets the insecure flag: curl gets `-k`, wget gets `--no-check-certificate`, and python3 uses an unverified SSL context (the probe does not verify certificates, matching Kubernetes' default). `127.0.0.1` is used unless `host` is set to an IP literal; a hostname is an error because q8s does not resolve names in a probe. An empty `path` becomes `/`. Header names must be HTTP tokens and values may not contain CR, LF or NUL. The image needs `/bin/sh`; if it has none of curl, wget or python3, the check fails with a clear message. Distroless images (no shell) cannot use an httpGet probe, so use an `exec` probe there. The script sets no timeout of its own; `HealthTimeout=` bounds the check. All variable data (URL, headers and the insecure flag) is passed as positional arguments, never spliced into the script text.
- `tcpSocket` and `grpc` are rejected (422 at the API) instead of being ignored; use an `exec` probe instead.
- A named httpGet port is resolved against the container's ports; an unknown name is an error.

Timing, with the Kubernetes defaults applied when a field is 0:

| Quadlet key | Kubernetes field | Default |
|---|---|---|
| `HealthInterval=` | `periodSeconds` | 10s |
| `HealthTimeout=` | `timeoutSeconds` | 1s |
| `HealthRetries=` | `failureThreshold` | 3 |
| `HealthStartPeriod=` | `initialDelaySeconds` | omitted when 0 |

A `startupProbe` becomes podman's startup health check: `HealthStartupCmd=` (same command rendering), `HealthStartupInterval=`, `HealthStartupTimeout=`, `HealthStartupRetries=` (from `failureThreshold`, default 3) and `HealthStartupSuccess=` (from `successThreshold`, default 1). Podman requires a main health check for it, so a `startupProbe` without a `livenessProbe` or `readinessProbe` is an error.

All of these rules are enforced at the API on Pod and Deployment create, update and patch (and on Job and CronJob create/patch, which render health checks too), so an unsupported probe returns 422 instead of being silently dropped.

## CronJob timer translation

| Cron expression | systemd OnCalendar= |
|---|---|
| `0 3 * * *` | `*-*-* 3:0:00` |
| `*/5 * * * *` | `*-*-* *:0/5:00` |
| `0 0 1 * *` | `*-*-1 0:0:00` |

## Testing

Run the smoke test suite against a running q8s instance:

```sh
pip install pyyaml
python3 tests/smoke/runner.py
```

Or the full e2e (starts its own server):

```sh
uv run e2e_test.py
```
