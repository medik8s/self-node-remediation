package utils

import (
	"os"
	"strings"
	"testing"
)

func TestGetDeploymentNamespace(t *testing.T) {
	// Save and restore whatever the environment had set for the duration of
	// this test.
	previous, wasSet := os.LookupEnv("DEPLOYMENT_NAMESPACE")
	t.Cleanup(func() {
		if wasSet {
			os.Setenv("DEPLOYMENT_NAMESPACE", previous)
		} else {
			os.Unsetenv("DEPLOYMENT_NAMESPACE")
		}
	})

	t.Run("set to a namespace", func(t *testing.T) {
		t.Setenv("DEPLOYMENT_NAMESPACE", "operator-ns")
		ns, err := GetDeploymentNamespace()
		if err != nil || ns != "operator-ns" {
			t.Fatalf("got (%q, %v), want operator-ns", ns, err)
		}
	})

	t.Run("set to an empty string", func(t *testing.T) {
		t.Setenv("DEPLOYMENT_NAMESPACE", "")
		_, err := GetDeploymentNamespace()
		if err == nil {
			t.Fatal("expected an error for an empty value, got none")
		}
		if !strings.Contains(err.Error(), "non-empty") {
			t.Errorf("error %q should demand a non-empty value", err.Error())
		}
	})

	t.Run("set to whitespace only", func(t *testing.T) {
		t.Setenv("DEPLOYMENT_NAMESPACE", "   ")
		_, err := GetDeploymentNamespace()
		if err == nil {
			t.Fatal("expected an error for a whitespace-only value, got none")
		}
	})

	t.Run("unset", func(t *testing.T) {
		os.Unsetenv("DEPLOYMENT_NAMESPACE")
		_, err := GetDeploymentNamespace()
		if err == nil {
			t.Fatal("expected an error when unset, got none")
		}
		if !strings.Contains(err.Error(), "DEPLOYMENT_NAMESPACE") {
			t.Errorf("error %q should name the environment variable", err.Error())
		}
	})
}
