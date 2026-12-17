package utils

import (
	"fmt"
	"os"
	"strings"
)

// deployNamespaceEnvVar is the constant for env variable DEPLOYMENT_NAMESPACE
// which specifies the Namespace this operator is deployed in. Operators
// typically inject it via "fieldRef: metadata.namespace".
var deployNamespaceEnvVar = "DEPLOYMENT_NAMESPACE"

// GetDeploymentNamespace returns the Namespace this operator is deployed on.
//
// It fails closed: an unset, empty, or blank value is an error. The namespace
// is the anchor of the trusted-namespace security boundary (see
// github.com/medik8s/common/pkg/boundary); an operator that cannot determine
// its own namespace must refuse to run rather than run with the boundary
// disabled. The old behavior of treating an empty value as "cluster scope"
// silently disabled that boundary and is intentionally gone.
func GetDeploymentNamespace() (string, error) {
	ns, found := os.LookupEnv(deployNamespaceEnvVar)
	if !found {
		return "", fmt.Errorf("%s must be set", deployNamespaceEnvVar)
	}
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return "", fmt.Errorf("%s must be set to a non-empty value (fail closed: refusing to run with an undeterminable trusted-namespace boundary)", deployNamespaceEnvVar)
	}
	return ns, nil
}
