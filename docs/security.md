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

This covers the documented, sample-driven setup: **Node Healthcheck Operator (NHC)** creates
`SelfNodeRemediation` CRs in the **template's namespace**
(`node-healthcheck-operator/internal/controller/resources/manager.go`:
`remediationCR.SetNamespace(template.GetNamespace())`, including for Machine-owned CRs), and
SNR's shipped default template, and every sample manifest
(`config/samples/self-node-remediation_v1alpha1_selfnoderemediationtemplate.yaml`,
`node-healthcheck-operator/config/samples/remediation_v1alpha1_nodehealthcheck.yaml`), place
that template — and so the generated CR — in the operator's own namespace.

**It is not true for every theoretically possible configuration.** NHC's
`NodeHealthCheck.spec.remediationTemplate` is a plain `corev1.ObjectReference`
(`node-healthcheck-operator/api/*/nodehealthcheck_types.go`), and `SelfNodeRemediationTemplate`
itself carries no namespace restriction. Nothing prevents a cluster admin from creating a
custom `SelfNodeRemediationTemplate` in a namespace other than the SNR operator's and pointing
a `NodeHealthCheck` CR at it there — before this fix, that configuration worked exactly like
the documented one. **After upgrading to this fix, any such out-of-namespace template stops
being honored**: NHC's attempts to create the remediation CR there are now rejected by the
webhook (or, if the CR is pre-existing from before the upgrade, silently ignored by the
controller — see §4), so remediation for nodes covered by that `NodeHealthCheck` silently
stops working. See §6.1 for the required migration step.

The operator's deployment namespace is read from the `DEPLOYMENT_NAMESPACE` environment
variable (`internal/utils/namespaces.go`), which the manager and agent pods receive via
`fieldRef: metadata.namespace` (`config/manager/manager.yaml`) — i.e. wherever the operator
itself is installed. `GetDeploymentNamespace` rejects both an **unset** and an **empty**
value with an error, and every call site treats that error as fatal at startup (or as a
denial, for the webhook). An empty value must not be tolerated: it is not "no restriction" —
it would silently disable the boundary instead, since `client.InNamespace("")` lists across
**all** namespaces rather than none, and the controller/webhook/cache checks that key off
this value are written to skip enforcement when it is empty. Treating empty the same as
unset keeps "fail closed" the only possible outcome of a misconfigured deployment namespace,
rather than "fail open" into the pre-fix cluster-wide behavior.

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
and the manual cleanup step needed for any leftover node taint if the CR was remediated by a
pre-fix SNR version — the controller never mutates a node for a foreign-namespace CR, not
even during this cleanup, so such taints are not removed automatically).

## 6. Scope and residual considerations

- **`SelfNodeRemediationConfig`** already enforced the equivalent namespace + singleton-name
  rule before this change (`selfnoderemediationconfig_webhook.go`); no changes were needed
  there beyond scoping its own CR listing (§3, config controller row).
- **`SelfNodeRemediationTemplate`** is *not* namespace-restricted by this fix, and a template
  outside the operator namespace is not exploitable on its own: NHC only creates
  `SelfNodeRemediation` CRs for a template that a `NodeHealthCheck` CR explicitly references
  (via `spec.remediationTemplate`, a `corev1.ObjectReference` the cluster admin controls), and
  the generated CR inherits the template's namespace — so it is now ignored by the same
  boundary described above (§3, controller guard row) rather than being usable as an
  escalation path. However, this **is a backward-compatibility break for any pre-existing
  `NodeHealthCheck` → `SelfNodeRemediationTemplate` pairing where the template lives outside
  the SNR operator's namespace** — see §6.1 for the required migration.

### 6.1 Migration: templates outside the operator namespace

If any `NodeHealthCheck.spec.remediationTemplate` (or `escalatingRemediations[].remediationTemplate`)
references a `SelfNodeRemediationTemplate` **outside** the SNR operator's namespace, remediation
for the nodes covered by that `NodeHealthCheck` **stops working** once this fix is deployed.
Before upgrading, find and migrate every such pairing:

```bash
# 1. Find NodeHealthCheck CRs whose remediation template namespace differs from
#    where SNR is installed (replace <operator-ns> with SNR's deployment namespace)
kubectl get nodehealthcheck -o json | \
  jq -r --arg ns "<operator-ns>" \
  '.items[] | select(.spec.remediationTemplate.kind == "SelfNodeRemediationTemplate"
    and .spec.remediationTemplate.namespace != $ns)
    | "\(.metadata.name): template \(.spec.remediationTemplate.name) in namespace \(.spec.remediationTemplate.namespace)"'

# 2. For each match, recreate the SelfNodeRemediationTemplate (same spec.template.spec)
#    in the operator's namespace, e.g.:
kubectl get selfnoderemediationtemplate <name> -n <old-namespace> -o yaml | \
  yq '.metadata.namespace = "<operator-ns>" | del(.metadata.resourceVersion, .metadata.uid, .metadata.creationTimestamp)' | \
  kubectl apply -f -

# 3. Update the NodeHealthCheck CR's remediationTemplate.namespace (and any
#    escalatingRemediations[].remediationTemplate.namespace) to <operator-ns>
kubectl patch nodehealthcheck <name> --type=merge \
  -p '{"spec":{"remediationTemplate":{"namespace":"<operator-ns>"}}}'

# 4. Delete the old out-of-namespace template once no NodeHealthCheck references it
kubectl delete selfnoderemediationtemplate <name> -n <old-namespace>
```

There is no automatic migration for this case — the operator cannot know which
out-of-namespace template a `NodeHealthCheck` intends to keep using, so this must be done
deliberately by a cluster admin before or during the upgrade that introduces this fix.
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
  name: <existing-node-name>  # must match a real, healthy node — do not use one you need
  namespace: snr-boundary-check
spec:
  remediationStrategy: ResourceDeletion
EOF
# expect: admission webhook denial mentioning the operator namespace
```

To exercise the **controller-side** guard directly (§3, controller guard row), the CR has to
reach etcd without going through the webhook first. Do this with an approved, surgical,
reversible bypass — exclude only the test namespace from the `vselfnoderemediation.kb.io`
webhook rule via `namespaceSelector`, the same mechanism admission controllers use to skip
`kube-system`/`kube-public`. This does not touch the manager pod, the other two SNR webhooks,
or any other namespace.

```bash
# 2. Label the test namespace so it can be selectively excluded from the webhook
kubectl label namespace snr-boundary-check snr-webhook-bypass-test=true

# 3. Exclude that namespace from the SelfNodeRemediation validating webhook only
#    (strategic merge keys the patch to the "vselfnoderemediation.kb.io" entry by name,
#    leaving the config/template webhook entries and all other namespaces untouched)
kubectl patch validatingwebhookconfigurations validating-webhook-configuration --type=strategic -p '
webhooks:
- name: vselfnoderemediation.kb.io
  namespaceSelector:
    matchExpressions:
    - key: snr-webhook-bypass-test
      operator: DoesNotExist
'

# 4. Now the create reaches the controller unvalidated
cat <<EOF | kubectl apply -f -
apiVersion: self-node-remediation.medik8s.io/v1alpha1
kind: SelfNodeRemediation
metadata:
  name: <existing-node-name>  # must match a real, healthy node — do not use one you need
  namespace: snr-boundary-check
spec:
  remediationStrategy: ResourceDeletion
EOF

# 5. Verify: a RemediationIgnoredWrongNamespace event appears, and the node is untouched
#    (no remediation.medik8s.io/self-node-remediation taint, no SNR finalizer on the CR)
kubectl get events -n snr-boundary-check --field-selector reason=RemediationIgnoredWrongNamespace
kubectl describe node <existing-node-name> | grep -A2 Taints

# 6. Revert the webhook bypass and clean up
#    (strategic merge again keys by name, so this is safe regardless of array order)
kubectl patch validatingwebhookconfigurations validating-webhook-configuration --type=strategic -p '
webhooks:
- name: vselfnoderemediation.kb.io
  namespaceSelector: null
'
kubectl delete namespace snr-boundary-check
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
