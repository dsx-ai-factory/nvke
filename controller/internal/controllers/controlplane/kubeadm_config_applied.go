// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// reconcileKubeadmConfigApplied makes kube-system/kubeadm-config carry the
// cluster's current control-plane snapshot, which every joining control-plane
// node reads, and records the snapshot in ControlPlaneConfigApplied once it
// does. Any change after a recorded snapshot runs the UpdateKubeadmConfigMap
// workflow for the current one, even a change back to the recorded arguments:
// a snapshot in between may have written its own before being recorded. With
// nothing recorded, the run is needed only when the nodes' pinned snapshots,
// which kubeadm-config was rendered from, differ from the current one.
//
// It reports whether kubeadm-config carries the current snapshot. Until it
// does, no control-plane node may join and the rollout waits: a node joining
// from the old kubeadm-config would run the old arguments while pinned to the
// new snapshot, and would never be rolled again.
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
