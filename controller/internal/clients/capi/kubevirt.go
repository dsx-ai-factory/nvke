// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package capi

import (
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// CAPK's API is named rather than imported because its Go module pulls in
// KubeVirt's module tree.
const (
	KubeVirtInfraGroup      = "infrastructure.cluster.x-k8s.io"
	KubeVirtInfraAPIVersion = "v1alpha1"
	KubeVirtMachineKind     = "KubevirtMachine"
	KubeVirtClusterKind     = "KubevirtCluster"

	KubeVirtMachineNameLabel      = "capk.cluster.x-k8s.io/kubevirt-machine-name"
	KubeVirtMachineNamespaceLabel = "capk.cluster.x-k8s.io/kubevirt-machine-namespace"
)

func IsKubeVirtMachineRef(ref clusterv1.ContractVersionedObjectReference) bool {
	return ref.APIGroup == KubeVirtInfraGroup && ref.Kind == KubeVirtMachineKind
}
