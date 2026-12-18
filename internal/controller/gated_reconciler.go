package controller

import (
	"context"

	"github.com/medik8s/common/pkg/boundary"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
)

// GatedReconciler wraps the SelfNodeRemediation reconciler with the
// trusted-namespace boundary (CVE-2026-133354): a SelfNodeRemediation CR
// outside the trusted namespaces (the operator's own namespace plus the
// openshift-workload-availability prefix) is ignored before any side effect.
//
// It lives in its own file so backports do not have to modify
// SelfNodeRemediationReconciler.Reconcile itself: SetupWithManager installs
// the wrapper and Reconcile stays byte-identical to the pre-fix code, which
// keeps the cherry-pick conflict surface to a struct field, this file, and a
// one-line SetupWithManager change.
type GatedReconciler struct {
	// Gate enforces the trusted-namespace boundary. Required: reconciling
	// without it fails closed rather than trusting everything.
	Gate *boundary.Gate
	// Next is the wrapped reconciler (the original manager/agent reconciler).
	Next *SelfNodeRemediationReconciler
}

var _ reconcile.Reconciler = &GatedReconciler{}

// Reconcile enforces the boundary and delegates. A foreign-namespace CR is
// ignored (the Gate already emitted a warning event on it); a terminating
// foreign CR gets the operator's finalizers released so pre-fix leftovers can
// finish deleting.
//
// NotFound returns immediately instead of delegating: the wrapped reconciler
// would re-fetch the CR, and a CR created in that gap would be processed
// ungated. A fresh CREATE event always queues a new reconcile, and that
// reconcile runs the gate first - so nothing is lost by returning here (both
// wrapped paths only log "already deleted" for a missing CR).
func (r *GatedReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Gate == nil {
		return ctrl.Result{}, errGateNotWired
	}
	snr := &v1alpha1.SelfNodeRemediation{}
	if err := r.Next.Get(ctx, req.NamespacedName, snr); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := r.Gate.Check(ctx, snr); err != nil {
		if isUntrusted(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	return r.Next.Reconcile(ctx, req)
}
