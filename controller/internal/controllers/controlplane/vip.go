// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiexternal "sigs.k8s.io/cluster-api/controllers/external"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/network"
)

// reconcileControlPlaneVIP resolves the address kube-vip uses when necessary.
// The address is resolved once and stored in a new control-plane configuration snapshot.
func (r *reconciler) reconcileControlPlaneVIP(ctx context.Context, cluster db.Cluster, capiCluster *clusterv1.Cluster) (db.Cluster, error) {
	loadBalancer := cluster.ControlPlaneConfig.LoadBalancer
	if loadBalancer == nil || loadBalancer.KubeVIP == nil ||
		loadBalancer.KubeVIP.VIPFrom == nil || loadBalancer.KubeVIP.VIP != "" {
		return cluster, nil
	}

	address, err := r.readInfraClusterVIP(ctx, capiCluster)
	if err != nil {
		return cluster, err
	}
	if err := network.ValidateAPIEndpointForCluster(cluster, address); err != nil {
		return cluster, fmt.Errorf("invalid infrastructure cluster's VIP %s: %w", address, err)
	}

	spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
	kubeVIP := *loadBalancer.KubeVIP
	kubeVIP.VIP = address
	spec.LoadBalancer = &db.LoadBalancer{KubeVIP: &kubeVIP}

	updated := cluster
	if err := db.CreateControlPlaneConfigRowIfChanged(ctx, r.db, &updated, spec, db.CreateControlPlaneConfigRowOpts{
		ChangeReason: "resolved API server VIP from infrastructure cluster",
	}); err != nil {
		return cluster, fmt.Errorf("storing the control-plane configuration with the resolved VIP: %w", err)
	}
	if _, err := r.db.UpdateCluster(ctx, &updated); err != nil {
		return cluster, fmt.Errorf("pointing the cluster at the control-plane configuration with the resolved VIP: %w", err)
	}

	r.logger.Info("Resolved the API server VIP from the infrastructure cluster",
		"clusterID", cluster.ID, "clusterName", cluster.Name, "vip", address,
		"newConfigurationID", updated.ControlPlaneConfig.ConfigurationID)
	return updated, nil
}

// readInfraClusterVIP reads status.vip.address from the infrastructure cluster that capiCluster refers to.
func (r *reconciler) readInfraClusterVIP(ctx context.Context, capiCluster *clusterv1.Cluster) (string, error) {
	infraCluster, err := capiexternal.GetObjectFromContractVersionedRef(ctx, r.k8sReader, capiCluster.Spec.InfrastructureRef, capiCluster.Namespace)
	if err != nil {
		return "", fmt.Errorf("getting the infrastructure cluster: %w", err)
	}

	address, _, err := unstructured.NestedString(infraCluster.Object, "status", "vip", "address")
	if err != nil {
		return "", fmt.Errorf("reading %s %s status.vip.address: %w", infraCluster.GetKind(), infraCluster.GetName(), err)
	}
	if address == "" {
		return "", fmt.Errorf("%s %s has no status.vip.address", infraCluster.GetKind(), infraCluster.GetName())
	}
	return address, nil
}
