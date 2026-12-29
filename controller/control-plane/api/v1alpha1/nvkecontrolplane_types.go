// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// NVKEControlPlaneSpec is the desired state of an NVKEControlPlane.
type NVKEControlPlaneSpec struct {
	// Replicas is the number of control plane Machines. It is a pointer so that an
	// explicit 0 survives serialization instead of being defaulted.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// Version is the Kubernetes version of the control plane, copied to each
	// Machine's spec.version.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^v\d+\.\d+\.\d+([-+].*)?$`
	Version string `json:"version,omitempty"`

	// MachineTemplate describes the Machines created for each replica.
	// +required
	MachineTemplate NVKEControlPlaneMachineTemplate `json:"machineTemplate,omitempty,omitzero"`

	// Lifecycle tunes how quickly the provider changes the control plane.
	// +optional
	// +kubebuilder:default={}
	Lifecycle NVKEControlPlaneLifecycle `json:"lifecycle,omitempty,omitzero"`

	// ControlPlaneEndpoint is the API server endpoint. Cluster API copies it to
	// the Cluster. It may be empty until the provider knows the endpoint.
	// +optional
	ControlPlaneEndpoint clusterv1.APIEndpoint `json:"controlPlaneEndpoint,omitempty,omitzero"`
}

// NVKEControlPlaneTemplateMetadata holds the labels and annotations propagated to the control plane Machines.
// It has the same fields as the Cluster API ObjectMeta. It is a local type so IsZero can treat allocated
// empty maps as empty, because omitzero alone would encode them as an object the schema rejects.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneTemplateMetadata struct {
	// Labels is a map of string keys and values that can be used to organize and categorize objects.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations is an unstructured key value map stored with a resource that may be set by external tools.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// IsZero reports whether the metadata carries no labels and no annotations. encoding/json uses it for omitzero.
func (m NVKEControlPlaneTemplateMetadata) IsZero() bool {
	return len(m.Labels) == 0 && len(m.Annotations) == 0
}

// NVKEControlPlaneMachineTemplate is the template for the control plane Machines.
type NVKEControlPlaneMachineTemplate struct {
	// ObjectMeta is propagated to the Machines in place.
	// +optional
	ObjectMeta NVKEControlPlaneTemplateMetadata `json:"metadata,omitempty,omitzero"`

	// Spec is the Machine configuration.
	// +required
	Spec NVKEControlPlaneMachineTemplateSpec `json:"spec,omitempty,omitzero"`
}

// NVKEControlPlaneMachineTemplateSpec is the Machine configuration.
type NVKEControlPlaneMachineTemplateSpec struct {
	// InfrastructureRef is the infrastructure machine template cloned for each
	// replica.
	// +required
	InfrastructureRef clusterv1.ContractVersionedObjectReference `json:"infrastructureRef,omitempty,omitzero"`

	// Deletion holds the timeouts applied when a Machine is deleted.
	// +optional
	Deletion clusterv1.MachineDeletionSpec `json:"deletion,omitempty,omitzero"`
}

// NVKEControlPlaneLifecycle tunes how the provider changes the control plane.
type NVKEControlPlaneLifecycle struct {
	// Provisioning paces the creation of new hosts.
	// +optional
	// +kubebuilder:default={}
	Provisioning NVKEControlPlaneProvisioning `json:"provisioning,omitempty,omitzero"`
}

// NVKEControlPlaneProvisioning paces the creation of new hosts.
type NVKEControlPlaneProvisioning struct {
	// MaxInFlight is the number of new hosts provisioned at once.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	MaxInFlight int32 `json:"maxInFlight,omitempty"`
}

// NVKEControlPlaneStatus is the observed state of an NVKEControlPlane.
type NVKEControlPlaneStatus struct {
	// Conditions describes the current state of the control plane.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the generation last observed by a reconciler.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Initialization reports the Cluster API contract's initialization signal.
	// +optional
	Initialization NVKEControlPlaneInitializationStatus `json:"initialization,omitempty,omitzero"`

	// Selector is the label selector, in string form, that matches the control
	// plane Machines. The scale subresource reads it.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Selector string `json:"selector,omitempty"`

	// Replicas is the number of non-terminated control plane Machines.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// ReadyReplicas is the number of control plane Machines that are ready.
	// +optional
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`

	// AvailableReplicas is the number of control plane Machines that are available.
	// +optional
	AvailableReplicas *int32 `json:"availableReplicas,omitempty"`

	// UpToDateReplicas is the number of control plane Machines that match the spec.
	// +optional
	UpToDateReplicas *int32 `json:"upToDateReplicas,omitempty"`

	// Version is the lowest Kubernetes version among the control plane Machines.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Version string `json:"version,omitempty"`

	// ExternalManagedControlPlane is true when the control plane hosts do not
	// register Node objects in the cluster, as with a standalone kubelet. Cluster
	// API reads it to skip the control plane node logic.
	// +optional
	ExternalManagedControlPlane *bool `json:"externalManagedControlPlane,omitempty"`
}

// NVKEControlPlaneInitializationStatus is the Cluster API initialization signal.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneInitializationStatus struct {
	// ControlPlaneInitialized is true once the control plane can accept requests.
	// +optional
	ControlPlaneInitialized *bool `json:"controlPlaneInitialized,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkecontrolplanes,scope=Namespaced,categories=cluster-api,shortName=nvkecp
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:metadata:labels=cluster.x-k8s.io/provider=control-plane-nvke
// +kubebuilder:metadata:labels=cluster.x-k8s.io/v1beta2=v1alpha1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NVKEControlPlane is the Schema for the nvkecontrolplanes API.
type NVKEControlPlane struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NVKEControlPlaneSpec   `json:"spec"`
	Status NVKEControlPlaneStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NVKEControlPlaneList contains a list of NVKEControlPlane.
type NVKEControlPlaneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKEControlPlane `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &NVKEControlPlane{}, &NVKEControlPlaneList{})
}

// GetConditions returns the conditions of the control plane.
func (cp *NVKEControlPlane) GetConditions() []metav1.Condition {
	return cp.Status.Conditions
}

// SetConditions sets the conditions of the control plane.
func (cp *NVKEControlPlane) SetConditions(conditions []metav1.Condition) {
	cp.Status.Conditions = conditions
}

var (
	_ runtime.Object = &NVKEControlPlane{}
	_ runtime.Object = &NVKEControlPlaneList{}
)
