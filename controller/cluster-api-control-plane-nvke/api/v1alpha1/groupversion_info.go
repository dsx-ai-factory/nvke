// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 holds the API types of the NVKE Cluster API
// control-plane provider.
//
// NVKEControlPlane is the custom resource a Cluster references through
// spec.controlPlaneRef. This package is the generate scaffolding for the CRD:
// empty spec, no reconciler.
//
// This package must not import controller/internal. It stays extractable.
// +kubebuilder:object:generate=true
// +groupName=controlplane.cluster.x-k8s.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// GroupName is the API group. Cluster API control-plane providers live under
	// controlplane.cluster.x-k8s.io.
	GroupName = "controlplane.cluster.x-k8s.io"
)

var (
	// GroupVersion is the group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"} //nolint:gochecknoglobals // Kubernetes API registration requires package variables.

	// schemeBuilder is used to add Go types to the GroupVersionKind scheme.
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
