package v1alpha1

import (
	"fmt"
	"os"
	"strings"
)

// TrustedNamespacePrefix is the platform namespace prefix that remediation
// CRs are honored from, alongside the operator's own deployment namespace.
const TrustedNamespacePrefix = "openshift-workload-availability"

// deploymentNamespace returns the operator's own namespace from the
// DEPLOYMENT_NAMESPACE environment variable. An empty value means the
// trust source is unknown; every namespace is rejected (fail closed).
func deploymentNamespace() string {
	return strings.TrimSpace(os.Getenv("DEPLOYMENT_NAMESPACE"))
}

// ValidateTrustedNamespace rejects a create or update of a SelfNodeRemediation
// CR outside the trusted namespaces (CVE-2026-133354 / RHSB-2026-022):
// the operator's own namespace plus the openshift-workload-availability
// prefix. It is the admission-time prevention layer; the API server calls
// it synchronously on every create and update, so the CR never reaches
// storage when denied.
func ValidateTrustedNamespace(kind, name, namespace string) error {
	deployNs := deploymentNamespace()
	if deployNs == "" {
		return fmt.Errorf("%s %q is only allowed to be created in trusted namespaces but the operator's deployment namespace is unknown (DEPLOYMENT_NAMESPACE must be set)", kind, name)
	}
	if namespace != deployNs && !strings.HasPrefix(namespace, TrustedNamespacePrefix) {
		return fmt.Errorf("%s %q is only allowed to be created in trusted namespaces: %s, %s-* (got namespace %q)",
			kind, name, deployNs, TrustedNamespacePrefix, namespace)
	}
	return nil
}
