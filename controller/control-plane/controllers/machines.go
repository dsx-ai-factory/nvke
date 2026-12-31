// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"fmt"
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
)

// replicaName returns the name of the Machine and infrastructure Machine for a replica ordinal.
func replicaName(cpName string, ordinal int) string {
	return fmt.Sprintf("%s-%d", cpName, ordinal)
}

// pickFailureDomain returns the failure domain with the fewest owned Machines, with ties going to the
// lowest name. It returns an empty string when the Cluster reports no failure domains.
func pickFailureDomain(domains []string, owned []clusterv1.Machine) string {
	counts := make(map[string]int, len(domains))
	for _, m := range owned {
		counts[m.Spec.FailureDomain]++
	}
	best := ""
	for _, d := range slices.Sorted(slices.Values(domains)) {
		if best == "" || counts[d] < counts[best] {
			best = d
		}
	}
	return best
}

// buildMachine builds the control plane Machine for one replica. Its bootstrap data Secret name is an
// empty placeholder until the join step supplies real bootstrap data.
func buildMachine(
	cp *controlplanev1alpha1.NVKEControlPlane,
	clusterName, name string,
	infra clusterv1.ContractVersionedObjectReference,
	failureDomain string,
) *clusterv1.Machine {
	labels := maps.Clone(cp.Spec.MachineTemplate.ObjectMeta.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, shared.MachineLabels(clusterName, true))

	placeholder := ""
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       cp.Namespace,
			Labels:          labels,
			Annotations:     maps.Clone(cp.Spec.MachineTemplate.ObjectMeta.Annotations),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cp, controlplanev1alpha1.GroupVersion.WithKind("NVKEControlPlane"))},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName:       clusterName,
			Version:           cp.Spec.Version,
			FailureDomain:     failureDomain,
			Bootstrap:         clusterv1.Bootstrap{DataSecretName: &placeholder},
			InfrastructureRef: infra,
		},
	}
}
