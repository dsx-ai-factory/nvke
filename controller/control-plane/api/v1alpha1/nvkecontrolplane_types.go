// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// NVKEControlPlaneSpec is the desired state of an NVKEControlPlane.
type NVKEControlPlaneSpec struct{}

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
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkecontrolplanes,scope=Namespaced,categories=cluster-api,shortName=nvkecp
// +kubebuilder:subresource:status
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
