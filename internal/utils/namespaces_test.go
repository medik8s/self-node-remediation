package utils

import (
	"os"
	"testing"
)

func TestGetDeploymentNamespace(t *testing.T) {
	t.Setenv(deployNamespaceEnvVar, "test-operator-namespace")
	ns, err := GetDeploymentNamespace()
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if ns != "test-operator-namespace" {
		t.Fatalf("expected test-operator-namespace, got %q", ns)
	}
}

func TestGetDeploymentNamespaceFailClosed(t *testing.T) {
	testCases := []struct {
		name   string
		envVal string
	}{
		{name: "empty value", envVal: ""},
		{name: "blank value", envVal: "   "},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(deployNamespaceEnvVar, tc.envVal)
			if _, err := GetDeploymentNamespace(); err == nil {
				t.Fatal("expected an error for an empty/blank DEPLOYMENT_NAMESPACE (fail closed), got nil")
			}
		})
	}
	t.Run("unset", func(t *testing.T) {
		t.Setenv(deployNamespaceEnvVar, "")
		os.Unsetenv(deployNamespaceEnvVar)
		if _, err := GetDeploymentNamespace(); err == nil {
			t.Fatal("expected an error for an unset DEPLOYMENT_NAMESPACE (fail closed), got nil")
		}
	})
}
