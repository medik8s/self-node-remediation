package v1alpha1

import (
	"context"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	remediationv1alpha1 "github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/v5/internal/utils"
)

var _ = Describe("SelfNodeRemediation Validation", func() {

	Context("a SNR", func() {

		var snrValid *remediationv1alpha1.SelfNodeRemediation
		var outOfServiceStrategy *remediationv1alpha1.SelfNodeRemediation
		var foreignSNR *remediationv1alpha1.SelfNodeRemediation
		var validator *SNRValidator

		BeforeEach(func() {
			// mock the deployment namespace so the namespace validation can run; the CRs
			// below are created in the same namespace
			_ = os.Setenv("DEPLOYMENT_NAMESPACE", "mock-deployment-namespace")
			snrValid = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "mock-deployment-namespace",
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.ResourceDeletionRemediationStrategy,
				},
			}
			outOfServiceStrategy = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "mock-deployment-namespace",
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.OutOfServiceTaintRemediationStrategy,
				},
			}
			foreignSNR = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "some-other-namespace",
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.ResourceDeletionRemediationStrategy,
				},
			}
			validator = &SNRValidator{}
		})

		Context("with valid strategy", func() {
			It("should be allowed", func() {
				_, err := validator.ValidateCreate(context.Background(), snrValid)
				Expect(err).To(Succeed())
			})
		})

		Context("with out Of Service Taint strategy", func() {
			BeforeEach(func() {
				orgValue := utils.IsOutOfServiceTaintSupported
				DeferCleanup(func() { utils.IsOutOfServiceTaintSupported = orgValue })

			})
			When("out of service taint is supported", func() {
				BeforeEach(func() {
					utils.IsOutOfServiceTaintSupported = true
				})
				It("should be allowed", func() {
					_, err := validator.ValidateCreate(context.Background(), outOfServiceStrategy)
					Expect(err).To(Succeed())
					_, err = validator.ValidateUpdate(context.Background(), snrValid, outOfServiceStrategy)
					Expect(err).To(Succeed())
				})
			})
			When("out of service taint is not supported", func() {
				BeforeEach(func() {
					utils.IsOutOfServiceTaintSupported = false
				})
				It("should be denied", func() {
					_, err := validator.ValidateCreate(context.Background(), outOfServiceStrategy)
					Expect(err).To(MatchError(ContainSubstring("OutOfServiceTaint remediation strategy is not supported at kubernetes version lower than 1.26, please use a different remediation strategy")))
					_, err = validator.ValidateUpdate(context.Background(), snrValid, outOfServiceStrategy)
					Expect(err).To(MatchError(ContainSubstring("OutOfServiceTaint remediation strategy is not supported at kubernetes version lower than 1.26, please use a different remediation strategy")))
				})
			})

		})

		Context("created outside the deployment namespace", func() {

			It("should be denied on create", func() {
				_, err := validator.ValidateCreate(context.Background(), foreignSNR)
				Expect(err).To(MatchError(ContainSubstring("SelfNodeRemediation is only allowed to be created in the namespace: mock-deployment-namespace")))
			})

			It("should be denied on update", func() {
				_, err := validator.ValidateUpdate(context.Background(), snrValid, foreignSNR)
				Expect(err).To(MatchError(ContainSubstring("SelfNodeRemediation is only allowed to be created in the namespace: mock-deployment-namespace")))
			})
		})

		Context("when the deployment namespace cannot be determined", func() {
			BeforeEach(func() {
				_ = os.Unsetenv("DEPLOYMENT_NAMESPACE")
			})

			It("should be denied", func() {
				_, err := validator.ValidateCreate(context.Background(), snrValid)
				Expect(err).To(MatchError(ContainSubstring("failed to verify the deployment namespace")))
			})
		})

		Context("updating a terminating out-of-namespace SNR", func() {
			// the controller removes the SNR finalizer from leftover out-of-namespace CRs
			// via an update; those updates must not be blocked

			BeforeEach(func() {
				now := metav1.Now()
				foreignSNR.SetDeletionTimestamp(&now)
				foreignSNR.Finalizers = []string{"self-node-remediation.medik8s.io/snr-finalizer"}
			})

			It("should be allowed", func() {
				_, err := validator.ValidateUpdate(context.Background(), foreignSNR, foreignSNR)
				Expect(err).To(Succeed())
			})
		})

	})

})
