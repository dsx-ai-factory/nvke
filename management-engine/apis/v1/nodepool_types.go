// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// This file defines worker node pool configuration and observed status.

package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Node pool configures a named group of machines that join the cluster as worker nodes.
type NodePool struct {
	// Name uniquely identifies this pool within the cluster, including across updates.
	Name ResourceName `json:"name"`
	// Instance type selects the machine type used by the pool and cannot change after creation.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceType is immutable"
	InstanceType ResourceName `json:"instanceType"`
	// Replicas is the required number of nodes requested for this pool. Zero requests no nodes.
	// +required
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas"`
	// VPC subnet ID identifies an existing subnet within spec.network.vpcID for this pool's nodes.
	// +kubebuilder:validation:Format=uuid
	// +kubebuilder:validation:MaxLength=36
	VPCSubnetID string `json:"vpcSubnetID"`
	// Node profile selects the machine image and startup configuration as <profile>:<tag>.
	NodeProfile NodeProfileReference `json:"nodeProfile"`
	// User parameters configure labels and taints for the pool's nodes.
	// +optional
	UserParams *UserParams `json:"userParams,omitempty"`
	// Rollout limits selection of outdated nodes for replacement after node profile changes.
	// Omitting rollout stops new selections once the change is applied. Already-selected nodes may still be replaced.
	// Scaling and fault remediation are unaffected.
	// +optional
	Rollout *Rollout `json:"rollout,omitempty"`
}

// Rollout configures the selection budget for downstream worker replacement.
type Rollout struct {
	// Strategy selects the replacement-selection policy.
	Strategy RolloutStrategy `json:"strategy"`
}

// RolloutStrategy selects the replacement-selection policy.
type RolloutStrategy struct {
	// Type of rollout strategy. Only RollingUpdate is supported.
	// +kubebuilder:validation:Enum=RollingUpdate
	Type       string     `json:"type"`
	Disruption Disruption `json:"disruption"`
}

// Disruption governs new replacement selections, not a guarantee of workload availability.
type Disruption struct {
	// Budgets apply the smallest continuous limit. Percentages use desired replicas and round up.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Budgets []DisruptionBudget `json:"budgets"`
}

// Disruption budget continuously limits new replacement selections.
type DisruptionBudget struct {
	// Nodes is a nonnegative count or a percentage from 0% to 100% of desired replicas, rounded up.
	// Zero stops only new replacement selections after the policy is applied. Existing work may proceed.
	// +kubebuilder:validation:MaxLength=10
	// +kubebuilder:validation:Pattern=`^((0|[1-9][0-9]*)|([0-9]|[1-9][0-9]|100)%)$`
	// +kubebuilder:validation:XValidation:rule="self.endsWith('%') || int(self) <= 2147483647",message="node count must not exceed 2147483647"
	Nodes string `json:"nodes"`
	// Scheduled windows are deferred until selection and replacement can be coordinated.
	// Schedule string `json:"schedule,omitempty"`
	// Duration string `json:"duration,omitempty"`
}

// NodeProfileReference identifies a node profile and version as <profile>:<tag>.
// +kubebuilder:validation:MaxLength=382
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`
// +kubebuilder:validation:XValidation:rule="self.split(':')[0].size() <= 253",message="profile name must be at most 253 characters"
type NodeProfileReference string

// UserParams configures labels and taints for nodes in a pool.
type UserParams struct {
	// Labels specifies node labels. The prefixes nvke.nvidia.com, nke.nvidia.com, kubernetes.io,
	// k8s.io and their subdomains are reserved.
	// +optional
	// +kubebuilder:validation:MaxProperties=128
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.size() <= 317 && k.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$') && (k.split('/').size() == 1 ? k.size() <= 63 : k.split('/')[0].size() <= 253 && k.split('/')[1].size() <= 63))",message="label keys must be Kubernetes qualified names"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.matches('(^|[.])(nvke[.]nvidia[.]com|nke[.]nvidia[.]com|kubernetes[.]io|k8s[.]io)/'))",message="platform label prefixes are reserved"
	Labels map[string]LabelValue `json:"labels,omitempty"`
	// Taints specifies node taints that control which pods can be scheduled on these nodes.
	// +optional
	// +listType=map
	// +listMapKey=key
	// +listMapKey=effect
	// +kubebuilder:validation:MaxItems=64
	Taints []NodeTaint `json:"taints,omitempty"`
}

// Node pool status reports the observed state of a cluster's node pool.
type NodePoolStatus struct {
	// Name identifies the corresponding pool in the cluster configuration.
	Name ResourceName `json:"name"`
	// Conditions report pool readiness and progress, with details in reason and message.
	// Each condition's observed generation refers to the cluster's configuration revision.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []NodePoolCondition `json:"conditions,omitempty"`
	// Replicas is the observed number of nodes in the pool. Omitted means unknown.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`
	// Ready replicas is the number of nodes that are ready. Omitted means unknown.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`
	// Updated replicas is the number of nodes matching the requested pool configuration.
	// Omitted means unknown.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpdatedReplicas *int32 `json:"updatedReplicas,omitempty"`
	// ID is the provisioned node pool's unique identifier.
	// +optional
	// +kubebuilder:validation:Format=uuid
	ID string `json:"id,omitempty"`
	// Current release identifies the worker release configured for this node pool.
	// +optional
	CurrentRelease *ReleaseReference `json:"currentRelease,omitempty"`
}

// Node pool condition reports pool state without a transition timestamp.
type NodePoolCondition struct {
	// Type of condition in CamelCase or in foo.example.com/CamelCase.
	// +kubebuilder:validation:MaxLength=316
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$`
	Type string `json:"type"`
	// Status of the condition, one of True, False, Unknown.
	// +kubebuilder:validation:Enum=True;False;Unknown
	Status metav1.ConditionStatus `json:"status"`
	// Observed generation represents the generation of the cluster that the condition was set based upon.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Reason contains a programmatic identifier indicating the reason for the condition's last transition.
	// The value should be a CamelCase string.
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`
	Reason string `json:"reason"`
	// Message is a human readable message indicating details about the transition.
	// +kubebuilder:validation:MaxLength=32768
	Message string `json:"message"`
}

// GetConditions returns the pool's conditions for CAPI condition aggregation.
func (p NodePoolStatus) GetConditions() []metav1.Condition {
	conditions := make([]metav1.Condition, len(p.Conditions))
	for i, condition := range p.Conditions {
		conditions[i] = metav1.Condition{
			Type:               condition.Type,
			Status:             condition.Status,
			ObservedGeneration: condition.ObservedGeneration,
			Reason:             condition.Reason,
			Message:            condition.Message,
		}
	}
	return conditions
}

// SetConditions updates the pool's conditions for CAPI condition helpers.
func (p *NodePoolStatus) SetConditions(conditions []metav1.Condition) {
	p.Conditions = make([]NodePoolCondition, len(conditions))
	for i, condition := range conditions {
		p.Conditions[i] = NodePoolCondition{
			Type:               condition.Type,
			Status:             condition.Status,
			ObservedGeneration: condition.ObservedGeneration,
			Reason:             condition.Reason,
			Message:            condition.Message,
		}
	}
}

// GetName identifies the pool in CAPI aggregate condition messages.
func (p NodePoolStatus) GetName() string {
	return string(p.Name)
}

// GetLabels returns nil because embedded node pool status has no resource labels.
func (p NodePoolStatus) GetLabels() map[string]string {
	return nil
}

// Label value follows Kubernetes label value syntax.
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
type LabelValue string

// Node taint uses Kubernetes label and scheduling conventions.
type NodeTaint struct {
	// Key is the taint key to be applied to a node. It is a Kubernetes label or taint key, with an optional DNS prefix.
	Key QualifiedName `json:"key"`
	// Value is the taint value corresponding to the taint key.
	// +optional
	Value LabelValue `json:"value,omitempty"`
	// Effect is the effect of the taint on pods that do not tolerate the taint.
	// Valid effects are NoSchedule, PreferNoSchedule and NoExecute.
	// +kubebuilder:validation:Enum=NoSchedule;PreferNoSchedule;NoExecute
	Effect string `json:"effect"`
}
