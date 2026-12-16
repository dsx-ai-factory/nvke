// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// NVKEConfigTemplateSpec defines the desired state of NVKEConfigTemplate.
type NVKEConfigTemplateSpec struct {
	// template defines the NVKEConfig template used by MachineDeployments.
	// +required
	Template NVKEConfigTemplateResource `json:"template"`
}

// NVKEConfigTemplateResource defines the template structure for NVKEConfig.
type NVKEConfigTemplateResource struct {
	// metadata is the standard object's metadata applied to generated NVKEConfigs.
	// +optional
	ObjectMeta clusterv1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec is the desired state of NVKEConfig.
	// +required
	Spec NVKEConfigSpec `json:"spec"`
}

// +kubebuilder:metadata:labels=cluster.x-k8s.io/provider=bootstrap-nvke
// +kubebuilder:metadata:labels=cluster.x-k8s.io/v1beta2=v1alpha1
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkeconfigtemplates,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="ClusterClass",type="string",JSONPath=`.metadata.ownerReferences[?(@.kind=="ClusterClass")].name`,description="Name of the ClusterClass owning this template"
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=`.metadata.ownerReferences[?(@.kind=="Cluster")].name`,description="Name of the Cluster owning this template"
// +kubebuilder:printcolumn:name="Identity",type="string",JSONPath=".spec.template.spec.bootstrapIdentity.type",description="Bootstrap identity type"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of NVKEConfigTemplate"

// NVKEConfigTemplate is the Schema for the nvkeconfigtemplates API.
type NVKEConfigTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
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
