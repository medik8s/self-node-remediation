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
	"fmt"

	"k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	remediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/utils"
)

var (
	webhookRemediationLog = logf.Log.WithName("selfnoderemediation-resource")
)

func SetupSNRWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &remediationv1alpha1.SelfNodeRemediation{}).
		WithValidator(&SNRValidator{}).
		Complete()
}

//+kubebuilder:webhook:path=/validate-self-node-remediation-medik8s-io-v1alpha1-selfnoderemediation,mutating=false,failurePolicy=ignore,sideEffects=None,groups=self-node-remediation.medik8s.io,resources=selfnoderemediations,verbs=create;update,versions=v1alpha1,name=vselfnoderemediation.kb.io,admissionReviewVersions=v1
//
// NOTE: failurePolicy is intentionally left as "ignore": SNR must never fail to remediate a
// truly unhealthy node because its webhook was unavailable. The authorization boundary is
// enforced authoritatively by the controller, which only honors SelfNodeRemediation CRs
// created in the operator's namespace; this webhook only rejects out-of-namespace creates
// early to give users immediate feedback.

type SNRValidator struct{}

var _ admission.Validator[*remediationv1alpha1.SelfNodeRemediation] = &SNRValidator{}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateCreate(_ context.Context, snr *remediationv1alpha1.SelfNodeRemediation) (admission.Warnings, error) {
	webhookRemediationLog.Info("validate create", "name", snr.Name)
	return admission.Warnings{}, errors.NewAggregate([]error{
		validateStrategy(snr.Spec),
		validateNamespace(snr),
	})
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateUpdate(_ context.Context, _, snr *remediationv1alpha1.SelfNodeRemediation) (admission.Warnings, error) {
	webhookRemediationLog.Info("validate update", "name", snr.Name)
	// Terminating CRs are exempt from the namespace check: the controller removes the SNR
	// finalizer from leftover out-of-namespace CRs (created before this restriction existed)
	// via an update, which must not be blocked here. Terminating CRs are never remediated.
	if snr.GetDeletionTimestamp() == nil {
		return admission.Warnings{}, errors.NewAggregate([]error{
			validateStrategy(snr.Spec),
			validateNamespace(snr),
		})
	}
	return admission.Warnings{}, validateStrategy(snr.Spec)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *SNRValidator) ValidateDelete(_ context.Context, snr *remediationv1alpha1.SelfNodeRemediation) (admission.Warnings, error) {
	// unused for now, add "delete" when needed to verbs in the kubebuilder annotation above
	webhookRemediationLog.Info("validate delete", "name", snr.Name)
	return admission.Warnings{}, nil
}

// validateNamespace enforces that SelfNodeRemediation CRs are only created in the operator's
// own namespace. Remediating a node (reboot, out-of-service taint, resource deletion) is a
// cluster-wide privileged action performed with the operator's identity; restricting the CR
// to the operator's namespace keeps namespace-scoped edit/admin users from triggering it
// (see the controller-side guard in SelfNodeRemediationReconciler.Reconcile for the
// authoritative enforcement of the same rule).
func validateNamespace(snr *remediationv1alpha1.SelfNodeRemediation) error {
	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		return fmt.Errorf("failed to verify the deployment namespace, SelfNodeRemediation can not be created")
	}
	if snr.Namespace != ns {
		return fmt.Errorf("SelfNodeRemediation is only allowed to be created in the namespace: %s", ns)
	}
	return nil
}
