// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

const (
	// ReadyCondition is the condition type that the Cluster API contract reads
	// on an infrastructure object.
	ReadyCondition = "Ready"
)

// Reasons of the Ready condition of a PodVMCluster.
const (
	// ClusterSpecValidReason means the spec passed every check.
	ClusterSpecValidReason = "SpecValid"

	// PodNamespaceNotFoundReason means the namespace of spec.podNamespace does
	// not exist. The provider does not make it.
	PodNamespaceNotFoundReason = "PodNamespaceNotFound"

	// AddressRangeInvalidReason means spec.addressRange is not usable. The
	// message names the problem.
	AddressRangeInvalidReason = "AddressRangeInvalid"

	// AddressRangeOverlapReason means spec.addressRange overlaps the range of
	// a PodVMCluster that is older. The older cluster keeps its range.
	AddressRangeOverlapReason = "AddressRangeOverlap"

	// WaitingForOwnerClusterReason means Cluster API has not yet set the owner
	// reference on a PodVMCluster that asks for a control plane Service. The
	// Service selects the name of the owner Cluster.
	WaitingForOwnerClusterReason = "WaitingForOwnerCluster"

	// ControlPlaneServiceNameInvalidReason means the name of the owner Cluster
	// gives no valid name for the control plane Service. The message names
	// the rule.
	ControlPlaneServiceNameInvalidReason = "ControlPlaneServiceNameInvalid"

	// ControlPlaneServiceConflictReason means a Service with the name of the
	// control plane Service exists in the pod namespace and belongs to
	// something else. The provider does not change it and does not delete it.
	ControlPlaneServiceConflictReason = "ControlPlaneServiceConflict"

	// WaitingForLoadBalancerAddressReason means the control plane Service
	// exists and the load balancer of the host cluster gave it no address
	// yet.
	WaitingForLoadBalancerAddressReason = "WaitingForLoadBalancerAddress"
)

// Reasons of the Ready condition of a PodVMMachine.
const (
	// WaitingForOwnerReason means the Cluster API machine controller has not
	// yet set the owner reference on this object.
	WaitingForOwnerReason = "WaitingForOwner"

	// WaitingForClusterReason means the PodVMCluster of this machine does not
	// exist yet.
	WaitingForClusterReason = "WaitingForCluster"

	// WaitingForBootstrapDataReason means the owner Machine names no bootstrap
	// data Secret yet.
	WaitingForBootstrapDataReason = "WaitingForBootstrapData"

	// BootstrapDataNotFoundReason means the bootstrap data Secret of the owner
	// Machine does not exist or has no value, and the pod namespace holds no
	// copy of it.
	BootstrapDataNotFoundReason = "BootstrapDataNotFound"

	// NoAddressAvailableReason means every address of the range of the
	// cluster is in use.
	NoAddressAvailableReason = "NoAddressAvailable"

	// ResourceConflictReason means an object with the name that the provider
	// needs exists in the pod namespace and belongs to something else. The
	// provider does not change it and does not delete it.
	ResourceConflictReason = "ResourceConflict"

	// CreateRejectedReason means the API server of the host cluster rejected
	// the pod, a volume claim or the copy of the bootstrap Secret, for example
	// for a RuntimeClass that does not exist, a pod security rule of the pod
	// namespace or a quota. The message carries the answer of the API server.
	CreateRejectedReason = "CreateRejected"

	// CRDOutdatedReason means the API server of the host cluster did not
	// keep status.volumeClaims of the machine. The PodVMMachine CRD of the
	// cluster is older than the provider and does not have the field, so the
	// API server drops it and reports no error. The provider makes no pod
	// for a machine with no record of its volume claims. The way out is to
	// apply the manifests of the provider again.
	CRDOutdatedReason = "CRDOutdated"

	// VolumeClaimLostReason means a volume claim of a machine whose claims
	// can hold the state of a node is lost: the claim is gone, is being
	// deleted, lost its volume, or is not the claim that the provider
	// recorded for the machine. The provider makes no empty claim in its
	// place and no pod, because the node would start with no state under the
	// identity of the machine. The message names each lost claim. The way
	// out is a new machine.
	VolumeClaimLostReason = "VolumeClaimLost"

	// WaitingForPodReason means the pod exists and does not run yet, or the
	// pod of a provisioned machine was lost and its new pod does not run yet.
	// A pod that the scheduler cannot place has one of the two reasons below.
	WaitingForPodReason = "WaitingForPod"

	// FailureDomainUnavailableReason means the scheduler of the host cluster
	// cannot place the pod of the machine, and the pod has the node rule of a
	// failure domain: the one that the owner Machine named when the provider
	// made the pod. The pod must run in that failure domain, so the failure
	// domain has no room for this machine. The message starts with
	// failure domain "<name>": for the failure domain of the pod, and it
	// carries the text of the scheduler.
	//
	// The NVKE controller reads this reason. It places a control plane node
	// that waits too long with this reason in another failure
	// domain. So the text is a contract, and the provider sets it for no
	// other state. The start of the message is a contract too: a caller that
	// moves a Machine to another failure domain matches the name in it.
	FailureDomainUnavailableReason = "FailureDomainUnavailable"

	// PodUnschedulableReason means the scheduler of the host cluster cannot
	// place the pod of the machine, and the pod has the node rule of no
	// failure domain. No node of the host cluster can take the pod. The
	// message carries the text of the scheduler.
	PodUnschedulableReason = "PodUnschedulable"

	// WaitingForNodeAgentReason means the pod runs and the node agent in it
	// does not answer yet. The startup probe of the pod decides: the machine
	// is not ready before the agent accepts a connection.
	WaitingForNodeAgentReason = "WaitingForNodeAgent"

	// PodRunningReason means the pod of the machine runs and the node agent in
	// it answers.
	PodRunningReason = "PodRunning"

	// NodeProviderIDConflictReason means the Node of the new cluster already
	// has a provider ID that does not match its PodVMMachine.
	NodeProviderIDConflictReason = "NodeProviderIDConflict"

	// DeletingReason means the provider deletes the pod, the volume claims
	// and the copy of the bootstrap Secret of a machine that is being deleted.
	DeletingReason = "Deleting"
)
