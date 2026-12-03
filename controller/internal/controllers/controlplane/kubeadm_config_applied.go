// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// reconcileKubeadmConfigApplied makes kube-system/kubeadm-config, which joining
// control-plane nodes read, carry the current snapshot, and records it in
// ControlPlaneConfigApplied. On a provisioned cluster, every snapshot runs
// UpdateKubeadmConfigMap before it is recorded, even one that matches the nodes
// or reverts the arguments, because a snapshot in between may have been written
// but not recorded.
//
// It reports whether kubeadm-config is current. Until it is, joins and the
// rollout wait: a node joining from the old kubeadm-config would run the old
// arguments while pinned to the new snapshot, and would never be rolled again.
func (r *reconciler) reconcileKubeadmConfigApplied(ctx context.Context, cluster db.Cluster, cp *controlPlane) (bool, error) {
	// An adopted control plane's operator owns its kubeadm-config, and NVKE never
	// joins or rolls its nodes.
	if cluster.IsAdopted() {
		return true, nil
	}
	current := cluster.ControlPlaneConfig
	recorded := cluster.Conditions.ControlPlaneConfigApplied
	if recorded == current.ConfigurationID {
		return true, nil
	}

	if cluster.Conditions.Provisioned.Status != db.ConditionStatusTrue {
		// kubeadm init writes kubeadm-config from the node's pinned snapshot, so
		// before it there is nothing to rewrite: record a snapshot the nodes
		// agree with, and otherwise wait.
		if recorded != uuid.Nil {
			return false, nil
		}
		for _, pinned := range cp.nodePinnedControlPlaneConfigs {
			if !pinned.KubeadmConfigEqual(current.ControlPlaneConfigSpec) {
				return false, nil
			}
		}
	} else {
		done, err := r.updateKubeadmConfigMap(ctx, cluster)
		if err != nil {
			return false, err
		}
		if !done {
			r.requeueAfter(upgradeWaitRequeueInterval)
			return false, nil
		}
	}

	// Re-read inside this pass's transaction, which holds the cluster row lock,
	// so a condition an earlier step wrote is kept, and write only conditions.
	stored, err := r.db.GetCluster(ctx, cluster.ID)
	if err != nil {
		return false, fmt.Errorf("getting cluster: %w", err)
	}
	stored.Conditions.ControlPlaneConfigApplied = current.ConfigurationID
	if err := r.db.UpdateClusterConditions(ctx, &stored); err != nil {
		return false, fmt.Errorf("recording the control-plane configuration applied to kubeadm-config: %w", err)
	}
	return true, nil
}
