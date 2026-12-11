// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// NVKEConfigTemplateSpec defines the desired state of NVKEConfigTemplate.
type NVKEConfigTemplateSpec struct {
	// +required
	Template NVKEConfigTemplateResource `json:"template,omitempty"`
}

// NVKEConfigTemplateResource defines the template structure for NVKEConfig.
type NVKEConfigTemplateResource struct {
	// +optional
	ObjectMeta clusterv1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// +optional
	Spec NVKEConfigSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkeconfigtemplates,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="ClusterClass",type="string",JSONPath=`.metadata.ownerReferences[?(@.kind=="ClusterClass")].name`,description="Name of the ClusterClass owning this template"
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=`.metadata.ownerReferences[?(@.kind=="Cluster")].name`,description="Name of the Cluster owning this template"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of NVKEConfigTemplate"

// NVKEConfigTemplate is the Schema for the nvkeconfigtemplates API.
type NVKEConfigTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NVKEConfigTemplateSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// NVKEConfigTemplateList contains a list of NVKEConfigTemplate.
type NVKEConfigTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKEConfigTemplate `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &NVKEConfigTemplate{}, &NVKEConfigTemplateList{})
}
