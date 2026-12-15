package controllers

import (
	"errors"

	"github.com/medik8s/common/pkg/boundary"
)

// errGateNotWired is returned when a GatedReconciler runs without a gate.
// An operator that cannot enforce the trusted-namespace boundary must not
// reconcile at all: failing loudly here (crash-looping the manager) is the
// intended behavior, because main.go exits at startup when the gate cannot
// be built - reaching this error means the wiring was bypassed.
var errGateNotWired = errors.New("SNR reconciler is misconfigured: the trusted-namespace boundary gate is not wired (fail closed)")

// isUntrusted reports whether an error from boundary.Gate.Check means the
// object is in an untrusted namespace and should be ignored without a
// requeue.
func isUntrusted(err error) bool {
	return errors.Is(err, boundary.ErrUntrustedNamespace)
}
