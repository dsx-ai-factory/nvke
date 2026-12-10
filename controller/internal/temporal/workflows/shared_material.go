// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

const (
	// sharedMaterialDeliverChangeID gates DeliverSharedMaterial before a
	// control-plane kubeadm join, in ProvisionNode and JoinNode.
	sharedMaterialDeliverChangeID = "shared-material-deliver"
)

// withSharedMaterialOptions bounds the relay activity to three attempts of two
// minutes each, enough for the few agent calls it makes. Each attempt starts
// over, and the activity marks an error a retry can't fix as non-retryable. A
// failed delivery then fails the JoinNode attempt, whose retry cleans the node
// and delivers again.
func withSharedMaterialOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    1 * time.Minute,
			MaximumAttempts:    3,
		},
	})
}

func deliverSharedMaterial(ctx workflow.Context, clusterID, nodeID uuid.UUID) error {
	var a *activities.Activities
	return workflow.ExecuteActivity(
		withSharedMaterialOptions(ctx),
		a.DeliverSharedMaterial,
		activities.SharedMaterialInput{ClusterID: clusterID, NodeID: nodeID},
	).Get(ctx, nil)
}
