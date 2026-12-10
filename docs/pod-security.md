# Pod Security Admission

q8s follows Kubernetes Pod Security Admission (PSA). Namespace labels choose a
[Pod Security Standard](https://kubernetes.io/docs/concepts/security/pod-security-standards/)
level for the pods of that namespace. The checks themselves come from the
upstream `k8s.io/pod-security-admission` library (`policy.DefaultChecks`), so a
pod is judged exactly like a kube-apiserver of the same Kubernetes version
would judge it.

This replaces the earlier q8s-specific rule that made every host access field
administrator-only plus a virtual RBAC permission for `hostNetwork`. That
permission (`use hostnetworks.q8s.io`) no longer exists: a `hostNetwork` pod is
forbidden by the `baseline` level, and an administrator can allow it by
labelling the namespace `privileged` (as in Kubernetes).

## Namespace labels

| Label | Values |
|---|---|
| `pod-security.kubernetes.io/enforce` | `privileged`, `baseline`, `restricted` |
| `pod-security.kubernetes.io/enforce-version` | `latest`, `v1.N` |
| `pod-security.kubernetes.io/warn` | `privileged`, `baseline`, `restricted` |
| `pod-security.kubernetes.io/warn-version` | `latest`, `v1.N` |
| `pod-security.kubernetes.io/audit` | `privileged`, `baseline`, `restricted` |
| `pod-security.kubernetes.io/audit-version` | `latest`, `v1.N` |

All six labels are optional. A Namespace create, update, patch or server-side
apply validates them; a bad level answers 422 Invalid with the kube-apiserver
message, for example:

```text
Namespace "demo" is invalid: metadata.labels[pod-security.kubernetes.io/enforce]: Invalid value: "strict": must be one of privileged, baseline, restricted
```

`enforce` refuses a violating pod write. The response is 403 Forbidden with the
kube-apiserver message:

```text
pods "demo-app" is forbidden: violates PodSecurity "baseline:latest": host namespaces (hostNetwork=true)
```

`warn` lets the write through and returns one HTTP `Warning: 299 - "would
violate PodSecurity ..."` header per violating level; `kubectl` prints it.

Changing the effective enforce level of a namespace is also checked against
the pods that already exist: the namespace write returns Warning headers that
name up to 10 of them, in the kube-apiserver format. Tightening a namespace
level never stops a running pod.

## Defaults and the install flag

A namespace without a label, and a namespace that does not exist as an object,
uses the cluster defaults. A missing `-version` label means `latest`.

The defaults are `baseline` for enforce and `privileged` (no checks) for warn
and audit, the same split as the Kubernetes AdmissionConfiguration defaults
with a stricter enforce. A namespace that sets only the enforce label gets
warn raised to that level (upstream behaviour), and a namespace labelled
`privileged` is not warned about the baseline default. `q8s install` sets the
enforce default:

```sh
q8s install --pod-security-default=restricted
```

The same values can be written to `config.json` in the data directory, for
example:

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

An unset enforce level defaults to `baseline`, an unset `warn` or `audit`
level to `privileged`, and an unset version to `latest`. An invalid level or version
is refused with a clear message when the configuration is loaded, so the
server does not start with a value it cannot evaluate.

## Administrators are exempt (deviation)

Kubernetes exempts PSA by user name, runtime class and namespace. q8s exempts
its administrators instead: a caller that `Server.isAdministrator` accepts
(the `system:masters` and `q8s-user` groups, or a subject bound to
`cluster-admin` by a ClusterRoleBinding) bypasses pod security completely.
When authentication is disabled every caller is an administrator, and an
impersonated request uses the impersonated identity, as everywhere else in
q8s.

An exempt request gets no 403 and, as in Kubernetes, no Warning headers.

## Audit goes to the journal (deviation)

Kubernetes writes the audit result into the API server's audit log as an
annotation. q8s has no audit log. Every violation of an `audit` level is
written as one `log.Printf` line to the journal (the q8s server's stderr)
instead:

```text
pod security audit: Pod demo/demo-app by "alice" would violate PodSecurity "baseline:latest": host namespaces (hostNetwork=true)
```

Administrators are exempt, so their requests write no audit line.

## q8s-only host access is privileged-only

A few q8s fields and annotations give the host access that Kubernetes does not
have, so the Pod Security Standards cannot check them. They are allowed only at
the `privileged` enforce level (or for an administrator), and they are reported
after the PSS reasons in the same 403 message:

- `q8s.io/attach-all-networks: "true"`: joins the pod to every namespace
  network, crossing the namespace isolation the per-namespace networks provide.
- `spec.hostUsers: true`: q8s runs pods in a user namespace by default;
  `hostUsers: true` switches that off and keeps the host user namespace.
  Baseline does not forbid it, q8s does below `privileged`.
- a volume that references a PersistentVolumeClaim whose resolved storage
  class is `hostpath`: the claim is a bind mount of a host directory. A claim
  that does not exist is not a violation here.
- a container (or init container) that requests one of the host devices from
  the `devices` map in `config.json`, in `resources.limits` or
  `resources.requests`: the container gets the host device node.

Everything the Pod Security Standards do cover (privileged containers,
capabilities, hostPath volumes, host namespaces, host ports, sysctls, seccomp,
and so on) is reported by the library, not by q8s.

A non-administrator who writes a Pod that violates the enforce level gets 403.
The check runs on create, update, patch and server-side apply, on the
resulting object, so a patch that only changes an image still fails while the
pod keeps a host access field. A dry-run request is checked the same way.

## Workloads

Kubernetes does not enforce PSA on a Deployment, DaemonSet, Job or CronJob. It
warns about the pod template, stores the object, and the failure appears later
when the controller creates the pod. q8s has no controller, so it reproduces
the visible behaviour directly:

1. On create, update, patch and server-side apply of a workload, the pod
   template is evaluated against `enforce`, `warn` and `audit`. The request is
   never refused.
2. A violating `enforce` or `warn` level becomes a `Warning: 299 - "would
   violate PodSecurity ..."` header. An `audit` violation writes its journal
   line.
3. A template that violates `enforce` is stored but no unit is rendered or
   started for it, like a ReplicaSet whose new pods are refused. The object is
   marked with the internal annotation `q8s.io/pod-security-blocked`, which
   carries the message and is recomputed on every write.
4. A Deployment reports a status condition `ReplicaFailure` (status `True`,
   reason `FailedCreate`, message = the PodSecurity forbidden message), and a
   `Warning`/`FailedCreate` Event is recorded. A DaemonSet, Job and CronJob get
   only the Event; a Job's status stays unchanged, because Kubernetes only
   emits `FailedCreate` Events for it.
5. A later write that fixes the template renders and starts the workload
   normally and removes the condition. If an older version was running, it
   kept running until then.

The decision is made at the write request only. Startup reconciliation,
re-rendering, systemd restarts, a rollout of an unchanged template and the
sync loop never re-evaluate pod security. That is what lets an administrator's
`hostNetwork` Deployment in a `baseline` namespace keep running across a q8s
restart or upgrade. q8s has no controller identity, so "the writer" of a
workload's pods is always the caller of the workload write:
`kubectl rollout restart` is a PATCH of
`spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"]` by
that caller. An administrator's rollout restart is therefore exempt and
re-renders normally; the same PATCH by a non-administrator is stored with a
Warning and the hold-back marker, and leaves the running units alone.

Changing a namespace's enforce level re-evaluates its held-back workloads:
those that now pass are rendered and started. Tightening never stops anything
that is running. This is a q8s deviation: in Kubernetes the already running
pods keep running too, but the next pod re-creation fails; q8s has no
re-creation, so nothing is stopped and nothing new starts.

A Deployment's `status.conditions` is derived on read: `Available` is `True`
with reason `MinimumReplicasAvailable` when `availableReplicas >= replicas`,
otherwise `False` with reason `MinimumReplicasUnavailable`, and
`ReplicaFailure` is present while a template is held back. `Progressing` is not
reported: q8s has no progress deadline and nothing that could change it.

## What stays administrator-only

Three host access objects are not pods, so PSA does not cover them. They stay
administrator-only exactly as before:

- a Service with `spec.type: ExternalName`
- a Middleware with a `forwardAuth` configuration
- creating or updating a PersistentVolumeClaim with storage class `hostpath`
  (or the `q8s.io/host-path` annotation)

Reading, listing and deleting these objects stays governed by RBAC, and a
non-administrator may change an ExternalName Service to another type.

## See also

- [RBAC](rbac.md) for the built-in ClusterRoles and how host access interacts
  with authorization.
- [Configuration](configuration.md#pod-security) for the `podSecurity` section
  and the install flag.
- [Resources](resources.md) for the fields the Pod Security Standards cover.
