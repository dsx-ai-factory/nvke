// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

// reconcileStaleUnjoinedControlPlaneNodes records a delete for one control-plane
// node that never joined and is pinned to a replaced snapshot, such as a surge
// node stuck on a bad argument that has since been corrected. It acts only once
// the cluster is provisioned, kubeadm-config carries the current snapshot and no
// other delete is in flight. It reports whether it recorded a delete.
func (r *reconciler) reconcileStaleUnjoinedControlPlaneNodes(
	ctx context.Context,
	cluster db.Cluster,
	cp *controlPlane,
	kubeadmConfigApplied bool,
) (bool, error) {
	if !kubeadmConfigApplied || cluster.Conditions.Provisioned.Status != db.ConditionStatusTrue || cp.hasDeleteInFlight() {
		return false, nil
	}
	current := cluster.ControlPlaneConfig
	for _, node := range cp.nodes {
		if !node.IsManagedByControlPlaneController() ||
			node.Conditions.Joined.Status == db.ConditionStatusTrue ||
			node.ControlPlaneConfigurationID == current.ConfigurationID {
			continue
		}
		pinned, ok := cp.nodePinnedControlPlaneConfigs[node.ControlPlaneConfigurationID]
		if !ok || !db.IsControlPlaneRolloutRequired(pinned, current.ControlPlaneConfigSpec) {
			continue
		}

		r.logger.Info("Recording delete for a control-plane node that never joined and is pinned to a replaced configuration",
			"clusterID", cluster.ID,
			"nodeID", node.ID,
			"nodeName", node.Name,
			"pinnedConfigurationID", node.ControlPlaneConfigurationID,
			"currentConfigurationID", current.ConfigurationID,
		)
		if err := nodes.DeleteWithTx(ctx, r.db, node.ID,
			nodes.WithReason("stale-control-plane-configuration"),
			nodes.WithAllowCPNode(true),
			// A node that never joined isn't serving the API the live guard
			// protects; teardown removes any etcd member it added.
			nodes.WithSkipLiveDeleteGuard(),
		); err != nil {
			return false, fmt.Errorf("recording delete for control-plane node %s (%s): %w", node.ID, node.Name, err)
		}
		return true, nil
	}
	return false, nil
}
