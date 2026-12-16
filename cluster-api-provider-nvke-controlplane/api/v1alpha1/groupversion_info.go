// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 holds the API types of the NVKE Cluster API control-plane
// provider.
//
// NVKEControlPlane is the custom resource a Cluster references through
// spec.controlPlaneRef. The provider reconciles it to satisfy the Cluster API
// control-plane contract, standing in for the control plane the NVKE controller
// manages today through its database-driven reconciler.
//
// This package must not import anything from the cloud-workflow-engine, so the
// provider can share only a later cp-ops module with CWE.
// +kubebuilder:object:generate=true
// +groupName=controlplane.cluster.x-k8s.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group. Cluster API control-plane providers live under
// controlplane.cluster.x-k8s.io.
const GroupName = "controlplane.cluster.x-k8s.io"

var (
	// GroupVersion is the group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"} //nolint:gochecknoglobals // Kubernetes API registration requires package variables.

	// schemeBuilder is used to add go types to the GroupVersionKind scheme.
	schemeBuilder = runtime.NewSchemeBuilder(addKnownTypes) //nolint:gochecknoglobals // Kubernetes API registration requires package variables.

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = schemeBuilder.AddToScheme //nolint:gochecknoglobals // Kubernetes API registration requires package variables.

	objectTypes = []runtime.Object{} //nolint:gochecknoglobals // Kubernetes API registration requires package variables.
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, objectTypes...)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
