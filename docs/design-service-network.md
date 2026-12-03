# Design: Service network (ClusterIP, port translation, Service DNS)

Status: **accepted, being implemented (v0.17).** Builds on
[unit hooks](design-unit-hooks.md). Supersedes the unimplemented
[loopback addressing proposal](design-loopback-service-addressing.md).

## Problem

Today a Service is only a DNS alias: each matching pod gets the Service names
as podman `NetworkAlias`es, and `spec.clusterIP` is reported as `None`.

- `port` -> `targetPort` is not translated for pod-to-Service traffic:
  `http://svc` dials port 80 of the pod, whatever `targetPort` says.
- A pod started before its Service never gets the alias (aliases are fixed
  when the container starts), so the name does not resolve.
- No stable address: several replicas mean several A records.
- `spec.clusterIP` is `None`, which clients that read it cannot use.

Ingress/Traefik already resolve Services to backends correctly and are not
changed.

## Decision

Kubernetes' model, built from what podman already runs:

| piece | how |
|---|---|
| address | a **ClusterIP** per Service from a **service CIDR outside every podman subnet pool** |
| name | Service names resolve to the ClusterIP through **synthetic records in aardvark-dns**, the DNS podman already runs for each network |
| translation | **nftables DNAT in the kernel**, in q8s's own table, in the network namespace that holds the namespace bridges (rootless: podman's rootless netns; rootful: the host) |
| backends | the ready pods selected by the Service, at the pod's fixed `status.podIP`, `targetPort` resolved per pod (numeric or named) |
| application | q8s computes the whole ruleset and DNS records from the store and applies them atomically; on every relevant change, on start, from the sync loop, and from `hook post` of a pod |

Verified by prototype on a rootless host (2026-12-02): name -> ClusterIP via
an aardvark record, DNAT to `pod:8081`, HTTP 200 in ~4 ms, and hairpin (a
pod reaching its own Service) 200.

### Service CIDR

- Default `172.30.0.0/16`, configurable (`serviceCIDR` in config.json).
- podman's built-in pools are 10.89.0.0/16, 10.90.0.0/15, 10.92.0.0/14,
  10.96.0.0/11 and 10.128.0.0/9, so Kubernetes' usual 10.96.0.0/12 would
  collide with namespace networks. At start q8s refuses a service CIDR that
  overlaps a configured or built-in pool or an existing namespace network
  (`q8s doctor` reports it too).
- Allocation: `spec.clusterIP` unset or `""` on create -> next free address
  (the first address of the range is not used); a requested address inside
  the range is honoured if free (422 otherwise, Kubernetes message); outside
  the range -> 422. `None` stays headless (today's behaviour: DNS aliases
  only, no ClusterIP, no DNAT). Immutable on update (Kubernetes rule);
  released on delete. Persisted in the store with the Service.
- Existing Services in the store keep `None` until they are recreated or a
  migration assigns them an address on the first start of v0.17 (decision:
  **assign on start**, so `http://svc` keeps working for existing pods once
  the ruleset is in place; headless ones the user created explicitly cannot
  be told apart from migrated ones, so the store marks the ones q8s set to
  `None` itself).
- `type: ExternalName` is unchanged (Traefik only, admin only). NodePort
  keeps its current host publishing.

### DNS

- q8s keeps one record per Service in the aardvark config of the namespace
  network: `$XDG_RUNTIME_DIR/containers/networks/aardvark-dns/q8s-<ns>`
  (rootful: `/run/containers/networks/aardvark-dns/q8s-<ns>`), line
  `<64-char id> <clusterIP>  <svc>,<svc>.<ns>,<svc>.<ns>.svc,<svc>.<ns>.svc.cluster.local`,
  with a deterministic id derived from the Service UID, then `SIGHUP` to
  aardvark (`aardvark.pid` in the same directory).
- netavark rewrites only its own lines (by container id); the file disappears
  when the last container leaves the network, so q8s rewrites its lines
  whenever it applies the network state (hook post of a pod is the natural
  moment: the network exists again).
- The pod-level Service `NetworkAlias`es stay for headless Services only.
  For Services with a ClusterIP they are dropped (the name must resolve to
  the ClusterIP, not to pods). This changes pod rendering once.
- If the aardvark file format ever changes, q8s detects it (a written record
  that does not resolve in a check) and logs it; the fallback design is a
  holder container per Service.

### Data plane (nftables)

One table owned by q8s, replaced atomically on every apply (`nft -f -` with
`destroy table inet q8s` + `table inet q8s { ... }`):

- `prerouting` (nat, priority dstnat - 1): `ip daddr . <proto> dport` map to
  a per-Service chain; the chain picks a backend with `numgen random mod N`
  and `dnat ip to <podIP>:<targetPort>`. `podIP` is the fixed address q8s
  allocated for the pod when it was created (see
  [resources.md](resources.md#pod-ip-addresses)), not a podman-assigned
  address that changes when the container restarts. Endpoints still require
  the pod to be Ready, so a restart keeps the address while temporarily
  removing the backend. No backends: `reject` (TCP reset / ICMP port
  unreachable), like kube-proxy.
- `postrouting` (nat, priority srcnat - 1): `ct status dnat` + destination in
  a namespace subnet -> `masquerade`, so replies come back through the netns
  and hairpin works.
- In the rootless netns, `net.bridge.bridge-nf-call-iptables=0` (and ip6),
  so traffic between pods of one bridge is not run through netfilter at L2
  (with it on, hairpin needs `hairpin on` per veth). The sysctl is per netns;
  rootful it is left alone on the host (rootful uses the hairpin-per-veth
  path through hook post instead). Cost: a backend sees the gateway address
  as client for Service traffic (like kube-proxy masquerade-all); traffic
  that comes through Traefik keeps X-Forwarded-For.
- TCP and UDP. `sessionAffinity: ClientIP` is ignored in this step
  (documented).
- Applying: rootless `podman unshare --rootless-netns nft -f -`, rootful
  `nft -f -`. `nft` comes with netavark (package dependency); `q8s doctor`
  checks it. If the rootless netns does not exist yet (no container running)
  there is nothing to apply; the first `hook post` applies.

### When the state is applied

- Service create/update/delete, pod ready/not ready/deleted (endpoints), q8s
  start, and a periodic sync-loop pass (cheap: compute the ruleset, compare
  with the last applied text, apply only on change; re-apply when the
  rootless netns or the aardvark file was recreated).
- `hook post` of every pod unit: apply for that namespace (best effort), so a
  pod that starts (or a netns that was recreated) gets working Services
  without waiting for the sync loop.
- One applier at a time (mutex); applies are idempotent.

## Not in this step

Cross-namespace Service access (namespace networks are isolated by
netavark), IPv6 ClusterIPs, `externalIPs`, `loadBalancerIP`, topology,
`sessionAffinity`. Network policies.

## Rollout

1. ClusterIP allocation, config, validation, API, doctor (no data plane yet;
   `clusterIP` is reported).
2. Data plane: ruleset rendering from the store, applier, DNS records,
   sysctl, sync loop + hook post integration, alias change.
3. e2e: `http://svc` with port != targetPort, a pod started before its
   Service, replicas, hairpin, endpoint change on pod delete, q8s restart,
   netns recreation.
