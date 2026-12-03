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
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

const (
	ConfigCRName                   = "self-node-remediation-config"
	defaultWatchdogPath            = "/dev/watchdog"
	defaultIsSoftwareRebootEnabled = true
	defaultMinPeersForRemediation  = 1
)

// SelfNodeRemediationConfigSpec defines the desired state of SelfNodeRemediationConfig
type SelfNodeRemediationConfigSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// WatchdogFilePath is the watchdog file path that should be available on each node, e.g. /dev/watchdog.
	// +kubebuilder:default=/dev/watchdog
	// +optional
	WatchdogFilePath string `json:"watchdogFilePath,omitempty"`

	// SafeTimeToAssumeNodeRebootedSeconds is the time after which the healthy self node remediation
	// agents will assume the unhealthy node has been rebooted, and it is safe to recover affected workloads.
	// This is extremely important as starting replacement Pods while they are still running on the failed
	// node will likely lead to data corruption and violation of run-once semantics.
	// In an effort to prevent this, the operator ignores values lower than a minimum calculated from the
	// ApiCheckInterval, ApiServerTimeout, MaxApiErrorThreshold, PeerDialTimeout, and PeerRequestTimeout fields,
	// and the unhealthy node's individual watchdog timeout.
	// +optional
	SafeTimeToAssumeNodeRebootedSeconds *int `json:"safeTimeToAssumeNodeRebootedSeconds,omitempty"`

	// The timeout for api-server connectivity check.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="5s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	PeerApiServerTimeout *metav1.Duration `json:"peerApiServerTimeout,omitempty"`

	// The frequency for api-server connectivity check.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="15s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// the frequency for api-server connectivity check
	// +optional
	ApiCheckInterval *metav1.Duration `json:"apiCheckInterval,omitempty"`

	// The frequency for updating peers.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="15m"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	PeerUpdateInterval *metav1.Duration `json:"peerUpdateInterval,omitempty"`

	// Timeout for each api-connectivity check.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="5s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	ApiServerTimeout *metav1.Duration `json:"apiServerTimeout,omitempty"`

	// Timeout for establishing connection to peer.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="5s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	PeerDialTimeout *metav1.Duration `json:"peerDialTimeout,omitempty"`

	// Timeout for each peer request.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="7s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	PeerRequestTimeout *metav1.Duration `json:"peerRequestTimeout,omitempty"`

	// How long to keep waiting for peer responses before concluding the node is isolated
	// and self-fencing. Peers are contacted in batches, so on large clusters the time to
	// finish all batches can exceed the default, and a node may fence itself before its
	// peers have had a chance to answer. Raising this trades isolation-fencing latency for
	// resistance to slow or unanswered peer requests.
	// Valid time units are "ms", "s", "m", "h".
	// +kubebuilder:default:="30s"
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
	// +kubebuilder:validation:Type:=string
	// +optional
	MaxTimeForNoPeersResponse *metav1.Duration `json:"maxTimeForNoPeersResponse,omitempty"`

	// After this threshold, the node will start contacting its peers.
	// +kubebuilder:default:=3
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxApiErrorThreshold int `json:"maxApiErrorThreshold,omitempty"`

	// IsSoftwareRebootEnabled indicates whether self node remediation agent will do software reboot,
	// if the watchdog device can not be used or will use watchdog only,
	// without a fallback to software reboot.
	// +kubebuilder:default=true
	// +optional
	IsSoftwareRebootEnabled bool `json:"isSoftwareRebootEnabled,omitempty"`

	// ArmWatchdogOnlyForReboot makes the agent keep the node's watchdog device closed until a reboot is decided or
	// requested. At start the agent still looks for the device (loading softdog when there is none), publishes its
	// timeout and marks the node as reboot capable; it opens the device, without feeding it, only when it has to
	// reboot the node. A killed or crashed agent then never resets its node.
	// Mind that this accidental reset is also what fences a node whose agent died after the manager prepared its
	// reboot: with the device closed, such a node may still be running when the safe time to assume it rebooted
	// has passed. This is why the option requires RequireBootIDChange, which releases the node's workloads only
	// once the node proves that it rebooted; the webhook refuses armWatchdogOnlyForReboot without it. Together they
	// are one option: the watchdog is armed only for the reboot, and the workloads are released only on proof of
	// the reboot. To turn the option off, turn this field off first and let the agent DaemonSet roll out, so that
	// every agent arms the watchdog again, before turning RequireBootIDChange off; the webhook refuses both in one
	// update. A remediation prepared while this field is on records that (status.rebootProofRequired) and keeps
	// waiting for proof of the reboot whatever this field says later; the rollout wait is for the remediations
	// prepared after this field is turned off on nodes whose agent still runs the old template, which keeps the
	// watchdog closed.
	// +optional
	ArmWatchdogOnlyForReboot bool `json:"armWatchdogOnlyForReboot,omitempty"`

	// EndpointHealthCheckUrl is an url that self node remediation agents which run on control-plane node will try to access when they can't contact their peers.
	// This is a part of self diagnostics which will decide whether the node should be remediated or not.
	// It will be ignored when empty (which is the default).
	// +optional
	EndpointHealthCheckUrl string `json:"endpointHealthCheckUrl,omitempty"`

	// PreferredAddressTypes is a list of node address types, that self node remediation agents which run on control-plane nodes will use to try to access the kubelet if they can't contact their peers.
	// Takes the values accepted on `node.status.addresses.type`, or the special value `"NodeName"`, in which case the node's `metadata.name` will be used.
	// Addresses are currently only read on startup, so a pod restart is required if node addresses change.
	// This is a part of self diagnostics which will decide whether the node should be remediated or not.
	// If empty, it will be equivalent to ["NodeName"] (the previous behaviour).
	// +optional
	// +kubebuilder:validation:items:Enum=NodeName;Hostname;InternalDNS;ExternalDNS;InternalIP;ExternalIP
	PreferredAddressTypes []string `json:"preferredAddressTypes,omitempty"`

	// HostPort is used for internal communication between SNR agents.
	// +kubebuilder:default:=30001
	// +kubebuilder:validation:Minimum=1
	// +optional
	HostPort int `json:"hostPort,omitempty"`

	// CustomDsTolerations allows to add custom tolerations snr agents that are running on the ds in order to support remediation for different types of nodes.
	// +optional
	CustomDsTolerations []v1.Toleration `json:"customDsTolerations,omitempty"`

	// CustomDsNodeSelectorRequirements allows to add custom nodeSelector terms to already defined matchExpressions for snr agents
	// that are running on the ds in order to support remediation for different types of nodes selected based on custom labels.
	// +optional
	CustomDsNodeSelectorRequirements []v1.NodeSelectorRequirement `json:"customDsNodeSelectorRequirements,omitempty"`

	// Minimum number of peer workers/control nodes to attempt to contact before deciding if node is unhealthy or not
	//	if set to zero, no other peers will be required to be present for remediation action to occur when this
	//	node has lost API server access.  If an insufficient number of peers are found, we will not attempt to ask
	//	any peer nodes (if present) whether they see that the current node has been marked unhealthy with a
	//	SelfNodeRemediation CR
	// +kubebuilder:default:=1
	// +kubebuilder:validation:Minimum=0
	MinPeersForRemediation int `json:"minPeersForRemediation,omitempty"`

	// PeerTopologyKey is the name of a node label that identifies the failure domain a node belongs to
	// (e.g. "topology.kubernetes.io/zone"). When set, an "API server unreachable" answer coming from a peer
	// located in the same failure domain as the node running the agent is not taken as evidence that the node
	// is not isolated, because such a peer shares the same network fate. This lets a whole failure domain that
	// got partitioned from the rest of the cluster detect its isolation and self-remediate, instead of its
	// nodes keeping each other alive.
	// Answers of type "healthy" or "unhealthy" are always taken into account, whatever the domain of the peer.
	// Same-domain answers are only ignored when a strict majority of the control plane nodes is located outside of
	// the node's failure domain, since only then can an API server with quorum run on the other side of a partition
	// and recover the node's workloads. A failure domain holding at least half of the control plane nodes therefore
	// never self-remediates because of this setting when it loses the API server.
	// The behavior is unchanged when this field is empty, when the node has no such label, or when the peers
	// located outside of the node's own failure domain are fewer than MinPeersForRemediation or absent (e.g.
	// single-domain clusters): only their answers would be counted, so MinPeersForRemediation applies to them.
	// +optional
	PeerTopologyKey string `json:"peerTopologyKey,omitempty"`

	// RequireBootIDChange makes the manager release an unhealthy node's workloads only once the node proves that it
	// rebooted: its status.nodeInfo.bootID must differ from the one recorded when the reboot was prepared. The proof
	// releases the workloads as soon as it is there, also before the safe time to assume the node rebooted has passed,
	// and the safe time alone never does. Without this setting, the workloads are released on the safe time alone, so
	// a node that is still running at that time (a reboot that failed, an agent that died after the reboot was
	// prepared) can end up running the same workload twice. With it, a node that never comes back keeps its workloads
	// until NodeHealthCheck times the remediation out, so someone has to act on it.
	// ArmWatchdogOnlyForReboot requires this setting: with the watchdog device closed until a reboot is decided, this
	// gate is what holds the workloads of a node whose agent died after its reboot was prepared and that never
	// rebooted. A node that reports no boot ID is released only by its agent's confirmation
	// (status.nodeRebootConfirmedAt), never by the safe time alone.
	// +optional
	RequireBootIDChange bool `json:"requireBootIDChange,omitempty"`
}

// SelfNodeRemediationConfigStatus defines the observed state of SelfNodeRemediationConfig
type SelfNodeRemediationConfigStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName=snrc;snrconfig

// SelfNodeRemediationConfig is the Schema for the selfnoderemediationconfigs API in which a user can configure the self node remediation agents
// +operator-sdk:csv:customresourcedefinitions:resources={{"SelfNodeRemediationConfig","v1alpha1","selfnoderemediationconfigs"}}
type SelfNodeRemediationConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SelfNodeRemediationConfigSpec   `json:"spec,omitempty"`
	Status SelfNodeRemediationConfigStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// SelfNodeRemediationConfigList contains a list of SelfNodeRemediationConfig
type SelfNodeRemediationConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SelfNodeRemediationConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SelfNodeRemediationConfig{}, &SelfNodeRemediationConfigList{})
}

func NewDefaultSelfNodeRemediationConfig() SelfNodeRemediationConfig {
	return SelfNodeRemediationConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: ConfigCRName,
		},
		Spec: SelfNodeRemediationConfigSpec{
			WatchdogFilePath:        defaultWatchdogPath,
			IsSoftwareRebootEnabled: defaultIsSoftwareRebootEnabled,
		},
	}
}
