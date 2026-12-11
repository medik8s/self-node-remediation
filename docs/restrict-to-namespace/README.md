# Restrict SelfNodeRemediation creation to the operator namespace

## Why

In an `AllNamespaces` installation, the SNR operator acts on `SelfNodeRemediation`
(SNR) resources in **every** namespace. OLM also aggregates SNR create rights into
the built-in `admin`/`edit` roles, so any namespace admin/editor can create an SNR
whose name (or `remediation.medik8s.io/node-name` annotation) points at an
arbitrary node. The operator will then taint and reboot that node and delete all
of its pods — a cross-tenant denial of service.

The policies in this directory close that path by rejecting SNR creation in any
namespace that does not start with `openshift-workload-availability`. Because the
SNR controller can only act on SNRs that exist, this effectively limits what the
controller will remediate to SNRs created in the operator namespace.

## Which policy to use

| OpenShift version | Use | File |
|---|---|---|
| **4.17+** (Kubernetes 1.30+) | Native `ValidatingAdmissionPolicy` (VAP) | [`selfnoderemediation-namespace-vap.yaml`](selfnoderemediation-namespace-vap.yaml) |
| **4.16** (Kubernetes 1.29) | Kyverno `ValidatingPolicy` | [`selfnoderemediation-namespace-kyverno.yaml`](selfnoderemediation-namespace-kyverno.yaml) |

On OCP 4.16 the VAP API is still beta (`admissionregistration.k8s.io/v1beta1`) and
is only available behind a feature gate, which on OpenShift means enabling
`TechPreviewNoUpgrade` — not suitable for production clusters. Kyverno evaluates
the same CEL rule in its own admission webhook, so it works without the native
API. Both policies enforce exactly the same rule.

## Common requirements

- `cluster-admin` (both policies are cluster-scoped)
- SNR remediations are created in the operator namespace
  (`openshift-workload-availability`), i.e. your `SelfNodeRemediationTemplate`
  used by NodeHealthCheck lives there

## Option A: OCP 4.17+ — ValidatingAdmissionPolicy

### Install

[`selfnoderemediation-namespace-vap.yaml`](selfnoderemediation-namespace-vap.yaml)
contains the policy and its binding.

```sh
oc apply -f selfnoderemediation-namespace-vap.yaml
```

To roll it out safely, first set the **binding** to observe-only, check for
warnings/audit events, then switch to `["Deny"]`:

```yaml
  validationActions: ["Warn", "Audit"]
```

### Check it is installed

```sh
oc get validatingadmissionpolicy,validatingadmissionpolicybinding \
  selfnoderemediation-namespace-prefix
```

### Remove

```sh
oc delete validatingadmissionpolicybinding selfnoderemediation-namespace-prefix
oc delete validatingadmissionpolicy selfnoderemediation-namespace-prefix
```

## Option B: OCP 4.16 — Kyverno ValidatingPolicy

### Additional requirements

- Kyverno installed and running on the cluster (Kyverno is a community project,
  not shipped or supported by Red Hat).
- A Kyverno release that serves `ValidatingPolicy` at `policies.kyverno.io/v1`.
  Check with:

  ```sh
  oc api-resources --api-group=policies.kyverno.io
  ```

  If your Kyverno only serves an older version (e.g. `v1beta1`/`v1alpha1`), change
  the `apiVersion` in the file to match, or upgrade Kyverno.

### Install

```sh
oc apply -f selfnoderemediation-namespace-kyverno.yaml
```

Unlike the VAP, there is no separate binding: `validationActions` is set on the
policy itself. For a safe rollout, start with `["Warn", "Audit"]` and switch to
`["Deny"]` once you've confirmed nothing legitimate is rejected.

Background scanning is disabled on purpose: the rule is based on the admission
request (`request.namespace`), which has no meaning when Kyverno scans existing
resources.

### Check it is installed

```sh
oc get validatingpolicy selfnoderemediation-namespace-prefix -o yaml
```

Check the `status` section reports the policy as ready.

### Notes

- `failurePolicy: Fail` means that if the Kyverno admission webhook is
  unavailable, **all** SNR creation is rejected — including SNRs created by
  NodeHealthCheck. Keep Kyverno highly available, or remediation will stall while
  it is down.

### Remove

```sh
oc delete validatingpolicy selfnoderemediation-namespace-prefix
```

### Upgrading from 4.16 to 4.17+

After the cluster is on 4.17+, apply the VAP (Option A), confirm it is
enforcing, then delete the Kyverno policy. Running both at the same time is
harmless; they enforce the same rule.

## Verify enforcement (both options)

Try to create an SNR from a tenant namespace. Use a server-side dry run so
nothing is actually remediated:

```sh
cat <<EOF | oc apply --dry-run=server -f -
apiVersion: self-node-remediation.medik8s.io/v1alpha1
kind: SelfNodeRemediation
metadata:
  name: some-node
  namespace: my-tenant-ns
spec: {}
EOF
```

The request must be denied, and the error should contain:

```
SelfNodeRemediation can only be created in a namespace starting with
"openshift-workload-availability", not in "my-tenant-ns"
```

The exact surrounding text differs between the VAP and Kyverno. The same dry
run with `namespace: openshift-workload-availability` should succeed.

## Check for SNRs created before the policy

Both policies only block **new** SNRs. Look for any already present outside the
operator namespace and review/delete them:

```sh
oc get selfnoderemediations -A | grep -v '^openshift-workload-availability'
```

## Caveats (both options)

- **MachineHealthCheck users:** MHC-driven SNRs are created in
  `openshift-machine-api` and will be rejected. If you rely on MHC with SNR, add
  that namespace to the expression, e.g.
  `request.namespace.startsWith('openshift-workload-availability') || request.namespace == 'openshift-machine-api'`.
- **Prefix match:** `startsWith` also allows namespaces such as
  `openshift-workload-availability-foo`. On OpenShift, regular users cannot create
  `openshift-*` namespaces, but anyone with cluster-level `create namespaces`
  could. Use `request.namespace == 'openshift-workload-availability'` for an exact
  match.
- **Custom install namespace:** if the operator is installed elsewhere, change
  the namespace in the expression and message.
- This is a mitigation, not a fix: the operator still does not authorize the
  requester against the target node. Remove the policy only once a fixed operator
  version is installed.
