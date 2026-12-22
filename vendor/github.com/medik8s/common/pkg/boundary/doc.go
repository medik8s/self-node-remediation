// Package boundary implements the trusted-namespace security boundary shared
// by the medik8s remediation operators.
//
// # Threat model
//
// Remediation CRs (and SBR configs) instruct an operator to perform powerful,
// cluster-wide actions with the operator's own credentials: reboot or fence a
// node, delete its pods across all namespaces, or delete a Machine. The CR's
// name selects the target node, so whoever can create such a CR can aim that
// action at any node in the cluster.
//
// On OLM-managed clusters, namespace-scoped "edit" and "admin" roles include
// create/update/delete on all namespaced CRDs owned by an operator, and this
// aggregation cannot be disabled per-CRD by the operator. A tenant with
// "edit" rights in their own namespace can therefore create remediation CRs
// there, and the operator must be able to refuse them.
//
// # The boundary
//
// The rule this package enforces: an object is only honored when it lives in
// a trusted namespace — the operator's own namespace, plus optionally
// platform namespaces that only cluster administrators can create (by
// default, the "openshift-workload-availability" prefix). Everything else is
// ignored.
//
// The enforcement of record is the controller-side Gate (re-checked on every
// reconcile, so it also covers objects created before the fix, while a
// webhook was unavailable, or modified after creation). The validating
// webhook (WebhookHandler) is a fast-feedback layer only: a webhook outage
// never weakens the boundary, so webhooks using this package may fail open
// ("failurePolicy: Ignore") without losing the protection.
//
// # Fail-closed rules
//
//   - An operator that cannot determine its own namespace must not run with
//     the boundary disabled; NewTrust and ResolveOperatorNamespace return
//     errors in that case. The namespace resolution has no implicit
//     fallbacks (no POD_NAMESPACE, no service-account file): callers pass
//     their env-var names explicitly, because pod-identity sources point at
//     the pod's own namespace - which for some operators (SBR agents run in
//     the config CR's namespace) is a tenant namespace, not the operator's.
//   - Objects with no namespace (cluster-scoped) are allowed through: their
//     creation already requires cluster-level permissions, which is exactly
//     the authority this boundary demands.
//   - A nil object is always an error.
//
// # Where the trusted set may come from
//
// Build the Trust exactly once, at startup, from deployment-level
// configuration (environment variables on the operator's Deployment). Never
// feed values from user-facing CRs into NewTrust — not even the operator's
// own Config CR. Every namespaced CRD the operator owns is OLM-aggregated
// into namespace-level "edit", so a CR field that widens the trusted set
// would let anyone with edit in the operator namespace re-open the boundary
// ("add tenant-foo to the trust list, then create remediation CRs there")
// — the same vulnerability one level up. A Deployment env var is an
// admin-only, greppable, static surface; that is the intended knob for
// legacy namespaces and CI test namespaces.
//
// # Usage
//
// Build a Trust once at startup and give it to a Gate, a WebhookHandler, and
// (optionally) a preflight scan:
//
//	ns, err := utils.GetDeploymentNamespace()
//	if err != nil {
//		setupLog.Error(err, "refusing to start")
//		os.Exit(1)
//	}
//	trust, err := boundary.NewTrust(ns)
//	if err != nil {
//		setupLog.Error(err, "failed to build the trusted-namespace boundary")
//		os.Exit(1)
//	}
//	gate, err := boundary.NewGate(trust,
//		boundary.WithClient(mgr.GetClient()),
//		boundary.WithRecorder(mgr.GetEventRecorderFor("controller")),
//		boundary.WithKind("SelfNodeRemediation"),
//		boundary.WithOwnedFinalizers(medik8sv1alpha1.SelfNodeRemediationFinalizer),
//	)
//
// Then guard the reconcile before any side effect:
//
//	if err := r.gate.Check(ctx, snr); err != nil {
//		if errors.Is(err, boundary.ErrUntrustedNamespace) {
//			return ctrl.Result{}, nil // ignored; do not requeue
//		}
//		return ctrl.Result{}, err
//	}
//
// For immediate feedback to users, register the validating webhook (see
// WebhookHandler). After startup, run Preflight once to report objects that
// are about to start being ignored.
//
// # Backporting
//
// The package has no dependencies beyond what common already requires
// (apimachinery, client-go, controller-runtime, logr). The controller-runtime
// APIs it uses are signature-stable from v0.14 through current versions:
// admission.Request/Response, admission.Allowed/Denied,
// admission.Webhook{Handler: ...} (the http.Handler adapter the webhook
// server's Register expects), and client.Patch with
// MergeFromWithOptions/MergeFromWithOptimisticLock. Admission payloads are
// decoded through apimachinery directly (serializer.NewCodecFactory +
// runtime.DecodeInto) rather than controller-runtime's admission.NewDecoder,
// whose signature changed between v0.14, v0.15, and later releases.
//
// Adoption is incremental: the Gate alone closes the vulnerability; the
// webhook and the preflight scan are optional hardening.
package boundary
