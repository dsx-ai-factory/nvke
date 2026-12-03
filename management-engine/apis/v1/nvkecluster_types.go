// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// This file defines cluster configuration and observed status.

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// NVKEClusterSpec configures a cluster's control plane and node pools.
// +kubebuilder:validation:XValidation:rule="has(self.authentication) == has(oldSelf.authentication) && (!has(self.authentication) || self.authentication == oldSelf.authentication)",message="authentication is only configurable at cluster creation"
// +kubebuilder:validation:XValidation:rule="!has(self.nodePools) || self.nodePools.size() == 0 || has(self.network)",message="network is required when nodePools are configured"
// +kubebuilder:validation:XValidation:rule="has(self.apiServerEndpoint) == has(oldSelf.apiServerEndpoint) && (!has(self.apiServerEndpoint) || self.apiServerEndpoint == oldSelf.apiServerEndpoint)",message="apiServerEndpoint is only configurable at cluster creation"
// +kubebuilder:validation:XValidation:rule="!has(self.apiServerEndpoint) || (self.clusterNetwork.pods.cidrBlocks.all(c, !cidr(c).containsIP(ip(self.apiServerEndpoint.address))) && self.clusterNetwork.services.cidrBlocks.all(c, !cidr(c).containsIP(ip(self.apiServerEndpoint.address))))",message="apiServerEndpoint.address must not be inside the pod or service networks"
type NVKEClusterSpec struct {
	// Public API access policy is deferred.
	// APIServerAccess APIServerAccess `json:"apiServerAccess"`

	// API server endpoint gives the API server a stable address that survives control-plane node changes.
	// Required for more than one control-plane node and for upgrades.
	// +optional
	APIServerEndpoint *APIServerEndpoint `json:"apiServerEndpoint,omitempty"`
	// Authentication configures additional JWT issuers for cluster access.
	// Custom authentication is not yet supported by the service.
	// It can only be set when creating the cluster.
	// +optional
	Authentication *ClusterAuthentication `json:"authentication,omitempty"`
	// Cluster network describes the pod and service networks.
	ClusterNetwork ClusterNetwork `json:"clusterNetwork"`
	// Release selects the release channel used for the control plane.
	Release ReleaseSelection `json:"release"`
	// Control plane class names the class that determines control-plane sizing and configuration.
	ControlPlaneClass ResourceName `json:"controlPlaneClass"`
	// Accelerated runtime selection is deferred.
	// AcceleratedRuntime *AcceleratedRuntimeSelection `json:"acceleratedRuntime,omitempty"`

	// Network selects the existing VPC shared by the node pools.
	// +optional
	Network *Network `json:"network,omitempty"`
	// Node pools configure groups of nodes in the cluster. Omission requests
	// a control plane without worker nodes. Names identify pools across updates.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	NodePools []NodePool `json:"nodePools,omitempty"`
}

// Network identifies the existing VPC used by the node pools.
type Network struct {
	// VPC ID identifies the existing VPC in which node pools are provisioned.
	// +kubebuilder:validation:Format=uuid
	// +kubebuilder:validation:MaxLength=36
	VPCID string `json:"vpcID"`
}

// APIServerAccess controls access to the cluster's Kubernetes API server from outside the VPC.
type APIServerAccess struct {
	// PublicAccessEnabled enables public access to the Kubernetes API server.
	PublicAccessEnabled bool `json:"publicAccessEnabled"`
	// PublicAccessCIDRs lists the source networks allowed to use public API server access.
	// +optional
	// +listType=map
	// +listMapKey=cidr
	// +kubebuilder:validation:MaxItems=64
	PublicAccessCIDRs []PublicAccessCIDR `json:"publicAccessCidrs,omitempty"`
}

// APIServerEndpoint identifies where clients reach the cluster's Kubernetes API server.
type APIServerEndpoint struct {
	// Address is the IPv4 virtual IP the control-plane nodes announce for the API server.
	// Use an address assigned by your operator that no other cluster uses.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4 && ip(self).isGlobalUnicast()",message="must be a unicast IPv4 address"
	Address string `json:"address"`
}

// PublicAccessCIDR is an allowed source network and optional description.
type PublicAccessCIDR struct {
	// CIDR is an IPv4 or IPv6 source network in CIDR notation.
	// +kubebuilder:validation:MaxLength=49
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be an IPv4 or IPv6 CIDR"
	CIDR string `json:"cidr"`
	// Description is an optional label for the source network.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`
}

// ClusterNetwork describes the pod and service networks.
type ClusterNetwork struct {
	// Pods specifies the address ranges used by pods.
	Pods NetworkRanges `json:"pods"`
	// Services specifies the address ranges used by cluster services.
	Services NetworkRanges `json:"services"`
	// Custom service domains are deferred. The domain is fixed to cluster.local.
	// ServiceDomain ResourceName `json:"serviceDomain"`
}

// NetworkRanges contains the CIDRs requested for a cluster network.
type NetworkRanges struct {
	// CIDR blocks contain one address range, or one IPv4 and one IPv6 range for dual-stack.
	// The first range selects the default IP family.
	// Provisioning currently supports a single IPv4 range.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:XValidation:rule="self.size() < 2 || self[0] != self[1]",message="CIDRs must be distinct"
	// +kubebuilder:validation:XValidation:rule="self.size() < 2 || cidr(self[0]).ip().family() != cidr(self[1]).ip().family()",message="CIDRs must be of different IP families"
	CIDRBlocks []NetworkCIDR `json:"cidrBlocks"`
}

// Network CIDR is an IPv4 or IPv6 network in CIDR notation.
// +kubebuilder:validation:MaxLength=49
// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be an IPv4 or IPv6 CIDR"
type NetworkCIDR string

// ReleaseSelection selects the release channel used for the control plane.
type ReleaseSelection struct {
	// Channel selects a release channel and an optional version within it.
	Channel ReleaseChannelReference `json:"channel"`
}

// ReleaseChannelReference selects a release channel and an optional version within it.
type ReleaseChannelReference struct {
	// Name identifies the release channel.
	Name ResourceName `json:"name"`
	// Version optionally selects a version within the release channel.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Version string `json:"version,omitempty"`
}

// AcceleratedRuntimeSelection selects a runtime release or explicitly opts out.
// +kubebuilder:validation:XValidation:rule="self.name == 'none' ? !has(self.version) : has(self.version)",message="version is required for a runtime release and must be omitted for none"
type AcceleratedRuntimeSelection struct {
	Name ResourceName `json:"name"`
	// Version is an OCI tag. It need not be a semantic version.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`
	Version string `json:"version,omitempty"`
}

// NVKEClusterStatus reports the observed state of the control plane and node pools.
type NVKEClusterStatus struct {
	// Conditions report readiness and progress, with details in reason and message.
	// A missing condition means its state is unknown.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Current release identifies the control-plane release configured for this cluster.
	// +optional
	CurrentRelease *ReleaseReference `json:"currentRelease,omitempty"`
	// Node pools report the observed state of each configured pool, identified by name.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	NodePools []NodePoolStatus `json:"nodePools,omitempty"`
	// ID is the provisioned cluster's unique identifier.
	// +optional
	// +kubebuilder:validation:Format=uuid
	ID string `json:"id,omitempty"`
	// Observed generation identifies the configuration revision reflected in this status.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// NVKECluster manages a Kubernetes control plane and its node pools as one cluster.
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')",message="resource names must not use the reserved UID format"
// +kubebuilder:resource:scope=Namespaced,path=nvkeclusters,singular=nvkecluster
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +nvke:public:name=Cluster
// +nvke:public:path=/v1/clusters
// +nvke:public:metadata=name,creationTimestamp,deletionTimestamp,uid
type NVKECluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NVKEClusterSpec `json:"spec"`
	// +optional
	Status NVKEClusterStatus `json:"status,omitempty,omitzero"`
}

// NVKEClusterList is a list of managed Kubernetes clusters.
// +kubebuilder:object:root=true
type NVKEClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKECluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &NVKECluster{}, &NVKEClusterList{})
		return nil
	})
}

func (c *NVKECluster) GetConditions() []metav1.Condition {
	return c.Status.Conditions
}

func (c *NVKECluster) SetConditions(conditions []metav1.Condition) {
	c.Status.Conditions = conditions
}
