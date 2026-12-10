// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
)

const (
	// SharedMaterialRelayUnsupportedType is the type of the non-retryable error
	// KubeadmInit returns when the init node's agent lacks the relay.
	SharedMaterialRelayUnsupportedType = "SharedMaterialRelayUnsupported"
)

// SharedMaterialInput names the cluster and node of DeliverSharedMaterial.
// The activity takes IDs and returns nothing, so no sealed copy of the shared
// material enters workflow history.
type SharedMaterialInput struct {
	ClusterID uuid.UUID
	NodeID    uuid.UUID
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
	cluster, err := a.GetCluster(ctx, input.ClusterID)
	if err != nil {
		return err
	}
	if !materialrelay.UsesRelay(cluster) {
		return nil
	}
	node, err := a.GetNode(ctx, input.NodeID)
	if err != nil {
		return err
	}
	if !node.ControlPlane {
		return nil
	}
	return sharedMaterialError("failed to deliver shared material", a.materialRelay().Join(ctx, cluster, node))
}

// sharedMaterialError wraps a relay error. The relay's and the agent's errors
// name nodes, files and checks, never key contents, because Temporal records
// the message in history and the workflow copies it into node or cluster
// conditions. An error that a retry can't fix is non-retryable.
func sharedMaterialError(action string, err error) error {
	if err == nil {
		return nil
	}
	if materialrelay.IsPermanent(err) {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("%s: %s", action, err), "SharedMaterialRelayFailed", nil)
	}
	return fmt.Errorf("%s: %w", action, err)
}
