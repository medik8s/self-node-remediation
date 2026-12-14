package utils_test

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/medik8s/self-node-remediation/v5/internal/utils"
)

const deploymentNamespaceEnvVar = "DEPLOYMENT_NAMESPACE"

var _ = Describe("GetDeploymentNamespace", func() {

	var originalValue string
	var originalWasSet bool

	BeforeEach(func() {
		originalValue, originalWasSet = os.LookupEnv(deploymentNamespaceEnvVar)
	})

	AfterEach(func() {
		if originalWasSet {
			Expect(os.Setenv(deploymentNamespaceEnvVar, originalValue)).To(Succeed())
		} else {
			Expect(os.Unsetenv(deploymentNamespaceEnvVar)).To(Succeed())
		}
	})

	When("the env var is set to a non-empty value", func() {
		It("returns it", func() {
			Expect(os.Setenv(deploymentNamespaceEnvVar, "my-namespace")).To(Succeed())

			ns, err := utils.GetDeploymentNamespace()
			Expect(err).ToNot(HaveOccurred())
			Expect(ns).To(Equal("my-namespace"))
		})
	})

	When("the env var is unset", func() {
		It("returns an error", func() {
			Expect(os.Unsetenv(deploymentNamespaceEnvVar)).To(Succeed())

			_, err := utils.GetDeploymentNamespace()
			Expect(err).To(HaveOccurred())
		})
	})

	When("the env var is set to an empty string", func() {
		// A silent fallback here (e.g. treating "" as "no restriction") would disable the
		// SelfNodeRemediation namespace authorization boundary: client.InNamespace("") lists
		// across all namespaces rather than none, and the controller/webhook guards that key
		// off this value explicitly skip enforcement when it is empty. This must fail the
		// same way an unset value does, so the operator refuses to start rather than running
		// with that boundary silently disabled. See docs/security.md.
		It("returns an error, the same as when unset", func() {
			Expect(os.Setenv(deploymentNamespaceEnvVar, "")).To(Succeed())

			_, err := utils.GetDeploymentNamespace()
			Expect(err).To(HaveOccurred())
		})
	})
})
