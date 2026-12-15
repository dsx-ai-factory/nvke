// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NVKEConfigSpec defines the desired state of NVKEConfig.
type NVKEConfigSpec struct{}

// NVKEConfigStatus defines the observed state of NVKEConfig.
type NVKEConfigStatus struct {
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	Initialization NVKEConfigInitializationStatus `json:"initialization,omitempty,omitzero"`

	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	DataSecretName string `json:"dataSecretName,omitempty"`

	// +optional
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// NVKEConfigInitializationStatus observes the NVKEConfig initialization contract.
// +kubebuilder:validation:MinProperties=1
type NVKEConfigInitializationStatus struct {
	// +optional
	DataSecretCreated *bool `json:"dataSecretCreated,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkeconfigs,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=".metadata.labels['cluster.x-k8s.io/cluster-name']",description="Cluster"
// +kubebuilder:printcolumn:name="DataSecretCreated",type="string",JSONPath=".status.initialization.dataSecretCreated",description="Bootstrap data secret is created"
// +kubebuilder:printcolumn:name="DataSecretName",type="string",JSONPath=".status.dataSecretName",description="Name of Secret containing bootstrap data"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of NVKEConfig"

// NVKEConfig is the Schema for the nvkeconfigs API.
type NVKEConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NVKEConfigSpec   `json:"spec,omitempty"`
	Status NVKEConfigStatus `json:"status,omitempty"`
}

func (c *NVKEConfig) GetConditions() []metav1.Condition {
	return c.Status.Conditions
}

func (c *NVKEConfig) SetConditions(conditions []metav1.Condition) {
	c.Status.Conditions = conditions
}

// +kubebuilder:object:root=true

// NVKEConfigList contains a list of NVKEConfig.
type NVKEConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKEConfig `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &NVKEConfig{}, &NVKEConfigList{})
}
