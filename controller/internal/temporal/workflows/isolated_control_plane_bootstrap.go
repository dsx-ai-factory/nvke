// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

const (
	isolatedControlPlaneBootstrapChangeID = "isolated-control-plane-bootstrap"
)

func useIsolatedControlPlaneBootstrap(ctx workflow.Context, optedIn bool) bool {
	return optedIn && workflow.GetVersion(ctx, isolatedControlPlaneBootstrapChangeID, workflow.DefaultVersion, 1) >= 1
}

func verifyIsolatedControlPlaneOptIn(ctx workflow.Context, clusterID uuid.UUID) error {
	var a *activities.Activities
	return workflow.ExecuteActivity(withDBOptions(ctx), a.VerifyIsolatedControlPlaneOptIn, clusterID).Get(ctx, nil)
}

func initIsolatedControlPlane(ctx workflow.Context, clusterID, nodeID uuid.UUID) error {
	var a *activities.Activities

	result, err := bootstrapIsolatedControlPlane(ctx, clusterID, nodeID, "init", a.InitControlPlane)
	if err != nil {
		return fmt.Errorf("initializing isolated control plane: %w", err)
	}

	if err := installCNI(ctx, clusterID, nodeID, true); err != nil {
		return err
	}
	return recordIsolatedControlPlaneMember(ctx, clusterID, nodeID, result.EtcdMemberID)
}

func runControlPlaneJoin(
	ctx workflow.Context,
	input JoinNodeInput,
	nodeCtx activities.NodeProvisioningContext,
	labels nodeMetricLabels,
	isolated bool,
) error {
	if !isolated {
		return joinProvisionedNode(ctx, input.NodeID, nodeCtx, labels, true)
	}
	if !nodeCtx.ControlPlane || input.ClusterID == uuid.Nil {
		return temporal.NewNonRetryableApplicationError(
			"isolated join requires a control-plane node and cluster ID", "InvalidIsolatedControlPlaneJoin", nil,
		)
	}
	if err := verifyIsolatedControlPlaneOptIn(ctx, input.ClusterID); err != nil {
		return err
	}
	if nodeCtx.ManagedByNodePool {
		if err := waitForNodePoolProvisioning(ctx, input.NodeID); err != nil {
			return fmt.Errorf("waiting for control-plane node pool provisioning: %w", err)
		}
	}
	return joinIsolatedControlPlane(ctx, input.ClusterID, input.NodeID)
}

func joinIsolatedControlPlane(ctx workflow.Context, clusterID, nodeID uuid.UUID) error {
	var a *activities.Activities

	joined, err := isNodeJoined(ctx, nodeID)
	if err != nil {
		return fmt.Errorf("checking isolated control-plane membership: %w", err)
	}
	if joined {
		// A confirmed member releases the control-plane controller's serialized
		// join slot. A later workflow retry must leave its membership alone.
		return nil
	}

	if err := deliverSharedMaterial(ctx, nodeID); err != nil {
		return fmt.Errorf("delivering shared PKI to isolated control-plane node: %w", err)
	}

	result, err := bootstrapIsolatedControlPlane(ctx, clusterID, nodeID, "join", a.JoinControlPlane)
	if err != nil {
		// Recovery is an explicit controller decision. Running the legacy
		// cleanup here could remove a live voter or erase PKI the relay installed.
		return fmt.Errorf("joining isolated control plane: %w", err)
	}
	if err := configureIsolatedJoinKubeVip(ctx, clusterID, nodeID); err != nil {
		return err
	}
	return recordIsolatedControlPlaneMember(ctx, clusterID, nodeID, result.EtcdMemberID)
}

func bootstrapIsolatedControlPlane(
	ctx workflow.Context,
	clusterID, nodeID uuid.UUID,
	phase string,
	call func(context.Context, activities.ControlPlaneBootstrapInput) (activities.ControlPlaneBootstrapResult, error),
) (activities.ControlPlaneBootstrapResult, error) {
	options := workflow.ActivityOptions{
		StartToCloseTimeout: 15 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: time.Second,
			MaximumInterval: time.Minute,
			MaximumAttempts: 3,
		},
	}
	var result activities.ControlPlaneBootstrapResult
	err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, options), call, activities.ControlPlaneBootstrapInput{
		ClusterID: clusterID,
		NodeID:    nodeID,
		// One attempt follows the node through Temporal retries and restarts.
		// A controller-authorized recovery will have to assign a new ID.
		OperationID: "isolated-control-plane-" + phase + "-" + nodeID.String(),
	}).Get(ctx, &result)
	return result, err
}

func configureIsolatedJoinKubeVip(ctx workflow.Context, clusterID, nodeID uuid.UUID) error {
	var a *activities.Activities

	activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	if err := workflow.ExecuteActivity(activityCtx, a.ConfigureKubeVip, activities.ConfigureKubeVipInput{
		NodeID: nodeID, ClusterID: clusterID, NodeProvisioningConditionMessage: "Configuring kube-vip",
	}).Get(ctx, nil); err != nil {
		return fmt.Errorf("configuring kube-vip on isolated control-plane node: %w", err)
	}
	return nil
}

func recordIsolatedControlPlaneMember(ctx workflow.Context, clusterID, nodeID uuid.UUID, memberID string) error {
	var a *activities.Activities

	err := workflow.ExecuteActivity(withDBOptions(ctx), a.RecordIsolatedControlPlaneMember, activities.IsolatedControlPlaneMember{
		ClusterID: clusterID, NodeID: nodeID, EtcdMemberID: memberID,
	}).Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("recording isolated control-plane member: %w", err)
	}
	return nil
}
