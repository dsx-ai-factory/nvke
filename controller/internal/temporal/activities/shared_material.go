// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
)

const (
	// SharedMaterialRelayUnsupportedType is the type of the non-retryable error
	// KubeadmInit returns when the init node's agent lacks the relay.
	SharedMaterialRelayUnsupportedType = "SharedMaterialRelayUnsupported"
)

// SharedMaterialInput names the joining node of DeliverSharedMaterial. The
// activity takes an ID and returns nothing, so no sealed copy of the shared
// material enters workflow history.
type SharedMaterialInput struct {
	NodeID uuid.UUID
}

// materialRelay returns the relay over this worker's node agent client and
// database.
func (a *Activities) materialRelay() *materialrelay.Relay {
	return materialrelay.NewRelay(agent.NewMaterialRelayAgent(a.nodeAgentClient), a.db)
}

// DeliverSharedMaterial carries the cluster's shared material to a joining
// control-plane node, before kubeadm join. It does nothing for a legacy cluster
// or a worker.
func (a *Activities) DeliverSharedMaterial(ctx context.Context, input SharedMaterialInput) error {
	node, err := a.GetNode(ctx, input.NodeID)
	if err != nil {
		return err
	}
	if !node.ControlPlane {
		return nil
	}
	cluster, err := a.GetCluster(ctx, node.ClusterID)
	if err != nil {
		return err
	}
	if cluster.IsolatedControlPlaneBootstrap {
		if err := requireSealedControlPlaneBootstrap(cluster); err != nil {
			return err
		}
	}
	if !usesSharedMaterialRelay(cluster) {
		return nil
	}
	return sharedMaterialError("failed to deliver shared material", a.materialRelay().Join(ctx, cluster, node))
}

// usesSharedMaterialRelay applies the legacy default to cluster records that
// have no mode. The relay validates any explicit mode before contacting agents.
func usesSharedMaterialRelay(cluster db.Cluster) bool {
	return cluster.SharedMaterialMode != "" && materialrelay.UsesRelay(cluster)
}

// sharedMaterialError wraps a relay error. The relay's and the agent's errors
// name nodes, files and checks, never key contents, because Temporal records
// the message in history and the workflow copies it into node or cluster
// conditions.
func sharedMaterialError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}
