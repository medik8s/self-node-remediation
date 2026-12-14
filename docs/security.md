# Self Node Remediation (SNR) — Security Model: CR Namespace Authorization Boundary

This document describes the authorization boundary enforced around the **`SelfNodeRemediation`**
custom resource (CR): why it exists, what it covers, how it is implemented across the codebase,
and how to verify and operate it. It is the permanent fix for the privilege-escalation weakness
analyzed under **CVE-2026-133354** / **RHSB-2026-022** (OLMv0 ClusterRole aggregation).

---

## 1. The problem

A `SelfNodeRemediation` CR causes the operator to perform **cluster-wide, privileged actions**
with **its own service-account identity**, not the identity of whoever created the CR:

- reboot an arbitrary node (watchdog stop / software reboot, triggered by the agent pod — see
  `internal/controller/selfnoderemediation_controller.go` `ReconcileAgent`),
- apply the `node.kubernetes.io/out-of-service` taint to that node,
- delete pods and `VolumeAttachment`s scheduled on it.

Before this fix, the manager and every agent watched and reconciled `SelfNodeRemediation` CRs
**cluster-wide**, with no check on which namespace the CR lived in. Because
`SelfNodeRemediation` is a **namespace-scoped** CRD (`config/crd/bases/self-node-remediation.medik8s.io_selfnoderemediations.yaml`),
any principal with ordinary namespace-scoped `edit`/`admin` RBAC in **any** namespace could
create a CR named (or annotated) for an arbitrary node and have the operator reboot it — a
clear escalation from namespace-scoped permissions to a cluster-wide privileged action.

Two independent paths granted that namespace-scoped access in practice:

1. **OLMv0 ClusterRole aggregation** — OLMv0 aggregates CRD permissions into the cluster's
   `edit`/`admin` ClusterRoles (see RHSB-2026-022). Any `edit`/`admin` user anywhere could
   create the CR.
2. **SNR's own aggregated ClusterRole** — `config/rbac/external_remediation_clusterrole.yaml`
   (shipped in the bundle as `self-node-remediation-ext-remediation`) carries the label
   `rbac.ext-remediation/aggregate-to-ext-remediation: "true"` and grants full CRUD on
   `selfnoderemediations`. Anyone bound to it — intentionally (e.g. NHC's service account,
   see `.github/workflows/kind-e2e.yaml`) or by mistake — gets the same power, independent of
   OLMv0.

## 2. The fix: operator-namespace-only enforcement

`SelfNodeRemediation` CRs are now **only honored when created in the operator's own
deployment namespace**. This mirrors the rule `SelfNodeRemediationConfig` already enforced
(`internal/webhook/v1alpha1/selfnoderemediationconfig_webhook.go` `validateSingleton`,
lines 322–332).

This is safe for every supported workflow because the only in-family creator of
`SelfNodeRemediation` CRs — **Node Healthcheck Operator (NHC)** — always creates them in the
**template's namespace**
(`node-healthcheck-operator/internal/controller/resources/manager.go`:
`remediationCR.SetNamespace(template.GetNamespace())`, including for Machine-owned CRs), and
SNR's own default templates are created in the operator's deployment namespace
(`internal/template/creator.go`). No legitimate `SelfNodeRemediation` CR is ever created
outside that namespace.

The operator's deployment namespace is read from the `DEPLOYMENT_NAMESPACE` environment
variable (`internal/utils/namespaces.go`), which the manager and agent pods receive via
`fieldRef: metadata.namespace` (`config/manager/manager.yaml`) — i.e. wherever the operator
itself is installed.

### 2.1 Design principle: controller is authoritative, webhook is fast-fail

The **controller** is the enforcement of record; the **validating webhook** is a
fast-feedback layer on top of it. This split matters for two reasons:

- **Existing objects and upgrades.** A webhook only runs on `create`/`update` admission; it
  cannot retroactively block a CR that already exists. Only a controller-side check
  neutralizes CRs that predate this restriction or that slipped in while the webhook was
  down.
- **Availability.** SNR's whole purpose is fail-safe node fencing. The
  `SelfNodeRemediation` validating webhook keeps `failurePolicy=ignore`
  (`internal/webhook/v1alpha1/selfnoderemediation_webhook.go`, webhook marker comment) —
  **deliberately** — so that a webhook outage can never prevent remediation of a genuinely
  unhealthy node. Because the webhook can be skipped entirely by Kubernetes, it must not be
  the only thing standing between an attacker and the privileged action.

## 3. Enforcement layers

| Layer | File / symbol | What it does | Covers webhook-down / pre-existing CRs? |
|---|---|---|---|
| **Controller guard (authoritative)** | `internal/controller/selfnoderemediation_controller.go`, `Reconcile` (line 148) → `ignoreForeignNamespaceSNR` (line 170) | Before any agent/manager logic runs, compares `req.Namespace` to `r.MyNamespace`. A CR outside the operator namespace is never remediated: no finalizer, no taints, no reboot. | ✅ Yes — runs on every reconcile, regardless of how the CR got there. |
| **Validating webhook (fast-fail UX)** | `internal/webhook/v1alpha1/selfnoderemediation_webhook.go`, `validateNamespace` (line 91), called from `ValidateCreate` (line 55) and `ValidateUpdate` (line 64) | Rejects `create`/`update` outside the operator namespace with a clear admission error, before the object is even persisted. | ❌ No — `failurePolicy=ignore`; see §2.1. |
| **Peer-health gRPC server** | `internal/peerhealth/server.go`, `Server.namespace` field, `listWithTimeoutHandling` | Peers decide "is this node unhealthy?" by listing `SelfNodeRemediation` CRs; the list is now scoped with `client.InNamespace(s.namespace)`, so a foreign-namespace CR can never make a peer report a healthy, isolated node as unhealthy. | ✅ Yes — applies to every peer health check. |
| **Agent watch cache** | `cmd/main.go`, agent-mode `cacheOpts` | Agent pods scope their informer cache for `SelfNodeRemediation` to the operator namespace (`runtimecache.Options.ByObject`), so out-of-namespace CRs are not even watched/cached on nodes. | ✅ Yes (defense in depth / memory hygiene). |
| **Config controller CR listing** | `internal/controller/selfnoderemediationconfig_controller.go`, `setCRsEnabledStatus` | Lists CRs with `client.InNamespace(r.Namespace)` when clearing the `Disabled` status condition, so it never touches out-of-namespace objects. | ✅ Yes. |

All five layers key off the same single source of truth — the operator's deployment
namespace — so there is one allowlist entry to reason about, not several that could drift.

## 4. Behavior matrix

| Scenario | Create/update admission | Controller reconcile | Peer health answer influenced? |
|---|---|---|---|
| CR created in the operator namespace | Allowed | Remediated normally | Yes (correctly — this is the supported path) |
| CR created in any other namespace | **Rejected** (`"SelfNodeRemediation is only allowed to be created in the namespace: <ns>"`) | N/A (never persisted) | N/A |
| Foreign-namespace CR exists anyway (webhook was down, or pre-dates this fix) | N/A | **Ignored** — `RemediationIgnoredWrongNamespace` warning event emitted, no finalizer/taint/reboot | No — excluded from the peer-health list |
| Foreign-namespace CR is deleted while still carrying the SNR finalizer | Update (finalizer removal) **allowed** — terminating CRs are exempt from the namespace check (see §4.1) | Finalizer removed so deletion is not blocked forever | No |

### 4.1 Why terminating CRs are exempt from the webhook check

The controller's leftover-CR cleanup removes the SNR finalizer from a terminating
foreign-namespace CR via an `Update` call
(`internal/controller/selfnoderemediation_controller.go`, `ignoreForeignNamespaceSNR`). If the
webhook validated every update unconditionally, it would reject that very cleanup update,
since the CR's namespace still fails the check. `ValidateUpdate` therefore skips the
namespace check when `snr.GetDeletionTimestamp() != nil` — a terminating CR can never be
remediated regardless, so this exemption introduces no new exposure.

## 5. Observability

- **Event:** `RemediationIgnoredWrongNamespace` (warning) is recorded on any
  `SelfNodeRemediation` CR the controller ignores for being in the wrong namespace.
  ```bash
  kubectl describe snr -n <foreign-namespace> <name>
  # Warning  RemediationIgnoredWrongNamespace  ...  Remediation is ignored because the CR
  # was created outside the operator namespace <operator-ns>
  ```
- **Admission rejection:** a `kubectl create`/`apply` of a CR outside the operator namespace
  fails immediately with:
  ```
  admission webhook "vselfnoderemediation.kb.io" denied the request: SelfNodeRemediation is
  only allowed to be created in the namespace: <operator-ns>
  ```
- **Logs:** the controller logs `"ignoring SelfNodeRemediation CR created outside the
  operator namespace"` with the CR namespace and operator namespace fields.

See `docs/failure_modes.md` §2.0 for the operator-facing runbook entry (detection, behavior,
and the manual cleanup step needed for a leftover out-of-service taint if the CR was
remediated by a pre-fix SNR version).

## 6. Scope and residual considerations

- **`SelfNodeRemediationConfig`** already enforced the equivalent namespace + singleton-name
  rule before this change (`selfnoderemediationconfig_webhook.go`); no changes were needed
  there beyond scoping its own CR listing (§3, config controller row).
- **`SelfNodeRemediationTemplate`** is *not* namespace-restricted by this fix. A template
  created outside the operator namespace is inert from a security standpoint: NHC only
  creates `SelfNodeRemediation` CRs for a template that an `NodeHealthCheck` CR explicitly
  references, and any CR NHC creates from such a template inherits the template's namespace
  — so it would simply be ignored by the same boundary described above (§3, controller guard
  row). No privileged action can result from a foreign-namespace template alone.
- **`SelfNodeRemediation` is still a namespace-scoped CRD** — this fix does not change its
  CRD scope or RBAC verbs (`config/rbac/role.yaml`,
  `config/rbac/external_remediation_clusterrole.yaml`); it adds an authorization check in the
  controller and webhook instead. This was the smallest change that closes the boundary
  without touching CRD scope, RBAC shape, or the NHC integration contract.

## 7. Verifying the boundary (manual / regression checks)

```bash
# 1. Webhook rejects an out-of-namespace create
kubectl create namespace snr-boundary-check
cat <<EOF | kubectl apply -f -
apiVersion: self-node-remediation.medik8s.io/v1alpha1
kind: SelfNodeRemediation
metadata:
  name: some-worker-node
  namespace: snr-boundary-check
spec:
  remediationStrategy: ResourceDeletion
EOF
# expect: admission webhook denial mentioning the operator namespace

# 2. Even if created (e.g. webhook disabled for the test), the node is not touched
#    and a RemediationIgnoredWrongNamespace event appears on the CR.
kubectl get events -n snr-boundary-check --field-selector reason=RemediationIgnoredWrongNamespace
```

Automated coverage for every row of §3 lives in:

| Layer | Test file |
|---|---|
| Controller guard | `internal/controller/tests/controller/selfnoderemediation_controller_test.go` — "SNR CR created outside the operator namespace" |
| Webhook | `internal/webhook/v1alpha1/selfnoderemediation_webhook_test.go` — "created outside the deployment namespace", "updating a terminating out-of-namespace SNR" |
| Peer-health server | `internal/peerhealth/client_server_test.go` — "for a node with an SNR CR outside the operator namespace" |
| End-to-end | `e2e/self_node_remediation_test.go` — "Authorization boundary" |

## 8. References

- [CVE-2026-133354](https://access.redhat.com/security/cve/cve-2026-133354)
- [RHSB-2026-022](https://access.redhat.com/security/vulnerabilities/RHSB-2026-022)
- `AGENTS.md` — Security section (summary + pointer to this document)
- `ARCHITECTURE.md` — Manager reconcile flow, namespace boundary note
- `docs/failure_modes.md` §2.0 — operator runbook entry for an ignored foreign-namespace CR
