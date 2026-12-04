# Design: unit hooks (`q8s hook pre|post|prestop|poststart`)

Status: **accepted, being implemented (v0.16).**

## Problem

Some work must happen on the host right before or right after a q8s unit
starts, and it depends on q8s state:

- creating a `subPath` directory inside a named volume before the container
  mounts it (today an `ExecStartPre=/bin/sh -c '... podman unshare mkdir'`
  with the path interpolated into a shell command);
- later: installing the Service network rules (nftables DNAT) for a pod, or
  setting the hairpin flag on a pod's veth once it exists.

Writing each of these as shell into the unit has three costs: shell quoting
and injection risk for every value taken from a manifest; separate rootless
and rootful logic in unit text; and every new feature changes the rendered
bytes of every unit, so every upgrade restarts every pod.

## Decision

Every q8s-generated service unit gets two fixed lines:

    ExecStartPre=<q8s binary> hook pre
    ExecStartPost=<q8s binary> hook post

The helper carries **no arguments from the manifest**. It connects to a unix
socket of the running q8s server, which identifies the caller and does (or
tells the helper to do) whatever that unit needs. This is the same trick as
the ServiceAccount credential plugin: the caller is identified by the kernel,
not by anything it says.

Once the lines exist, adding a new pre/post action is a server change only:
the rendered unit bytes stay the same, so later upgrades do not restart pods.

## Identification

1. The hook socket is `$XDG_RUNTIME_DIR/q8s/hook.sock` (rootless) or
   `/run/q8s/hook.sock` (rootful), mode 0600, owned by the q8s user. It is
   **not** the workload (ServiceAccount) socket: that one is mounted into
   containers, and a container must never be able to trigger host actions.
2. The server reads `SO_PEERCRED` and takes the peer pid's cgroup from
   `/proc/<pid>/cgroup`. `ExecStartPre`/`ExecStartPost` processes run in the
   unit's own cgroup, so the last path element is the unit name, e.g.
   `.../app.slice/demo_web-0.service`.
3. A caller whose cgroup contains a `libpod-` scope (a process inside a
   container) is refused.
4. The unit name must be one q8s generated (it maps back to a Pod, Deployment
   instance, Job or CronJob through `internal/names`, and the unit file in the
   quadlet directory carries the managed-by label). Anything else is refused.

## Protocol

One request per connection, line based, like the workload socket:

    -> HOOK pre\n          (or post, prestop, poststart)
    <- OK\n                 action done, exit 0
    <- FAIL <reason>\n      exit 1, reason on stderr (journal)

The helper waits at most 30 s for `pre` and `post`, two minutes for
`poststart`, and for `prestop` it sets no fixed client deadline: the server
bounds the hook by the pod's `terminationGracePeriodSeconds` and systemd's
`TimeoutStopSec` (grace plus 15 seconds) ends the helper.

## Failure semantics

- The hook socket is socket activated (`q8s-hook.socket`), so connecting
  starts q8s when it is not running (boot, crash): units no longer race
  q8s's startup.
- Actions are **required** or **best effort**. A required action that fails
  (a subPath directory that cannot be created) fails the start; systemd's
  `Restart=` retries it, as it would retry a failing container. A best-effort
  action (later: hairpin) only logs.
- If q8s cannot be reached at all within the timeout, `hook pre` fails (the
  unit's required actions are unknown).
- `hook post` never fails the unit: any error (unreachable, refused, failed
  action) is a journal warning and exit 0. An `ExecStartPost=` failure would
  fail an already running unit and push it toward systemd's start limit.
- `hook prestop` also warns and exits 0: a failed preStop hook does not stop
  the termination in Kubernetes either.
- `hook poststart` exits 1 on FAIL. Its `ExecStartPost=` failure fails the
  start, systemd stops the unit and the normal restart policy and crash-loop
  backoff apply, which matches Kubernetes killing a container whose postStart
  hook failed. A failing postStart records a `FailedPostStartHook` Warning
  event; a failing preStop records `FailedPreStopHook`.
- `ExecStartPre=`/`ExecStartPost=` of a unit with `Delegate=yes` (podman's
  quadlet units) run in the `<unit>/.control` sub-cgroup; the unit is the
  element above it.
- Units get one `ExecStartPre`/`ExecStartPost` pair; the hook socket is its
  own socket unit, `q8s-hook.socket` (`FileDescriptorName=hook`,
  `SocketMode=0600`), pulled in by `q8s.socket` (`Wants=`) and bound to it
  (`BindsTo=`, `After=`): it is never up without `q8s.socket`, so it never
  takes the hook path from a `q8s serve` running outside systemd, because systemd gives one name and one mode to all streams
  of a socket unit.
- A unit with nothing to do gets `OK` immediately; the cost is one exec of
  the q8s binary and one round trip (tens of milliseconds).

## Rendering

- The binary path is absolute and resolved at render time
  (`os.Executable()`, symlinks resolved): `~/.local/bin/q8s` rootless,
  `/usr/local/bin/q8s` rootful. `q8s doctor` reports units whose hook binary
  path no longer exists.
- Lines go into every `[Service]` section q8s writes for containers: single
  container Pods and Deployment instances, pod-shape member containers,
  init containers and native sidecars, Jobs and CronJob runs. The `.pod`
  units do not need them in this step.
- A container with `lifecycle.preStop` additionally gets
  `ExecStop=-<q8s> hook prestop` and `TimeoutStopSec=` (the pod's grace period
  plus 15 seconds) in `[Service]`. Quadlet appends its generated
  `ExecStop=podman rm` after the section q8s writes, and systemd runs ExecStop
  lines in order, so the hook sees a running container. A container with
  `lifecycle.postStart` gets `ExecStartPost=<q8s> hook poststart` after the
  fixed post hook. Containers without lifecycle render exactly as before.
- The first release with hooks changes every unit once (one restart of every
  pod on upgrade, accepted).

## First action: subPath directories

The `ExecStartPre=/bin/sh -c '...'` lines for named-volume subPaths are
removed. `hook pre` for a unit with named-volume subPath mounts creates the
directories (volume create if missing, mountpoint lookup, `mkdir -p`, via
`podman unshare` when rootless). The strict subPath character check stays
(it is still a path), but no value reaches a shell any more.

## Later actions (Service network, v0.17)

- `hook post` of a pod: (re)apply the namespace's Service DNAT rules in the
  rootless netns once the pod has its address, best effort, with the sync
  loop as the safety net.
- Anything else that needs host work at unit start goes here instead of into
  unit text.
