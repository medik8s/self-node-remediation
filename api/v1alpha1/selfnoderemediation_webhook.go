package v1alpha1

import (
	"context"
	"errors"

	"github.com/medik8s/common/pkg/boundary"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	webhookRemediationLog = logf.Log.WithName("selfnoderemediation-resource")
)

// SetupSNRWebhookWithManager registers the SelfNodeRemediation validating
// webhook. The trust must come from deployment-level configuration (see
// boundary.NewTrust); it fails closed when it is nil.
func SetupSNRWebhookWithManager(mgr ctrl.Manager, trust *boundary.Trust) error {
	if trust == nil {
		return errors.New("SNR webhook requires a non-nil trusted-namespace boundary (fail closed)")
	}
	return ctrl.NewWebhookManagedBy(mgr).
		For(&SelfNodeRemediation{}).
		WithValidator(&snrValidator{trust: trust}).
		Complete()
}

//+kubebuilder:webhook:path=/validate-self-node-remediation-medik8s-io-v1alpha1-selfnoderemediation,mutating=false,failurePolicy=ignore,sideEffects=None,groups=self-node-remediation.medik8s.io,resources=selfnoderemediations,verbs=create;update,versions=v1alpha1,name=vselfnoderemediation.kb.io,admissionReviewVersions=v1

// snrValidator validates SelfNodeRemediation CRs. The webhook is fast
// feedback only: the controller-side boundary gate re-checks every reconcile
// (covering pre-existing CRs and CRs created while the webhook was
// unavailable), which is why failurePolicy=ignore above is safe - a webhook
// outage never re-opens the boundary.
type snrValidator struct {
	trust *boundary.Trust
}

// ValidateCreate implements admission.CustomValidator
func (v *snrValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	snr, ok := obj.(*SelfNodeRemediation)
	if !ok {
		return admission.Warnings{}, errors.New("expected a SelfNodeRemediation")
	}
	webhookRemediationLog.Info("validate create", "name", snr.Name)
	return admission.Warnings{}, errors.Join(validateStrategy(snr.Spec), validateNamespaceBoundary(v.trust, snr, nil))
}

// ValidateUpdate implements admission.CustomValidator
func (v *snrValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	snr, ok := newObj.(*SelfNodeRemediation)
	if !ok {
		return admission.Warnings{}, errors.New("expected a SelfNodeRemediation")
	}
	old, ok := oldObj.(*SelfNodeRemediation)
	if !ok {
		return admission.Warnings{}, errors.New("expected a SelfNodeRemediation as the old object")
	}
	webhookRemediationLog.Info("validate update", "name", snr.Name)
	// validateNamespaceBoundary exempts terminating objects: finalizer-removal
	// updates must not be blocked by the boundary that cleans them up.
	return admission.Warnings{}, errors.Join(validateStrategy(snr.Spec), validateNamespaceBoundary(v.trust, snr, old))
}

// ValidateDelete implements admission.CustomValidator
func (v *snrValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	// unused for now, add "delete" when needed to verbs in the kubebuilder annotation above
	webhookRemediationLog.Info("validate delete")
	return admission.Warnings{}, nil
}
