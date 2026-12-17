/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"errors"
	"fmt"

	"github.com/medik8s/common/pkg/boundary"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	webhookRemediationLog = logf.Log.WithName("selfnoderemediation-resource")
)

// SetupWebhookWithManager registers the SelfNodeRemediation validating
// webhook. The trust must come from deployment-level configuration (see
// boundary.NewTrust); it fails closed when it is nil.
func (r *SelfNodeRemediation) SetupWebhookWithManager(mgr ctrl.Manager, trust *boundary.Trust) error {
	if trust == nil {
		return errors.New("SNR webhook requires a non-nil trusted-namespace boundary (fail closed)")
	}
	return ctrl.NewWebhookManagedBy(mgr).
		WithValidator(&SNRValidator{trust: trust}).
		For(r).
		Complete()
}

//+kubebuilder:webhook:path=/validate-self-node-remediation-medik8s-io-v1alpha1-selfnoderemediation,mutating=false,failurePolicy=ignore,sideEffects=None,groups=self-node-remediation.medik8s.io,resources=selfnoderemediations,verbs=create;update,versions=v1alpha1,name=vselfnoderemediation.kb.io,admissionReviewVersions=v1

// SNRValidator validates SelfNodeRemediation CRs. The webhook is fast
// feedback only: the controller-side boundary gate re-checks every reconcile
// (covering pre-existing CRs and CRs created while the webhook was
// unavailable), which is why failurePolicy=ignore above is safe - a webhook
// outage never re-opens the boundary.
// +kubebuilder:object:generate=false
type SNRValidator struct {
	trust *boundary.Trust
}

var _ admission.CustomValidator = &SNRValidator{}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	snr, ok := obj.(*SelfNodeRemediation)
	if !ok {
		return nil, fmt.Errorf("expected a SelfNodeRemediation but got a %T", obj)
	}
	webhookRemediationLog.Info("validate create", "name", snr.Name)
	return admission.Warnings{}, errors.Join(validateStrategy(snr.Spec), validateNamespaceBoundary(v.trust, snr, nil))
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	snr, ok := newObj.(*SelfNodeRemediation)
	if !ok {
		return nil, fmt.Errorf("expected a SelfNodeRemediation but got a %T", newObj)
	}
	old, ok := oldObj.(*SelfNodeRemediation)
	if !ok {
		return nil, fmt.Errorf("expected a SelfNodeRemediation as the old object but got a %T", oldObj)
	}
	webhookRemediationLog.Info("validate update", "name", snr.Name)
	// validateNamespaceBoundary exempts terminating objects: finalizer-removal
	// updates must not be blocked by the boundary that cleans them up.
	return admission.Warnings{}, errors.Join(validateStrategy(snr.Spec), validateNamespaceBoundary(v.trust, snr, old))
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	snr, ok := obj.(*SelfNodeRemediation)
	if !ok {
		return nil, fmt.Errorf("expected a SelfNodeRemediation but got a %T", obj)
	} // unused for now, add "delete" when needed to verbs in the kubebuilder annotation above
	webhookRemediationLog.Info("validate delete", "name", snr.Name)
	return admission.Warnings{}, nil
}
