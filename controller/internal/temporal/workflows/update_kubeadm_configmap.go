// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

const (
	//nolint:gosec // Temporal workflow type name, not a credential.
	UpdateKubeadmConfigMapWorkflowType = "UpdateKubeadmConfigMap"

	kubeadmConfigExtraArgsChangeID = "kubeadm-config-extra-args"
)

type UpdateKubeadmConfigMapInput struct {
	ClusterID         uuid.UUID `json:"clusterID"`
	KubernetesVersion string    `json:"kubernetesVersion"`
	// ConfigurationID is the control-plane snapshot whose operator arguments
	// kubeadm-config gets. Runs started before it existed leave it unset.
	ConfigurationID uuid.UUID `json:"configurationID,omitempty"`
}

type UpdateKubeadmConfigMapResult struct {
	Changed bool `json:"changed"`
	// ConfigurationID is the snapshot whose operator arguments the run wrote. A
	// run without the arguments step, such as one on a worker from before it,
	// leaves it unset.
	ConfigurationID uuid.UUID `json:"configurationID,omitempty"`
}

// UpdateKubeadmConfigMap updates the tenant's kubeadm ClusterConfiguration
// through the injected long-lived tenant client.
func UpdateKubeadmConfigMap(ctx workflow.Context, input UpdateKubeadmConfigMapInput) (UpdateKubeadmConfigMapResult, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("Updating kubeadm ConfigMap",
		"clusterID", input.ClusterID,
		"kubernetesVersion", input.KubernetesVersion)

	var a *activities.Activities

	activityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 30 * time.Second,
			MaximumInterval: 2 * time.Minute,
			MaximumAttempts: 3,
		},
	}

	var result activities.UpdateKubeadmKubernetesVersionResult
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, activityOptions),
		a.UpdateKubeadmKubernetesVersion,
		activities.UpdateKubeadmKubernetesVersionInput{
			ClusterID:         input.ClusterID,
			KubernetesVersion: input.KubernetesVersion,
			ConfigurationID:   input.ConfigurationID,
		},
	).Get(ctx, &result); err != nil {
		return UpdateKubeadmConfigMapResult{}, fmt.Errorf("failed to update kubeadm ConfigMap: %w", err)
	}

	// Strictly after the version update. The bootstrap-defrag threshold is
	// gated on the kubernetesVersion this ConfigMap now records, so an upgrade
	// into 1.34 only becomes eligible once the line above has landed.
	var defragResult activities.MergeEtcdDefragKubeadmConfigResult
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, activityOptions),
		a.MergeEtcdDefragKubeadmConfig,
		activities.KubeadmConfigClusterInput{ClusterID: input.ClusterID},
	).Get(ctx, &defragResult); err != nil {
		return UpdateKubeadmConfigMapResult{}, fmt.Errorf("failed to merge etcd defragmentation settings: %w", err)
	}

	// After the version, so the gates NVKE sets are the target version's.
	var argsResult activities.RewriteKubeadmExtraArgsResult
	var argsConfigurationID uuid.UUID
	if workflow.GetVersion(ctx, kubeadmConfigExtraArgsChangeID, workflow.DefaultVersion, 1) != workflow.DefaultVersion &&
		input.ConfigurationID != uuid.Nil {
		if err := workflow.ExecuteActivity(
			workflow.WithActivityOptions(ctx, activityOptions),
			a.RewriteKubeadmExtraArgs,
			activities.RewriteKubeadmExtraArgsInput{ClusterID: input.ClusterID, ConfigurationID: input.ConfigurationID},
		).Get(ctx, &argsResult); err != nil {
			return UpdateKubeadmConfigMapResult{}, fmt.Errorf("failed to rewrite control-plane extraArgs: %w", err)
		}
		argsConfigurationID = input.ConfigurationID
	}

	logger.Info("Updated kubeadm ConfigMap",
		"clusterID", input.ClusterID,
		"kubernetesVersion", input.KubernetesVersion,
		"versionChanged", result.Changed,
		"etcdDefragChanged", defragResult.Changed,
		"extraArgsChanged", argsResult.Changed)

	return UpdateKubeadmConfigMapResult{
		Changed:         result.Changed || defragResult.Changed || argsResult.Changed,
		ConfigurationID: argsConfigurationID,
	}, nil
}
