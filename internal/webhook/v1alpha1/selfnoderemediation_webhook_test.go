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
		var validator *SNRValidator

		const testNamespace = "self-node-remediation"

		BeforeEach(func() {
			// The trusted-namespace boundary fails closed when
			// DEPLOYMENT_NAMESPACE is unset; set it so the strategy
			// assertions reach validateStrategy.
			os.Setenv("DEPLOYMENT_NAMESPACE", testNamespace)
			DeferCleanup(func() { os.Unsetenv("DEPLOYMENT_NAMESPACE") })

			snrValid = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: testNamespace,
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.ResourceDeletionRemediationStrategy,
				},
			}
			outOfServiceStrategy = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: testNamespace,
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.OutOfServiceTaintRemediationStrategy,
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

	})

})
