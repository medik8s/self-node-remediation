package v1alpha1

import (
	"context"

	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	remediationv1alpha1 "github.com/medik8s/self-node-remediation/api/v1alpha1"
	"github.com/medik8s/self-node-remediation/internal/utils"
)

var _ = Describe("SelfNodeRemediation Validation", func() {

	Context("a SNR", func() {

		var snrValid *remediationv1alpha1.SelfNodeRemediation
		var outOfServiceStrategy *remediationv1alpha1.SelfNodeRemediation
		var validator admission.CustomValidator

		BeforeEach(func() {
			snrValid = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.ResourceDeletionRemediationStrategy,
				},
			}
			outOfServiceStrategy = &remediationv1alpha1.SelfNodeRemediation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Spec: remediationv1alpha1.SelfNodeRemediationSpec{
					RemediationStrategy: remediationv1alpha1.OutOfServiceTaintRemediationStrategy,
				},
			}
			// The trust mirrors a deployment on the "operator-ns" namespace.
			// The existing fixtures carry no namespace, which the boundary
			// treats as cluster-scoped and therefore trusted.
			trust, err := boundary.NewTrust("operator-ns")
			Expect(err).ToNot(HaveOccurred())
			validator = &SNRValidator{trust: trust}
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

		Context("outside the trusted namespaces (trusted-namespace boundary)", func() {
			var trusted, foreign, waoNamespaced *remediationv1alpha1.SelfNodeRemediation

			BeforeEach(func() {
				trusted = snrValid.DeepCopy()
				trusted.Namespace = "operator-ns"
				foreign = snrValid.DeepCopy()
				foreign.Namespace = "tenant-ns"
				waoNamespaced = snrValid.DeepCopy()
				waoNamespaced.Namespace = "openshift-workload-availability-eu"
			})

			It("allows create in the operator namespace", func() {
				_, err := validator.ValidateCreate(context.Background(), trusted)
				Expect(err).To(Succeed())
			})

			It("allows create in a trusted platform prefix namespace", func() {
				_, err := validator.ValidateCreate(context.Background(), waoNamespaced)
				Expect(err).To(Succeed())
			})

			It("denies create in a tenant namespace", func() {
				_, err := validator.ValidateCreate(context.Background(), foreign)
				Expect(err).To(MatchError(ContainSubstring("trusted namespaces")))
				Expect(err).To(MatchError(ContainSubstring("tenant-ns")))
			})

			It("denies update in a tenant namespace", func() {
				_, err := validator.ValidateUpdate(context.Background(), foreign.DeepCopy(), foreign)
				Expect(err).To(MatchError(ContainSubstring("trusted namespaces")))
			})

			It("allows update of a terminating foreign CR (finalizer cleanup exemption)", func() {
				now := metav1.Now()
				dying := foreign.DeepCopy()
				dying.DeletionTimestamp = &now
				_, err := validator.ValidateUpdate(context.Background(), dying, foreign)
				Expect(err).To(Succeed())
			})
		})

		Context("with a misconfigured validator", func() {
			It("fails closed without a trust", func() {
				_, err := (&SNRValidator{}).ValidateCreate(context.Background(), snrValid)
				Expect(err).To(MatchError(ContainSubstring("fail closed")))
				_, err = (&SNRValidator{}).ValidateUpdate(context.Background(), snrValid, snrValid)
				Expect(err).To(MatchError(ContainSubstring("fail closed")))
			})
		})

	})

})
