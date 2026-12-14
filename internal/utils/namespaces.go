package utils

import (
	"fmt"
	"os"
)

// GetDeploymentNamespace returns the Namespace this operator is deployed on.
//
// This value is also the authorization boundary for SelfNodeRemediation CRs (see
// docs/security.md): only CRs created in this namespace are honored. An unset or empty
// value must therefore be rejected rather than tolerated — silently falling back to "no
// namespace" would disable that boundary (e.g. an empty client.InNamespace("") list is a
// cluster-wide list, not a scoped one), reintroducing the privilege-escalation path the
// restriction exists to close. Callers are expected to treat an error here as fatal at
// startup.
func GetDeploymentNamespace() (string, error) {
	// deployNamespaceEnvVar is the constant for env variable DEPLOYMENT_NAMESPACE
	// which specifies the namespace the operator is deployed in.
	var deployNamespaceEnvVar = "DEPLOYMENT_NAMESPACE"

	ns, found := os.LookupEnv(deployNamespaceEnvVar)
	if !found || ns == "" {
		return "", fmt.Errorf("%s must be set to a non-empty value", deployNamespaceEnvVar)
	}
	return ns, nil
}
