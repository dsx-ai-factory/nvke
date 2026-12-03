// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// This file defines shared resource references, bootstrap settings and release lifecycle fields.

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ResourceName is a Kubernetes DNS subdomain name, not a provider identifier.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
type ResourceName string

// QualifiedName is a Kubernetes label or taint key, with an optional DNS prefix.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=317
// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
// +kubebuilder:validation:XValidation:rule="self.split('/').size() == 1 ? self.size() <= 63 : self.split('/')[0].size() <= 253 && self.split('/')[1].size() <= 63",message="key name must be at most 63 characters and its DNS prefix at most 253"
type QualifiedName string

// ReleaseReference identifies an operator-published release and its version.
// Resolution and compatibility checks belong to the configuration reconciler.
type ReleaseReference struct {
	// Name identifies the release.
	Name ResourceName `json:"name"`
	// Version is the release version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Version string `json:"version"`
}

// ClusterReference pins a NodePool to one NVKECluster in the same namespace.
type ClusterReference struct {
	Name ResourceName `json:"name"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UID types.UID `json:"uid"`
}

// MachineImageReference names a cluster-scoped MachineImage. Only the name is
// selectable
type MachineImageReference struct {
	Name ResourceName `json:"name"`
}

// MachineInit is the first-boot configuration a Release pairs with its image.
// It lives on the Release rather than the MachineImage so one image can back
// several Releases whose initialization differs.
type MachineInit struct {
	// Bootstrap supplies additional files and commands that run when a machine first boots.
	// +optional
	Bootstrap *MachineBootstrap `json:"bootstrap,omitempty"`
}

// MachineBootstrap carries additional first-boot files and commands, without template rendering.
type MachineBootstrap struct {
	// Bootstrap files are written to the machine before it bootstraps into the cluster.
	// +optional
	// +listType=atomic
	BootstrapFiles []BootstrapFile `json:"bootstrapFiles,omitempty"`
	// Pre-bootstrap commands run on the machine before it bootstraps into the cluster.
	// +optional
	// +listType=atomic
	PreBootstrapCommands []string `json:"preBootstrapCommands,omitempty"`
}

// BootstrapFile describes a file written to the machine before it bootstraps into the cluster.
type BootstrapFile struct {
	// Path specifies the full path on disk where to store the file.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Path string `json:"path"`
	// Owner specifies the ownership of the file, for example "root:root".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Owner string `json:"owner,omitempty"`
	// Permissions specifies the permissions to assign to the file, for example "0640".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	Permissions string `json:"permissions,omitempty"`
	// Content is the actual content of the file.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=10240
	Content string `json:"content"`
}

// ReleaseLifecycle is how an operator manages an already-published Release
// without altering what that Release provisions.
type ReleaseLifecycle struct {
	// Deprecated allows resources already depending on the Release to keep
	// using it, but rejects new cluster or node pool creation referencing it.
	// +optional
	// +kubebuilder:default=false
	// +nvke:catalog:include
	Deprecated bool `json:"deprecated"`
	// Support end time indicates when support for this release ends. Omitted when unspecified.
	// +optional
	// +nvke:catalog:include
	SupportedUntil *metav1.Time `json:"supportedUntil,omitempty"`
	// Hidden omits an offering from catalog lists and channel choices. Explicit references remain available.
	// +optional
	// +kubebuilder:default=false
	Hidden bool `json:"hidden"`
}

const (
	// ReadyCondition reports whether the resource provides its requested service.
	ReadyCondition = "Ready"
	// ReconcilingCondition reports progress toward the current desired state.
	ReconcilingCondition = "Reconciling"
	// StalledCondition reports a failure requiring a spec change or intervention.
	StalledCondition = "Stalled"
)
