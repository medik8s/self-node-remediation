# Restrict SelfNodeRemediation creation to the operator namespace

## Why

In an `AllNamespaces` installation, the SNR operator acts on `SelfNodeRemediation`
(SNR) resources in **every** namespace. OLM also aggregates SNR create rights into
the built-in `admin`/`edit` roles, so any namespace admin/editor can create an SNR
whose name (or `remediation.medik8s.io/node-name` annotation) points at an
arbitrary node. The operator will then taint and reboot that node and delete all
of its pods — a cross-tenant denial of service.

The `ValidatingAdmissionPolicy` (VAP) in this directory closes that path by
rejecting SNR creation in any namespace that does not start with
`openshift-workload-availability`. Because the SNR controller can only act on SNRs
that exist, this effectively limits what the controller will remediate to SNRs
created in the operator namespace.

## Requirements

- Kubernetes 1.30+ / OpenShift 4.17+ (`admissionregistration.k8s.io/v1` VAP is GA)
- `cluster-admin` (VAPs and bindings are cluster-scoped)
- SNR remediations are created in the operator namespace
  (`openshift-workload-availability`), i.e. your `SelfNodeRemediationTemplate`
  used by NodeHealthCheck lives there

## Install

[`selfnoderemediation-namespace-vap.yaml`](selfnoderemediation-namespace-vap.yaml)
contains the policy and its binding.

```sh
oc apply -f selfnoderemediation-namespace-vap.yaml
```

To roll it out safely, first set the binding to observe-only, check for
warnings/audit events, then switch to `["Deny"]`:

```yaml
  validationActions: ["Warn", "Audit"]
```

## Verify

Check the policy is installed:

```sh
oc get validatingadmissionpolicy,validatingadmissionpolicybinding \
  selfnoderemediation-namespace-prefix
```

Try to create an SNR from a tenant namespace (use a server-side dry run so
nothing is actually remediated):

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

Expected:

```
The selfnoderemediations "some-node" is invalid: : ValidatingAdmissionPolicy
'selfnoderemediation-namespace-prefix' with binding 'selfnoderemediation-namespace-prefix'
denied request: SelfNodeRemediation can only be created in a namespace starting with
"openshift-workload-availability", not in "my-tenant-ns"
```

The same dry run with `namespace: openshift-workload-availability` should succeed.

## Check for SNRs created before the policy

The policy only blocks **new** SNRs. Look for any already present outside the
operator namespace and review/delete them:

```sh
oc get selfnoderemediations -A | grep -v '^openshift-workload-availability'
```

## Caveats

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

## Remove

```sh
oc delete validatingadmissionpolicybinding selfnoderemediation-namespace-prefix
oc delete validatingadmissionpolicy selfnoderemediation-namespace-prefix
```
