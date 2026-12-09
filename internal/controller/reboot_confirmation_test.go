package controller

import (
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/medik8s/self-node-remediation/v5/api/v1alpha1"
)

func TestIsNodeRebootConfirmed(t *testing.T) {
	now := metav1.Now()
	testCases := []struct {
		name      string
		recorded  string
		confirmed *metav1.Time
		current   string
		expected  bool
	}{
		{name: "new boot ID", recorded: "boot-1", current: "boot-2", expected: true},
		{name: "same boot ID, the node did not reboot", recorded: "boot-1", current: "boot-1", expected: false},
		{name: "node reports no boot ID yet", recorded: "boot-1", current: "", expected: false},
		{name: "nothing recorded, a boot ID reported now, nothing to compare", recorded: "", current: "boot-1", expected: false},
		{name: "nothing recorded and nothing reported", recorded: "", current: "", expected: false},
		{name: "agent confirmed the reboot, boot ID unchanged", recorded: "boot-1", confirmed: &now, current: "boot-1", expected: true},
		{name: "agent confirmed the reboot, node not back yet", recorded: "boot-1", confirmed: &now, current: "", expected: true},
		{name: "nothing recorded, agent confirmed the reboot", recorded: "", confirmed: &now, current: "", expected: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status := v1alpha1.SelfNodeRemediationStatus{BeforeBootID: tc.recorded, NodeRebootConfirmedAt: tc.confirmed}
			if got := isNodeRebootConfirmed(status, tc.current); got != tc.expected {
				t.Errorf("recorded %q, confirmed %v, current %q: expected %v, got %v", tc.recorded, tc.confirmed != nil, tc.current, tc.expected, got)
			}
		})
	}
}

func TestIsRemediatedNode(t *testing.T) {
	testCases := []struct {
		name     string
		recorded string
		current  string
		expected bool
	}{
		{name: "same UID, the node the reboot was prepared for", recorded: "uid-1", current: "uid-1", expected: true},
		{name: "another UID, a node that replaced it under the same name", recorded: "uid-1", current: "uid-2", expected: false},
		{name: "nothing recorded, prepared by an older manager", recorded: "", current: "uid-1", expected: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status := v1alpha1.SelfNodeRemediationStatus{NodeUID: tc.recorded}
			node := &corev1.Node{}
			node.UID = types.UID(tc.current)
			if got := isRemediatedNode(status, node); got != tc.expected {
				t.Errorf("recorded %q, current %q: expected %v, got %v", tc.recorded, tc.current, tc.expected, got)
			}
		})
	}
}

func TestIsRebootProofRequired(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	testCases := []struct {
		name     string
		pinned   *bool
		armedNow bool
		expected bool
	}{
		{name: "not recorded, the option is off", pinned: nil, armedNow: false, expected: false},
		{name: "not recorded, the option is on", pinned: nil, armedNow: true, expected: true},
		{name: "prepared with the option on, turned off since", pinned: boolPtr(true), armedNow: false, expected: true},
		{name: "prepared with the option on, still on", pinned: boolPtr(true), armedNow: true, expected: true},
		{name: "prepared with the option off, turned on since", pinned: boolPtr(false), armedNow: true, expected: false},
		{name: "prepared with the option off, still off", pinned: boolPtr(false), armedNow: false, expected: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status := v1alpha1.SelfNodeRemediationStatus{RebootProofRequired: tc.pinned}
			snrConfig := &v1alpha1.SelfNodeRemediationConfig{}
			snrConfig.Spec.ArmWatchdogOnlyForReboot = tc.armedNow
			if got := isRebootProofRequired(status, snrConfig); got != tc.expected {
				t.Errorf("pinned %v, armed now %v: expected %v, got %v", tc.pinned, tc.armedNow, tc.expected, got)
			}
		})
	}
}

// TestWaitForNodeRebootedBeforeSafeTime covers the time before timeAssumedRebooted: proof of the reboot releases the
// node at once when proof is required, and nothing else does
func TestWaitForNodeRebootedBeforeSafeTime(t *testing.T) {
	now := metav1.Now()
	testCases := []struct {
		name          string
		proofRequired bool
		currentUID    string
		currentBootID string
		confirmed     *metav1.Time
		expectRelease bool
	}{
		{name: "proof required, new boot ID", proofRequired: true, currentUID: "uid-1", currentBootID: "boot-2", expectRelease: true},
		{name: "proof required, agent confirmed the reboot", proofRequired: true, currentUID: "uid-1", currentBootID: "boot-1", confirmed: &now, expectRelease: true},
		{name: "proof required, boot ID unchanged", proofRequired: true, currentUID: "uid-1", currentBootID: "boot-1", expectRelease: false},
		{name: "proof required, new boot ID on a node that replaced it under the same name", proofRequired: true, currentUID: "uid-2", currentBootID: "boot-2", expectRelease: false},
		{name: "proof not required, new boot ID, the safe time alone decides", proofRequired: false, currentUID: "uid-1", currentBootID: "boot-2", expectRelease: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &SelfNodeRemediationReconciler{logger: logr.Discard()}
			safeTime := metav1.NewTime(time.Now().Add(time.Hour))
			preReboot := string(preRebootCompletedPhase)
			snr := &v1alpha1.SelfNodeRemediation{}
			snr.Status = v1alpha1.SelfNodeRemediationStatus{
				Phase:                 &preReboot,
				TimeAssumedRebooted:   &safeTime,
				BeforeBootID:          "boot-1",
				NodeUID:               "uid-1",
				NodeRebootConfirmedAt: tc.confirmed,
			}
			node := &corev1.Node{}
			node.UID = types.UID(tc.currentUID)
			node.Status.NodeInfo.BootID = tc.currentBootID
			snrConfig := &v1alpha1.SelfNodeRemediationConfig{}
			snrConfig.Spec.RequireBootIDChange = tc.proofRequired

			result, err := r.waitForNodeRebooted(node, snr, snrConfig)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			released := *snr.Status.Phase == string(rebootCompletedPhase)
			if released != tc.expectRelease {
				t.Errorf("expected release %v, got phase %q", tc.expectRelease, *snr.Status.Phase)
			}
			if tc.expectRelease {
				return
			}
			if result.RequeueAfter <= 0 {
				t.Errorf("a node that is not released must be looked at again, got %v", result.RequeueAfter)
			}
			// nodes are not watched: with proof required the manager must look for it before the safe time ends
			if tc.proofRequired && result.RequeueAfter > BootIDRecheckInterval {
				t.Errorf("expected a recheck within %v, got %v", BootIDRecheckInterval, result.RequeueAfter)
			}
			if !tc.proofRequired && result.RequeueAfter <= BootIDRecheckInterval {
				t.Errorf("without proof required the wait is the safe time, got %v", result.RequeueAfter)
			}
		})
	}
}
