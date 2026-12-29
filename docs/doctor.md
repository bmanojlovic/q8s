# q8s doctor

`q8s doctor` is a read-only host capability report. It answers one question for
the operator: what does this machine give my workloads, and what does it not?

The command never writes a host file, starts a container, runs `podman run`,
or changes a setting. The feature checks write their sample units only to
private temp dirs and remove them again. The only external commands it runs
are `podman version`,
`podman info`, `podman volume ls` (for the orphaned volumes check),
`podman network ls` and `podman network inspect` (for the orphaned networks,
namespace network DNS and Service CIDR checks), `nft --version`,
`/usr/sbin/nft --version` and
(rootless only) `podman unshare --rootless-netns nft --version`, `systemctl`
(rootful only, for firewalld state), (rootless only) `loginctl` through
`install.LingerEnabled`, and the installed quadlet generator in dry-run mode
for the feature checks. Everything else is a read of an existing file or
directory, a `statfs` call, or the `serviceCIDR` and `devices` keys in
`<data dir>/config.json`.
The orphaned volumes, networks, env-file and hostNetwork Service proxy checks
read `<data dir>/store.json` read-only: they take no lock and write nothing, so
they are safe while `q8s serve` is running. The hostNetwork check also reads
`/proc/sys/net/ipv4/ip_unprivileged_port_start`.

```sh
q8s doctor          # human report
q8s doctor --json   # the same Report as indented JSON
q8s doctor -h       # usage
```

The process exit code is `0` when every check is ok or informational, `1` when
any check warns, and `2` when any check fails. An unknown flag prints usage on
stderr and exits 2.

## Reading the output

Every check prints a status, a stable id, and the facts that were found:

- `[ok]` means the capability is present and workloads keep the benefit.
- `[info]` means the check is informational, not a problem.
- `[warn]` means workloads keep running but lose a protection or a feature.
- `[fail]` means q8s cannot work correctly until this is fixed.

`gain:` lines appear only for ok checks. `lose:` and `fix:` lines appear only
for warn and fail checks. The fix is an exact command (or commands) to copy.

## Example

```text
$ q8s doctor
q8s doctor: rootful, podman 5.8.2, kernel 6.12.0-160100.8-default

[ok]   podman        podman 5.8.2
       gain: q8s can run workloads
[info] kernel        6.12.0-160100.8-default
[warn] userns        no 'containers' entry in /etc/subuid, /etc/subgid
       lose: container uids are host uids: root in a container is real host root, and two containers using the same uid share an identity
       fix:  q8s serve adds it on its next start (or by hand: echo containers:2147483647:2147483648 >> /etc/subuid && echo containers:2147483647:2147483648 >> /etc/subgid)
[ok]   idmap         /var/lib/containers/storage=xfs, /etc/q8s=xfs, /run/q8s=tmpfs, /etc/q8s/traefik=tmpfs
       gain: volumes keep their host owners inside a user namespace, no chown needed
[ok]   cgroups       cpu, memory and pids are delegated
       gain: resources.limits are enforced
[ok]   network       published ports use kernel NAT; client IPs are preserved
       gain: published ports use kernel NAT; client IPs are preserved
[ok]   service-cidr  172.30.0.0/16 has no overlap with podman subnet pools or namespace networks
       gain: ClusterIPs are outside every podman network address
[ok]   nft           nftables v1.0.9
       gain: Service rules can be applied to the kernel
[ok]   certificates  SANs: DNS:localhost, DNS:q8s, IP:127.0.0.1; expires 2027-08-01T12:00:00Z
       gain: the q8s API certificate is trusted until 2027-08-01
[ok]   traefik-dir   /etc/q8s/traefik is writable
       gain: Ingress changes can be written immediately
[ok]   disk          /etc/q8s: 42.1 GiB free, need 100.0 MiB
       gain: q8s can persist changes

summary
  isolation     host uids (weak)
  limits        enforced
  networking    published ports use kernel NAT; client IPs are preserved
  persistence   systemd system units, start at boot
  certificates  valid until 2027-08-01
```

## The checks

### `podman`

Runs `podman version --format {{.Client.Version}}`. Podman 5 or newer is
required because q8s writes Quadlet `[Pod]` units and keys that older podman
does not understand. Missing or too old is a fail: nothing can run.

### `kernel`

Reports the uname release, for example `6.12.0-160100.8-default`. The major
and minor numbers are parsed for the idmap check, so distribution suffixes are
tolerated. This check is always informational.

### `userns`

Decides whether pods can get their own user namespace
(`UserNS=auto:size=65536`, or the size from the `q8s.io/userns-size`
annotation), which needs a subordinate uid and gid range.

Rootful: looks for a `containers` entry in both `/etc/subuid` and
`/etc/subgid` with at least 65536 ids. With it, root inside a container is an
unprivileged uid on the host and each pod gets a separate range. Without it,
container uids are host uids, so root in a container is real host root and two
containers sharing a uid share an identity. Rootful `q8s serve` adds the
`containers` range itself on its next start, so the fix says that and also
shows the equivalent manual command. Too small a range gets a fix that replaces
those lines (`containers` is not a login user, so `usermod` cannot change it).

Rootless: looks for the current login name or numeric uid in both files. It is
a fail when missing, because rootless podman cannot run images that need more
than one uid. The fix uses `usermod --add-subuids` and `--add-subgids`.

### `idmap`

Only meaningful for rootful pods that use a user namespace. Rootless reports
`info`, because rootless containers already live in a user namespace.

Rootful checks the filesystem of podman's storage root (`podman info --format
{{.Store.GraphRoot}}`, falling back to `/var/lib/containers/storage`), the q8s
data directory, the q8s config directory (its parent when it does not exist
yet), and the Traefik directory when it already exists.

Kernel support:

| filesystem | idmap support |
| --- | --- |
| ext4, xfs, btrfs | kernel 5.12 or newer |
| tmpfs | kernel 6.3 or newer |
| overlay, zfs, nfs, other | not supported |

When every path is supported, volumes keep their host owners inside a user
namespace and no chown is needed. Otherwise volumes on the unsupported paths
cannot be idmapped and would be unreadable under a user namespace.

### `linger`

Rootless only; rootful does not emit this check because system units already
start at boot and survive logout.

`loginctl` decides whether the user manager keeps running after the last
session ends. Disabled linger is a warn: workloads stop at logout and do not
start at boot. The fix is `sudo loginctl enable-linger <user>`. If `loginctl`
cannot be read, the check is informational and says so.

### `cgroups`

Rootless reads
`/sys/fs/cgroup/user.slice/user-<uid>.slice/user@<uid>.service/cgroup.controllers`.
Rootful reads `/sys/fs/cgroup/cgroup.controllers`.

When `cpu`, `memory`, and `pids` are available, `resources.limits` are
enforced. A missing controller is a warn: the limit is written to the unit but
not enforced. The rootless fix is a systemd drop-in at
`/etc/systemd/system/user@.service.d/delegate.conf`:

```ini
[Service]
Delegate=cpu cpuset io memory pids
```

followed by `systemctl daemon-reload`. If the controllers file cannot be read,
the check warns that cgroup v2 was not detected.

### `network`

Rootless asks podman for `{{.Host.RootlessNetworkCmd}}` (for example `pasta` or
`slirp4netns`) and reports it as information. Published ports (`hostPort`) go
through that command in user space, which adds latency. Ingress through the
socket-activated Traefik pod still uses the kernel path.

Rootful is ok: published ports use kernel NAT and client IPs are preserved.

### `service-cidr`

Reads `serviceCIDR` from `<data dir>/config.json` (default `172.30.0.0/16`
when the file or the key is absent) and checks it against podman's subnet
pools and the subnets of the existing q8s namespace networks. An overlap is a
fail: `q8s serve` refuses to start with the same range, because a ClusterIP
inside a podman or namespace network range would collide with a pod address.
The fix is to set a free IPv4 range in `config.json` and restart q8s. Only
IPv4 is accepted; an IPv6 value is a fail. If podman cannot list its networks,
the pool check still runs and the detail says that the namespace networks were
not inspected.

See the [Service network design](design-service-network.md) for how the
ClusterIP is allocated and routed.

### `nft`

Runs `nft --version`, then `/usr/sbin/nft --version` for a shell without
sbin on PATH. Rootless hosts also try
`podman unshare --rootless-netns nft --version`, because the Service rules
are applied inside the rootless network namespace. Missing is a fail: the
Service network data plane cannot install its nftables rules without it. The command usually comes with the netavark package that podman already
needs.

### `hostnetwork-proxy`

Rootless only. Rootful binds Service proxy ports as root, so the check is not
emitted there.

Reads `/proc/sys/net/ipv4/ip_unprivileged_port_start` and the stored Services
and hostNetwork `ClusterFirstWithHostNet` pods (including Deployment
instances). When a TCP Service port in such a namespace is below the limit,
q8s cannot bind the host listener in `127.53.A.B`, so the rootless hostNetwork
pod cannot reach that Service by name. The check is a warn that names the
Service ports and gives both fixes: the running `sysctl
net.ipv4.ip_unprivileged_port_start=<lowest port>` and a
`/etc/sysctl.d/99-q8s-hostnetwork.conf` file with the same setting. UDP ports
are skipped because they are not proxied in this step.

When no hostNetwork pod needs a Service, or every needed port is at or above
the limit, the check is ok. A missing `/proc` file or an unreadable store makes
it informational instead of a false warning.

### `firewall-reload`

Rootful only. Rootless bridge networks live inside the rootless network
namespace, not in the host firewall, so this check is not emitted there.

It first asks `systemctl is-active firewalld.service`. If firewalld is not
active, the check is ok (`firewalld is not active`), because there is no
runtime firewall state to lose.

When firewalld is active, it asks for
`systemctl is-active netavark-firewalld-reload.service`. An active reload
service is ok: pod networking survives `firewall-cmd --reload`.

A firewalld reload drops netavark's runtime bridge rules. If the reload unit is
installed but not active, the check warns that pod networking breaks on
`firewall-cmd --reload` and that pods lose bridge networking and DNS until
`podman network reload --all` is run. The fix is
`sudo systemctl enable --now netavark-firewalld-reload.service`.

If `systemctl list-unit-files --no-legend netavark-firewalld-reload.service`
shows no line for the unit, it is not installed at all. That is also a warn,
and the fix says to run `podman network reload --all` after every
`firewall-cmd --reload`. Rootful `q8s install` enables the unit when it is
present.

If `systemctl` cannot answer at all, the check is informational and reports
`unknown`.

### `certificates`

Parses `<data dir>/certs/server.crt` and lists the certificate SANs and the
NotAfter time as RFC3339. Missing means q8s is not installed. Expired is a
fail. Expiring within 30 days is a warn. Both point at `q8s install`, which
re-issues the server certificate from the existing CA.

### `traefik-dir`

The Traefik dynamic configuration directory is `<data dir>/traefik`. It is
created on the first Ingress, so a missing directory is only informational
(`no Ingress written yet`). If it exists but is not writable, Ingress changes
cannot be written and the check fails.

### `disk`

Reports free space on the data directory and on the Quadlet directory when it
is a different filesystem, with the threshold q8s requires:
`min(100 MiB, 5% of the filesystem size)`. It uses `DiskFree` from the API
server's write guard, so the report and the guard cannot disagree. The guard
also checks the systemd, ConfigMap and Traefik directories; the doctor check
covers the two that hold persistent state.

No path to check, or `statfs` unavailable, is informational. Free space below
the threshold is a warn: `POST`, `PUT` and `PATCH` answer 507 and the node
reports `DiskPressure`, while running containers keep running. The fix names
the low paths. Otherwise the check is ok.

### `volumes`

Reports Podman volumes that no stored object uses anymore. It never deletes
anything; the `fix:` lines are the `podman volume rm <name>` commands an
administrator can run after checking the data is no longer needed.

It reads `<data dir>/store.json` read-only and computes the expected volume
names from the stored Pods, Deployments, Jobs, CronJobs and PVCs. A
`q8s_<namespace>_<owner>_<volume>` volume that no stored emptyDir produces is
an orphan of a deleted workload. A Deployment replica's emptyDir uses
`q8s_<namespace>_<deployment>_<replica-index>_<volume>`; an older
`q8s_<namespace>_<deployment>_<volume>` volume is therefore reported as an
orphan of the shared-volume scheme before replicas got their own emptyDir. A
volume carrying the label
`app.kubernetes.io/managed-by=q8s` that is not the volume of a stored PVC is
the data of a deleted PVC (PVC data is never deleted automatically). A volume
whose name equals the plain volume name of an emptyDir in a stored workload
and has no managed-by label is a legacy emptyDir name from before v0.11.1.

A stored emptyDir or PVC volume is never reported, and neither is a volume
without the `q8s_` prefix, without the label, and without a stored legacy
emptyDir name. The expected PVC set includes the claim's `spec.volumeName`
(now `{namespace}_{claim}_{uid8}` for new claims) plus the previous
`{namespace}_{claim}` and legacy `{namespace}-{claim}` names, so a claim
created before a naming change is not reported as a deleted PVC. When the
store cannot be read (for example because q8s is not
installed or `q8s serve` has not created it yet), the check is informational
and says `skipped: <reason>`. The podman call goes through the same Env
command runner as the other checks, so the check is unit-tested without a
real podman.

### `hook-binary`

Every q8s container unit calls back into the q8s binary for
`ExecStartPre=<binary> hook pre` and `ExecStartPost=<binary> hook post`. A
container with a lifecycle hook adds `ExecStartPost=<binary> hook poststart`
and, for preStop, `ExecStop=-<binary> hook prestop`. This check reads the
`.container` files in the quadlet directory that carry the q8s managed-by
label, extracts that binary path from all of those lines and reports the units
whose path no longer exists, for example after the binary was moved or deleted.
A missing binary fails every start of those units, so the check warns with the
path and the unit file names; the fix is `q8s install`. It only reads local
files and runs no command.

### `legacy-names`

Report only: it lists quadlet and systemd files, and q8s-labeled Podman
containers, that still use a pre-upgrade generated name for a stored object.
It never removes anything; the `fix:` lines are the exact `systemctl stop` /
`reset-failed`, `rm -f` and `podman rm -f` commands an administrator can run
when ready. A legacy PVC's `{namespace}-{claim}.volume` file and
`{namespace}-{claim}-volume.service` are included, but its Podman volume is
not. A host with only current-format names reports ok.

### `devices`

Emitted only when `<data dir>/config.json` has a non-empty `devices` map. For
every configured extended resource it checks the host path:

- the path exists
- it is a character device
- the q8s user can open it read-write (`access(2)` with `R_OK|W_OK`)

A missing path, a non-character device or missing read-write access is a warn.
Rootless podman passes a device through only when the user can access it, so
the fix names the existing device and suggests the `dialout` group or a udev
rule. When every device is usable the check is ok and lists them. An
unreadable `config.json` is a warn, and JSON that cannot be parsed is a fail.
The check reads no other key and runs no command.

### Feature support (`feature-*`)

The feature checks answer a narrower question than the rest of the report:
does the installed podman quadlet generator accept the unit files q8s
actually renders? They exist because q8s has one rendering for every podman
version. When a key is valid on a newer podman but rejected by an older
generator, the generator emits no service at all, and the pod can sit in
`Init:0/1` without an obvious error.

Each check builds a small hand-written Kubernetes object in memory, renders
it with the same functions the server uses (`quadlet.PodUnits`,
`quadlet.Container`, `quadlet.JobUnits`, `quadlet.Volume`,
`quadlet.NetworkWithDNS`, and so on), writes the resulting unit files to a
private temp dir, and runs the installed generator there. The temp dir also
receives every `.network` and `.volume` file the sample references, so the
generator sees a self-contained set of units. The namespace is `q8s-doctor`
so the sample names cannot collide with real workloads. The temp dir is
removed afterwards.

The generator is run as `<binary> -dryrun` with `QUADLET_UNIT_DIRS` pointing
at exactly that temp dir. Rootless also passes `-user`. The binary is
`/usr/libexec/podman/quadlet`, falling back to
`/usr/lib/systemd/system-generators/podman-system-generator` (rootful) or
`/usr/lib/systemd/user-generators/podman-user-generator` (rootless). Dry-run
mode prints the units it would generate and writes nothing to the quadlet
directory or systemd. The checks need no running q8s server, root, network
access, or image pull.

One sample per feature is tested. The ids are:

- `feature-pod-init`: a Deployment-style pod with an init container and two
  app containers, including the pod exit policy and pod labels.
- `feature-pod-sidecar`: a pod with a native sidecar (an init container with
  `restartPolicy: Always`).
- `feature-container`: a single container with environment variables,
  command and args, cpu and memory limits, `imagePullPolicy`, and a
  published port.
- `feature-probes`: exec liveness, httpGet readiness, and a startup probe.
- `feature-lifecycle`: preStop and postStart hooks, which render as
  `ExecStop=` and `ExecStartPost=` lines.
- `feature-capabilities`: capabilities add and drop.
- `feature-security`: privileged, runAsUser, runAsGroup, and the pod's
  fsGroup and supplementalGroups, plus the other `securityContext` fields the
  sample carries so a future rendering change is checked too.
- `feature-userns`: `UserNS=auto` on a pod. Emitted only on a rootful host
  with the `containers` subordinate id range; skipped silently otherwise.
- `feature-sysctls`: a safe namespaced sysctl.
- `feature-host-network`: a hostNetwork pod, including `Network=host` and
  `--uts=host`.
- `feature-devices`: a configured host device (`/dev/null`), the
  `nvidia.com/gpu` CDI device, and the AMD GPU devices `/dev/kfd` and
  `/dev/dri`.
- `feature-volumes`: a PVC-backed `.volume`, ConfigMap, Secret and emptyDir
  mounts, and a subPath.
- `feature-shm-ulimits`: an emptyDir with `medium: Memory` at `/dev/shm` with
  a `sizeLimit`, and the `q8s.io/ulimits` annotation.
- `feature-job`: `JobUnits` for a Job with an init container.
- `feature-network`: the namespace `.network` file with DNS servers.

When the generator accepts a sample the check is `ok` and its detail says so.
When it rejects one, that check is `fail`, its detail contains the
generator's own error line (for example
`converting "q8s-doctor_pod-init.pod": unsupported key 'ExitPolicy' in group 'Pod' in ...`),
and the loss says the affected pods get no generated service. The fix is to
upgrade podman, or to report the failure to q8s together with the podman
version. Pinning q8s to an older rendering is not the answer: the same unit
files are used on every podman version.

If no generator binary is found, exactly one informational check with the
id `features` is emitted and no per-feature checks run.

### `networks`

Reports Podman networks that carry the label
`app.kubernetes.io/managed-by=q8s` but no longer belong to a stored
namespace. It never deletes anything; the `fix:` lines are the
`podman network rm <name>` commands an administrator can run.

The check runs `podman network ls --filter
label=app.kubernetes.io/managed-by=q8s --format json`, falling back to
`--format {{.Name}}` when JSON is unavailable, so a network q8s does not own
is never reported. It reads `<data dir>/store.json` read-only and treats
`q8s-<namespace>` as expected for every stored namespace. Any other labeled
network, for example `q8s-gone` after its namespace was deleted, is an
orphan.

A stale network keeps its subnet, and a namespace created later with the same
name silently reuses it. The fix prints `podman network rm <name>` for each
orphan and, for a `q8s-<namespace>` network, the commands that clear its
leftover unit. Rootless uses
`systemctl --user stop q8s-<namespace>-network.service` and
`systemctl --user reset-failed q8s-<namespace>-network.service`; rootful uses
the same commands without `--user`.

When the store cannot be read, the check is informational and says
`skipped: <reason>`. When podman is unavailable, it is also informational
(`skipped: podman network ls: <reason>`). Otherwise no orphan is ok and at
least one orphan is a warn.

### `network-dns`

Rootless only. Lists the networks labeled
`app.kubernetes.io/managed-by=q8s` and inspects each one. A network with no
`network_dns_servers` entry warns. Without an upstream server aardvark-dns
uses the host's `/etc/resolv.conf`, and a local resolver there (`127.0.0.1`,
systemd-resolved `127.0.0.53`, dnsmasq) is the rootless network namespace's
own loopback. Service and pod names still resolve, but every external lookup
from a pod times out.

The fix is `podman network update --dns-add 169.254.1.1 q8s-<namespace>` for
each affected network. That is podman's default pasta `--dns-forward`
address; `q8s serve` adds it to existing networks on startup, so a q8s restart
applies it automatically. A network that already has a DNS server is ok. When
podman cannot list or inspect the networks, the check is informational and
says `skipped: <reason>`. Rootful mode does not run this check because
aardvark-dns runs in the host network namespace there.

### `aardvark-dns`

Rootless only. A rootless network namespace can be recreated (all containers
stopped, pasta exits, a new pasta and netns come up) while an aardvark-dns
process from the old namespace survives. netavark then sees the old pid alive
and starts no new aardvark-dns, so Service names on q8s bridge networks do not
resolve.

The check reads
`/run/user/<uid>/containers/networks/rootless-netns/rootless-netns-conn.pid`
and
`/run/user/<uid>/containers/networks/aardvark-dns/aardvark.pid`, then compares
the process start times from `/proc/<pid>/stat`. An aardvark-dns that is gone,
was replaced by another program with the same pid, or started before the
current pasta is a warn. No netns, no aardvark pid file, or an aardvark-dns
that started with or after the current pasta is ok.

`q8s serve` replaces a stale process on its next sync pass. By hand, kill the
reported pid and restart one q8s pod unit so netavark starts a fresh
aardvark-dns in the current netns. Never run `podman network reload`.

## Summary

The five summary lines are always present and are derived from the checks:

- `isolation`: rootful: own uid range per pod, or host uids (weak); rootless:
  the user's subordinate range, shared by all pods (container root is not host root).
- `limits`: enforced, or the list of controllers that are not enforced.
- `networking`: kernel NAT, or the rootless network command with its latency.
- `persistence`: linger state in rootless mode; system units in rootful mode.
- `certificates`: the NotAfter date, `expired`, or `missing`.

## JSON output

`q8s doctor --json` prints the `Report` with `mode`, `podman`, `kernel`,
`checks`, and `summary`. Each check has `id`, `title`, `status`, `detail`, and
optional `gain`, `loss`, and `fix` fields. The ids are stable and safe to match
in scripts:

`podman`, `kernel`, `userns`, `idmap`, `linger` (rootless only), `cgroups`,
`network`, `firewall-reload` (rootful only), `certificates`, `traefik-dir`,
`disk`, `volumes`, `devices` (only when devices are configured), `networks`,
`env-files`, and the feature checks: `feature-pod-init`,
`feature-pod-sidecar`, `feature-container`, `feature-probes`,
`feature-lifecycle`, `feature-capabilities`, `feature-security`,
`feature-userns` (rootful only, when user namespaces are available),
`feature-sysctls`, `feature-host-network`, `feature-devices`,
`feature-volumes`, `feature-shm-ulimits`, `feature-job`, `feature-network`.
When the generator is not found, the only feature id is `features`.

### `env-files`

Reports Secret-derived EnvironmentFiles below `<secret dir>/<namespace>/_env`
that no stored Pod, Deployment replica, Job or CronJob owns anymore. It never
deletes anything; each `fix:` line is the `rm <path>` command an administrator
can run. The expected names are built with the same helpers the server uses
for pod, Job and CronJob env files, and a Deployment replica is expected for
every index up to `spec.replicas`. A file left by a deleted workload still
holds that workload's Secret values, so it is reported even though nothing
reads it.
