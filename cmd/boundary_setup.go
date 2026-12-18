package main

import (
	"context"
	"os"
	"time"

	"github.com/medik8s/common/pkg/boundary"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	selfnoderemediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/controller"
	"github.com/medik8s/self-node-remediation/v5/internal/utils"
)

// This file owns every line of the trusted-namespace boundary setup
// (CVE-2026-133354) so that backports only need to add a few-line call in
// initSelfNodeRemediationManager / initSelfNodeRemediationAgent instead of
// editing those functions in place.
//
// The boundary: SelfNodeRemediation CRs are only honored in trusted
// namespaces - the operator's own namespace (from DEPLOYMENT_NAMESPACE) plus
// the openshift-workload-availability prefix. Fail closed: an operator that
// cannot build the boundary refuses to start.

// setupBoundary builds the Trust and the controller-side Gate. It exits the
// process when the boundary cannot be determined (fail closed) - an operator
// running without its boundary would honor tenant-created CRs again.
func setupBoundary(mgr manager.Manager) (*boundary.Trust, *boundary.Gate) {
	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		setupLog.Error(err, "failed to get deployed namespace from env var")
		os.Exit(1)
	}
	trust, err := boundary.NewTrust(ns)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace boundary")
		os.Exit(1)
	}
	gate, err := boundary.NewGate(trust,
		boundary.WithClient(mgr.GetClient()),
		boundary.WithRecorder(mgr.GetEventRecorderFor("SelfNodeRemediation")),
		boundary.WithKind("SelfNodeRemediation"),
		boundary.WithOwnedFinalizers(controller.SNRFinalizer),
	)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace gate")
		os.Exit(1)
	}
	return trust, gate
}

// runBoundaryPreflight reports SelfNodeRemediation CRs that the boundary is
// about to start ignoring, so an upgrade surfaces them instead of failing as
// silent remediation timeouts.
func runBoundaryPreflight(mgr manager.Manager, trust *boundary.Trust) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The API reader reads directly from the API server, so the scan works
	// before the manager's cache has started.
	result, err := boundary.Preflight(ctx, mgr.GetAPIReader(), trust,
		&selfnoderemediationv1alpha1.SelfNodeRemediationList{})
	if err != nil {
		setupLog.Error(err, "failed to scan for SelfNodeRemediation CRs outside the trusted namespaces")
		return
	}
	if result.HasIgnored() {
		setupLog.Info(result.String())
	}
}
