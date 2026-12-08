// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Control-plane classes define operator policy for control-plane sizing and replacement.

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ControlPlaneClassSpec configures the control plane of clusters selecting this class.
// +kubebuilder:validation:XValidation:rule="self.controlPlane.replicas > 1 || self.rollout.strategy.rollingUpdate.maxSurge == 1",message="single-replica control planes require maxSurge 1"
// +nvke:catalog:view
type ControlPlaneClassSpec struct {
	// Control plane settings specify capacity and machine configuration.
	// +nvke:catalog:include
	ControlPlane ControlPlaneClassConfig `json:"controlPlane"`
	// Rollout controls replacement of control-plane nodes.
	Rollout ControlPlaneClassRollout `json:"rollout"`
	// Lifecycle controls catalog discovery and communicates support.
	// +optional
	// +kubebuilder:default={}
	// +nvke:catalog:include
	Lifecycle ReleaseLifecycle `json:"lifecycle"`
}

// ControlPlaneClassConfig defines control-plane sizing and machine settings.
type ControlPlaneClassConfig struct {
	// Replicas is the desired number of control-plane nodes.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +nvke:catalog:include
	Replicas *int32 `json:"replicas"`
	// Instance type preferences list provider-native identifiers in preference order.
	// NICo uses instance-type UUIDs. Providers who use instance-type strings may also use this field.
	// The deployment selects the provider and site used to interpret these values.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	InstanceTypePreferences []string `json:"instanceTypePreferences"`
	// System reserved memory reserves memory for system daemons on each control-plane node.
	// Zero requests no reservation.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).compareTo(quantity('0')) >= 0",message="systemReservedMemory must be a nonnegative Kubernetes quantity"
	SystemReservedMemory string `json:"systemReservedMemory"`
}

// ControlPlaneClassRollout configures automatic replacement of control-plane nodes.
// Consumers must keep downstream automatic replacement enabled.
type ControlPlaneClassRollout struct {
	// Strategy controls replacement order and capacity.
	Strategy ControlPlaneClassRolloutStrategy `json:"strategy"`
}

// ControlPlaneClassRolloutStrategy selects how control-plane nodes are replaced.
type ControlPlaneClassRolloutStrategy struct {
	// Type selects the replacement strategy. Only RollingUpdate is supported.
	// +kubebuilder:validation:Enum=RollingUpdate
	Type string `json:"type"`
	// Rolling update bounds additional capacity during replacement.
	RollingUpdate ControlPlaneClassRollingUpdate `json:"rollingUpdate"`
}

// ControlPlaneClassRollingUpdate bounds capacity while replacing nodes incrementally.
type ControlPlaneClassRollingUpdate struct {
	// Maximum surge is the number of extra nodes allowed during replacement.
	// Zero removes first. One waits for healthy replacement capacity before removal.
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	MaxSurge int32 `json:"maxSurge"`
}

// ControlPlaneClass is operator-published control-plane policy selected by NVKECluster.
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')",message="resource names must not use the reserved UID format"
// +kubebuilder:resource:scope=Cluster,path=controlplaneclasses,singular=controlplaneclass
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=".spec.controlPlane.replicas"
// +nvke:public:name=PublicControlPlaneClass
// +nvke:public:path=/v1/control-plane-classes
// +nvke:public:metadata=name,creationTimestamp,deletionTimestamp,uid
type ControlPlaneClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ControlPlaneClassSpec `json:"spec"`
}

// ControlPlaneClassList is a list of published control-plane classes.
// +kubebuilder:object:root=true
type ControlPlaneClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ControlPlaneClass `json:"items"`
}

// init registers class resources so Kubernetes clients can encode and decode them.
func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ControlPlaneClass{}, &ControlPlaneClassList{})
		return nil
	})
}
