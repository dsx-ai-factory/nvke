// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

// IsolatedControlPlaneMember describes the observed etcd voter for one node.
type IsolatedControlPlaneMember struct {
	ClusterID    uuid.UUID
	NodeID       uuid.UUID
	EtcdMemberID string
}

// VerifyIsolatedControlPlaneOptIn checks the stored mode before a workflow
// starts isolated bootstrap or delivers shared PKI.
func (a *Activities) VerifyIsolatedControlPlaneOptIn(ctx context.Context, clusterID uuid.UUID) error {
	cluster, err := a.GetCluster(ctx, clusterID)
	if err != nil {
		return err
	}
	if !cluster.IsolatedControlPlaneBootstrap {
		return temporal.NewNonRetryableApplicationError(
			"cluster has not opted into isolated control-plane bootstrap", "IsolatedControlPlaneBootstrapDisabled", nil,
		)
	}
	return requireSealedControlPlaneBootstrap(cluster)
}

func requireSealedControlPlaneBootstrap(cluster db.Cluster) error {
	if cluster.SharedMaterialMode != db.SharedMaterialModeSealed {
		return temporal.NewNonRetryableApplicationError(
			"isolated control-plane bootstrap requires sealed shared material", "IsolatedControlPlaneRequiresSealedMaterial", nil,
		)
	}
	return nil
}

// RecordIsolatedControlPlaneMember records the verified member ID and Joined
// state together. Machine post-join readiness is owned separately.
func (a *Activities) RecordIsolatedControlPlaneMember(ctx context.Context, input IsolatedControlPlaneMember) error {
	id, err := strconv.ParseUint(input.EtcdMemberID, 16, 64)
	if err != nil || id == 0 || input.ClusterID == uuid.Nil || input.NodeID == uuid.Nil {
		return temporal.NewNonRetryableApplicationError(
			"cluster ID, node ID and a valid etcd member ID are required", "InvalidIsolatedControlPlaneMember", nil,
		)
	}
	memberID := strconv.FormatUint(id, 16)
	return a.db.RunInTx(ctx, func(ctx context.Context, tx db.Tx) error {
		node, err := tx.GetNodeForUpdate(ctx, input.NodeID)
		if err != nil {
			return nonRetryableIfNotFound("isolated control-plane node no longer exists", err)
		}
		if node.ClusterID != input.ClusterID || !node.ControlPlane || nodes.IsDeleteInFlight(node) {
			return temporal.NewNonRetryableApplicationError(
				"etcd member can only be recorded on its own control-plane node without a delete in flight",
				"InvalidIsolatedControlPlaneMember", nil,
			)
		}
		if node.EtcdMemberID != "" && node.EtcdMemberID != memberID {
			return temporal.NewNonRetryableApplicationError(
				"node already has a different etcd member ID", "ControlPlaneEtcdRecoveryRequired", nil,
			)
		}
		if node.EtcdMemberID == memberID && node.Conditions.Joined.Status == db.ConditionStatusTrue {
			return nil
		}
		node.EtcdMemberID = memberID
		node.Conditions.Joined = db.NewCondition(true, "Isolated control-plane bootstrap completed")
		if err := tx.UpdateNodeControlPlaneMembership(ctx, &node); err != nil {
			return fmt.Errorf("saving isolated control-plane member: %w", err)
		}
		return nil
	})
}
