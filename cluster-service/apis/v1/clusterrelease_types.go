// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ClusterReleaseSpec is the published content of a control-plane release: the
// machine image its nodes boot and the initialization applied to them.
type ClusterReleaseSpec struct {
	// Kubernetes describes the Kubernetes version the release boots.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="kubernetes is immutable"
	Kubernetes ClusterReleaseKubernetes `json:"kubernetes"`
	// Machine image ref names a cluster-scoped MachineImage. Only the name is selectable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="machineImageRef is immutable"
	MachineImageRef MachineImageReference `json:"machineImageRef"`
	// Machine init is the first-boot configuration paired with the image.
	// It lives on the Release rather than the MachineImage so one image can back
	// several Releases whose initialization differs.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="machineInit is immutable"
	MachineInit MachineInit `json:"machineInit"`
	// Lifecycle is how an operator manages an already-published Release
	// without altering what that Release provisions.
	// +optional
	// +kubebuilder:default={}
	Lifecycle ReleaseLifecycle `json:"lifecycle"`
}

// ClusterReleaseKubernetes describes the Kubernetes the release boots.
type ClusterReleaseKubernetes struct {
	// Version is the exact Kubernetes version the release boots, such as 1.36.3.
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`
}

// ClusterRelease is what an operator publishes to make a control-plane release
// available to the engine, and how that release is managed once published.
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')",message="resource names must not use the reserved UID format"
// +kubebuilder:resource:scope=Cluster,path=clusterreleases,singular=clusterrelease
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=".spec.machineImageRef.name"
// +kubebuilder:printcolumn:name="Deprecated",type=boolean,JSONPath=".spec.lifecycle.deprecated"
// +nvke:public:name=PublicClusterRelease
// +nvke:public:path=/v1/cluster-releases
// +nvke:public:metadata=name,creationTimestamp,deletionTimestamp,uid
type ClusterRelease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ClusterReleaseSpec `json:"spec"`
}

// ClusterReleaseList is a list of published control-plane releases.
// +kubebuilder:object:root=true
type ClusterReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterRelease `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ClusterRelease{}, &ClusterReleaseList{})
		return nil
	})
}
