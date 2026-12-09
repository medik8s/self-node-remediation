/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AutomaticRemediationStrategy         = RemediationStrategyType("Automatic")
	ResourceDeletionRemediationStrategy  = RemediationStrategyType("ResourceDeletion")
	OutOfServiceTaintRemediationStrategy = RemediationStrategyType("OutOfServiceTaint")
	DefaultRemediationStrategy           = AutomaticRemediationStrategy
)

type ConditionType string

const (
	// ProcessingConditionType is the condition type used to signal NHC the remediation status
	ProcessingConditionType ConditionType = "Processing"
	// SucceededConditionType is the condition type used to signal NHC whether the remediation was successful or not
	SucceededConditionType ConditionType = "Succeeded"
	// DisabledConditionType is the condition type used to signal SNR is disabled
	DisabledConditionType ConditionType = "Disabled"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

type RemediationStrategyType string

// SelfNodeRemediationSpec defines the desired state of SelfNodeRemediation
type SelfNodeRemediationSpec struct {
	//RemediationStrategy is the remediation method for unhealthy nodes.
	//Currently, it could be either "Automatic", "OutOfServiceTaint" or "ResourceDeletion".
	//ResourceDeletion will iterate over all pods and VolumeAttachment related to the unhealthy node and delete them.
	//OutOfServiceTaint will add the out-of-service taint which is a new well-known taint "node.kubernetes.io/out-of-service"
	//that enables automatic deletion of pv-attached pods on failed nodes, "out-of-service" taint is only supported on clusters with k8s version 1.26+ or OCP/OKD version 4.13+.
	// Automatic will choose the most appropriate strategy during runtime.
	// +kubebuilder:default:="Automatic"
	// +kubebuilder:validation:Enum=Automatic;ResourceDeletion;OutOfServiceTaint
	RemediationStrategy RemediationStrategyType `json:"remediationStrategy,omitempty"`
}

// SelfNodeRemediationStatus defines the observed state of SelfNodeRemediation
type SelfNodeRemediationStatus struct {
	//TimeAssumedRebooted is the time by then the unhealthy node assumed to be rebooted
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	TimeAssumedRebooted *metav1.Time `json:"timeAssumedRebooted,omitempty"`

	// BeforeBootID is the boot ID the node reported (status.nodeInfo.bootID) when the reboot was prepared: the boot
	// the node was running when the remediation started. A different boot ID later proves that the node rebooted.
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	BeforeBootID string `json:"beforeBootID,omitempty"`

	// NodeUID is the UID of the Node object (metadata.uid) when the reboot was prepared. A Node object with the same
	// name but a different UID is another node: its boot ID and its agent's uptime say nothing about the reboot of
	// the node this remediation was prepared for, so neither releases its workloads.
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	NodeUID string `json:"nodeUID,omitempty"`

	// NodeRebootConfirmedAt is set by the node's own agent when it finds that the node booted after this remediation
	// was created (the node's uptime is shorter than the remediation's age), so no further reboot is needed.
	// With requireBootIDChange it proves the reboot when a boot ID change cannot, for example when the node rebooted
	// before its boot ID was recorded. It is the weaker of the two proofs: it is the agent reporting its own uptime,
	// while a boot ID change is reported by the Node itself.
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	NodeRebootConfirmedAt *metav1.Time `json:"nodeRebootConfirmedAt,omitempty"`

	// RebootProofRequired records whether armWatchdogOnlyForReboot was on when the reboot was prepared. The agent
	// DaemonSet is rendered from the configuration, so it tells whether the node's agent kept the watchdog closed,
	// which means that a node whose agent died was not reset: this remediation then waits for proof of the reboot
	// (a boot ID different from beforeBootID, or nodeRebootConfirmedAt when none was recorded) whatever the
	// configuration says later, so that turning the option off does not release a node that may still be running.
	// Unset on a remediation prepared by an older manager, which follows the current configuration.
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	RebootProofRequired *bool `json:"rebootProofRequired,omitempty"`

	// Phase represents the current phase of remediation,
	// One of: TBD
	// +optional
	//+operator-sdk:csv:customresourcedefinitions:type=status
	Phase *string `json:"phase,omitempty"`

	// LastError captures the last error that occurred during remediation.
	// If no error occurred it would be empty
	//+operator-sdk:csv:customresourcedefinitions:type=status
	LastError string `json:"lastError,omitempty"`

	// +operator-sdk:csv:customresourcedefinitions:type=status,displayName="conditions",xDescriptors="urn:alm:descriptor:com.tectonic.ui:conditions"
	// Represents the observations of a SelfNodeRemediation's current state.
	// Known .status.conditions.type are: "Processing"
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName=snr;snremediation

// SelfNodeRemediation is the Schema for the selfnoderemediations API
// +operator-sdk:csv:customresourcedefinitions:resources={{"SelfNodeRemediation","v1alpha1","selfnoderemediations"}}
type SelfNodeRemediation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SelfNodeRemediationSpec   `json:"spec,omitempty"`
	Status SelfNodeRemediationStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// SelfNodeRemediationList contains a list of SelfNodeRemediation
type SelfNodeRemediationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SelfNodeRemediation `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SelfNodeRemediation{}, &SelfNodeRemediationList{})
}
