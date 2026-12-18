package v1alpha1

import (
	"errors"

	"github.com/medik8s/common/pkg/boundary"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// validateNamespaceBoundary enforces the trusted-namespace boundary
// (CVE-2026-133354) for admission: a create or update of a
// SelfNodeRemediation outside the trusted namespaces is denied. Terminating
// objects are exempt (finalizer-removal updates must not be blocked by the
// rule that exists to clean them up).
//
// It lives in its own file so backports only need to add one-line calls in
// ValidateCreate/ValidateUpdate instead of editing their bodies.
func validateNamespaceBoundary(trust *boundary.Trust, obj, old client.Object) error {
	if trust == nil {
		return errors.New("SNR validator is misconfigured: no trusted-namespace boundary (fail closed)")
	}
	return trust.ValidateAdmission(obj, old)
}
