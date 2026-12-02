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
// ControlPlaneConfigApplied. Once anything is recorded, every new snapshot runs
// UpdateKubeadmConfigMap, even one that reverts the arguments, because a snapshot
// in between may have been written but not recorded. With nothing recorded, it
// runs only if a node's pinned snapshot differs.
//
// It reports whether kubeadm-config is current. Until it is, joins and the
// rollout wait: a node joining from the old kubeadm-config would run the old
// arguments while pinned to the new snapshot, and would never be rolled again.
func (r *reconciler) reconcileKubeadmConfigApplied(ctx context.Context, cluster db.Cluster, cp *controlPlane) (bool, error) {
	current := cluster.ControlPlaneConfig
	recorded := cluster.Conditions.ControlPlaneConfigApplied
	if recorded == current.ConfigurationID {
		return true, nil
	}

	rewrite := recorded != uuid.Nil
	for _, pinned := range cp.nodePinnedControlPlaneConfigs {
		rewrite = rewrite || !pinned.KubeadmConfigEqual(current.ControlPlaneConfigSpec)
	}
	if rewrite {
		// kubeadm-config is written by kubeadm init; before that there is nothing
		// to rewrite, and init renders from the node's pinned snapshot.
		if cluster.Conditions.Provisioned.Status != db.ConditionStatusTrue {
			return false, nil
		}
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
