// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
)

type KubeadmConfigClusterInput struct {
	ClusterID uuid.UUID
}

type MergeEtcdEncryptionKubeadmConfigResult struct {
	Changed bool
}

// ValidateEtcdEncryptionKubeadmConfig verifies that the tenant's persisted
// kubeadm ClusterConfiguration can accept the controller's desired API encryption settings.
func (a *Activities) ValidateEtcdEncryptionKubeadmConfig(ctx context.Context, input KubeadmConfigClusterInput) error {
	tenantClient, err := a.tenantClientForClusterID(ctx, input.ClusterID)
	if err != nil {
		return err
	}
	return kubeadmconfig.ValidateEncryptionInClusterConfiguration(ctx, tenantClient)
}

// MergeEtcdEncryptionKubeadmConfig persists the controller's desired API encryption
// settings in the tenant's kubeadm ClusterConfiguration.
func (a *Activities) MergeEtcdEncryptionKubeadmConfig(
	ctx context.Context,
	input KubeadmConfigClusterInput,
) (MergeEtcdEncryptionKubeadmConfigResult, error) {
	tenantClient, err := a.tenantClientForClusterID(ctx, input.ClusterID)
	if err != nil {
		return MergeEtcdEncryptionKubeadmConfigResult{}, err
	}

	changed, err := kubeadmconfig.EnsureEncryptionInClusterConfiguration(ctx, tenantClient)
	if err != nil {
		return MergeEtcdEncryptionKubeadmConfigResult{}, err
	}
	return MergeEtcdEncryptionKubeadmConfigResult{Changed: changed}, nil
}

type UpdateKubeadmKubernetesVersionInput struct {
	ClusterID         uuid.UUID
	KubernetesVersion string
	// ConfigurationID is the snapshot the version comes from. When set and no
	// longer the cluster's current snapshot, nothing is written.
	ConfigurationID uuid.UUID
}

type UpdateKubeadmKubernetesVersionResult struct {
	Changed bool
}

// UpdateKubeadmKubernetesVersion persists the desired Kubernetes version in
// the tenant's kubeadm ClusterConfiguration.
func (a *Activities) UpdateKubeadmKubernetesVersion(
	ctx context.Context,
	input UpdateKubeadmKubernetesVersionInput,
) (UpdateKubeadmKubernetesVersionResult, error) {
	cluster, err := a.clusterForActivity(ctx, input.ClusterID)
	if err != nil {
		return UpdateKubeadmKubernetesVersionResult{}, err
	}
	if superseded(ctx, cluster, input.ConfigurationID) {
		return UpdateKubeadmKubernetesVersionResult{}, nil
	}
	tenantClient, err := a.tenantClientForCluster(ctx, cluster)
	if err != nil {
		return UpdateKubeadmKubernetesVersionResult{}, err
	}

	changed, err := kubeadmconfig.EnsureKubernetesVersionInClusterConfiguration(
		ctx,
		tenantClient,
		input.KubernetesVersion,
		a.stillCurrent(input.ClusterID, input.ConfigurationID),
	)
	if err != nil {
		return UpdateKubeadmKubernetesVersionResult{}, err
	}
	return UpdateKubeadmKubernetesVersionResult{Changed: changed}, nil
}

type MergeEtcdDefragKubeadmConfigResult struct {
	Changed bool
}

// MergeEtcdDefragKubeadmConfig persists the controller's etcd defragmentation
// settings in the tenant's kubeadm ClusterConfiguration, so a control-plane
// node joining later renders an etcd manifest that carries them.
func (a *Activities) MergeEtcdDefragKubeadmConfig(
	ctx context.Context,
	input KubeadmConfigClusterInput,
) (MergeEtcdDefragKubeadmConfigResult, error) {
	tenantClient, err := a.tenantClientForClusterID(ctx, input.ClusterID)
	if err != nil {
		return MergeEtcdDefragKubeadmConfigResult{}, err
	}

	changed, err := kubeadmconfig.EnsureBootstrapDefragInClusterConfiguration(ctx, tenantClient)
	if err != nil {
		return MergeEtcdDefragKubeadmConfigResult{}, err
	}
	return MergeEtcdDefragKubeadmConfigResult{Changed: changed}, nil
}

// RewriteKubeadmExtraArgsInput names the cluster and the snapshot whose
// arguments RewriteKubeadmExtraArgs writes.
type RewriteKubeadmExtraArgsInput struct {
	ClusterID       uuid.UUID
	ConfigurationID uuid.UUID
}

// RewriteKubeadmExtraArgsResult reports whether kubeadm-config changed.
type RewriteKubeadmExtraArgsResult struct {
	Changed bool
}

// RewriteKubeadmExtraArgs writes the operator's control-plane arguments from the
// snapshot ConfigurationID into the tenant's kubeadm ClusterConfiguration. Flags
// set by the cluster's other snapshots and not by this one are removed. Nothing
// is written once ConfigurationID is no longer the cluster's current snapshot.
func (a *Activities) RewriteKubeadmExtraArgs(ctx context.Context, input RewriteKubeadmExtraArgsInput) (RewriteKubeadmExtraArgsResult, error) {
	cluster, err := a.clusterForActivity(ctx, input.ClusterID)
	if err != nil {
		return RewriteKubeadmExtraArgsResult{}, err
	}
	if superseded(ctx, cluster, input.ConfigurationID) {
		return RewriteKubeadmExtraArgsResult{}, nil
	}
	snapshots, err := a.db.ListControlPlaneConfigurationsByCluster(ctx, input.ClusterID)
	if err != nil {
		return RewriteKubeadmExtraArgsResult{}, fmt.Errorf("listing control-plane configurations: %w", err)
	}
	var target *db.ControlPlaneConfigSpec
	previous := make([]kubeadmconfig.ExtraArgs, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if snapshot.ID == input.ConfigurationID {
			target = &snapshot.Config
			continue
		}
		previous = append(previous, extraArgsOf(snapshot.Config))
	}
	if target == nil {
		return RewriteKubeadmExtraArgsResult{}, fmt.Errorf("control-plane configuration %s not found for cluster %s", input.ConfigurationID, input.ClusterID)
	}

	tenantClient, err := a.tenantClientForCluster(ctx, cluster)
	if err != nil {
		return RewriteKubeadmExtraArgsResult{}, err
	}
	changed, err := kubeadmconfig.EnsureOperatorExtraArgsInClusterConfiguration(
		ctx, tenantClient, target.KubernetesVersion, extraArgsOf(*target), previous,
		a.stillCurrent(input.ClusterID, input.ConfigurationID), input.ConfigurationID.String(),
	)
	if err != nil {
		return RewriteKubeadmExtraArgsResult{}, err
	}
	return RewriteKubeadmExtraArgsResult{Changed: changed}, nil
}

// extraArgsOf returns the operator's control-plane arguments stored in spec.
func extraArgsOf(spec db.ControlPlaneConfigSpec) kubeadmconfig.ExtraArgs {
	return kubeadmconfig.ExtraArgs{
		APIServer:         spec.APIServerExtraArgs,
		ControllerManager: spec.ControllerManagerExtraArgs,
		Scheduler:         spec.SchedulerExtraArgs,
		// Set from the stored load balancer, which every snapshot carries.
		LoadBalancedEndpoint: spec.LoadBalancer.IsUnmanaged(),
	}
}

// superseded reports whether configurationID is set and is no longer the
// cluster's current snapshot. UpdateKubeadmConfigMap runs once per snapshot, so a
// run for an older snapshot can still be retrying after a newer one is applied,
// and must not write over it.
func superseded(ctx context.Context, cluster db.Cluster, configurationID uuid.UUID) bool {
	if configurationID == uuid.Nil || configurationID == cluster.ControlPlaneConfig.ConfigurationID {
		return false
	}
	activity.GetLogger(ctx).Info("Skipping kubeadm-config write for a superseded control-plane configuration",
		"clusterID", cluster.ID, "configurationID", configurationID, "currentConfigurationID", cluster.ControlPlaneConfig.ConfigurationID)
	return true
}

// stillCurrent returns a guard for a kubeadm-config write from the snapshot
// configurationID, or nil when it is unset. The check before the write's tenant
// work only saves that work: a newer snapshot's run can finish between it and
// this run's read of kubeadm-config, so only the guard, which runs after the
// read, keeps this run from writing over it.
func (a *Activities) stillCurrent(clusterID, configurationID uuid.UUID) kubeadmconfig.WriteGuard {
	if configurationID == uuid.Nil {
		return nil
	}
	return func(ctx context.Context) (bool, error) {
		cluster, err := a.clusterForActivity(ctx, clusterID)
		if err != nil {
			return false, err
		}
		return !superseded(ctx, cluster, configurationID), nil
	}
}

func (a *Activities) tenantClientForClusterID(ctx context.Context, clusterID uuid.UUID) (client.Client, error) {
	cluster, err := a.clusterForActivity(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	return a.tenantClientForCluster(ctx, cluster)
}

func (a *Activities) clusterForActivity(ctx context.Context, clusterID uuid.UUID) (db.Cluster, error) {
	cluster, err := a.db.GetCluster(ctx, clusterID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Cluster{}, temporal.NewNonRetryableApplicationError("cluster not found in database", "db.ErrNotFound", err)
		}
		return db.Cluster{}, fmt.Errorf("failed to get cluster %s: %w", clusterID, err)
	}
	return cluster, nil
}
