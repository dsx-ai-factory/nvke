// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodeprovisioningmonitor_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/nodeprovisioningmonitor"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/workflows"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func mockNodeContextFromPool(mockTx *testutil.MockTx, nodeSetID uuid.UUID, nodePool db.NodePool) {
	mockTx.On("GetNodeSet", mock.Anything, nodeSetID).Return(db.NodeSet{
		ID:         nodeSetID,
		NodePoolID: nodePool.ID,
	}, nil)
	mockTx.On("GetNodePool", mock.Anything, nodePool.ID).Return(nodePool, nil)
}

func TestController_Reconcile(t *testing.T) {
	t.Run("skips when timeout disabled", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		controller := nodeprovisioningmonitor.NewController(
			config.Config{},
			slog.Default(),
			dbwrapper.New(mockDB, slog.Default()),
		)

		result, err := controller.Reconcile(context.Background(), dbreconcile.NodeKey(uuid.New()))
		require.NoError(t, err)
		assert.Zero(t, result)
		mockDB.AssertNotCalled(t, "RunInTx", mock.Anything, mock.Anything)
	})

	t.Run("requeues node still within timeout", func(t *testing.T) {
		ctx := context.Background()
		nodeID := uuid.New()
		timeout := 30 * time.Minute
		provisioningStartedAt := time.Now().Add(-5 * time.Minute)
		node := db.Node{
			ID:        nodeID,
			Name:      "worker-0",
			CreatedAt: provisioningStartedAt,
			Conditions: db.NodeConditions{
				Provisioning: db.Condition{
					Status:             db.ConditionStatusTrue,
					LastTransitionTime: provisioningStartedAt,
				},
				Provisioned: db.NewCondition(false, "Not yet provisioned"),
				Deleting:    db.NewCondition(false, "Node is not being deleted"),
			},
		}

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx
		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
		mockTx.On("GetNodeForUpdate", mock.Anything, nodeID).Return(node, nil)

		controller := nodeprovisioningmonitor.NewController(
			config.Config{NodeProvisioningTimeout: timeout},
			slog.Default(),
			dbwrapper.New(mockDB, slog.Default()),
		)

		result, err := controller.Reconcile(ctx, dbreconcile.NodeKey(nodeID))
		require.NoError(t, err)
		expected := timeout - time.Since(provisioningStartedAt)
		assert.InDelta(t, expected.Seconds(), result.RequeueAfter.Seconds(), 2.0)
		assert.Positive(t, result.RequeueAfter)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("recycles stale worker node", func(t *testing.T) {
		ctx := context.Background()
		siteID := uuid.New()
		clusterID := uuid.New()
		nodePoolID := uuid.New()
		nodeSetID := uuid.New()
		nodeID := uuid.New()
		timeout := 30 * time.Minute
		provisioningStartedAt := time.Now().Add(-2 * timeout)

		nodePool := db.NodePool{
			ID:           nodePoolID,
			ClusterID:    clusterID,
			Name:         "workers",
			DesiredCount: 1,
			Conditions:   db.NodePoolConditions{},
		}
		node := db.Node{
			ID:         nodeID,
			NodePoolID: nodePoolID,
			NodeSetID:  nodeSetID,
			Name:       "worker-0",
			CreatedAt:  provisioningStartedAt,
			Conditions: db.NodeConditions{
				Provisioning: db.Condition{
					Status:             db.ConditionStatusTrue,
					Message:            "Waiting for Forge instance to be ready",
					LastTransitionTime: provisioningStartedAt,
				},
				Provisioned: db.NewCondition(false, "Not yet provisioned"),
				Deleting:    db.NewCondition(false, "Node is not being deleted"),
			},
		}

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx
		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
		mockTx.On("GetNodeForUpdate", mock.Anything, nodeID).Return(node, nil)
		mockNodeContextFromPool(mockTx, nodeSetID, nodePool)
		mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{
			ID:   clusterID,
			Name: "test-cluster",
			Nico: &db.NicoClusterProvider{
				SiteID: siteID,
			},
		}, nil)
		mockTx.On("GetNode", mock.Anything, nodeID).Return(node, nil)
		mockTx.On("UpdateNode", mock.Anything, mock.MatchedBy(func(updated *db.Node) bool {
			return updated.ID == nodeID &&
				updated.Conditions.Deleting.Status == db.ConditionStatusTrue &&
				updated.Conditions.Deleting.Message == "Node deletion in progress"
		})).Return(node, nil)
		mockTx.On(
			"CreateWorkflowOutboxEntry",
			mock.Anything,
			constants.TeardownNodeWorkflowType,
			constants.TeardownNodeWorkflowPrefix+nodeID.String(),
			mock.MatchedBy(func(input workflows.TeardownNodeInput) bool {
				return input.NodeID == nodeID && input.Reason == "Node provisioning exceeded timeout of 30m0s"
			}),
		).Return(db.WorkflowOutbox{}, nil)

		controller := nodeprovisioningmonitor.NewController(
			config.Config{NodeProvisioningTimeout: timeout},
			slog.Default(),
			dbwrapper.New(mockDB, slog.Default()),
		)

		result, err := controller.Reconcile(ctx, dbreconcile.NodeKey(nodeID))
		require.NoError(t, err)
		assert.Zero(t, result)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})
}

func TestController_ReconcileBootTimeout(t *testing.T) {
	t.Parallel()

	bootTimeout := 20 * time.Minute
	allocatedNode := func(allocatedAgo time.Duration) db.Node {
		allocatedAt := time.Now().Add(-allocatedAgo)
		return db.Node{
			ID:        uuid.New(),
			NodeSetID: uuid.New(),
			Name:      "worker-0",
			CreatedAt: allocatedAt.Add(-23 * time.Minute),
			Conditions: db.NodeConditions{
				Pending: db.Condition{Status: db.ConditionStatusFalse, LastTransitionTime: allocatedAt},
				Provisioning: db.Condition{
					Status:             db.ConditionStatusTrue,
					Message:            "Waiting for node preflight",
					LastTransitionTime: allocatedAt,
				},
				ReadyToJoin: db.NewCondition(false, ""),
				Provisioned: db.NewCondition(false, "Not yet provisioned"),
				Deleting:    db.NewCondition(false, "Node is not being deleted"),
			},
		}
	}

	tests := []struct {
		name                string
		provisioningTimeout time.Duration
		bootTimeout         time.Duration
		node                func() db.Node
		wantRequeue         time.Duration
		wantRecycle         bool
	}{
		{
			name:                "off leaves the provisioning timeout in charge",
			provisioningTimeout: 2 * time.Hour,
			node:                func() db.Node { return allocatedNode(30 * time.Minute) },
			wantRequeue:         90 * time.Minute,
		},
		{
			name:        "not yet allocated is not counted",
			bootTimeout: bootTimeout,
			node: func() db.Node {
				node := allocatedNode(time.Hour)
				node.Conditions.Pending = db.NewCondition(true, "Waiting for infrastructure allocation")
				return node
			},
		},
		{
			name:        "allocated within the timeout requeues at the boot deadline",
			bootTimeout: bootTimeout,
			node:        func() db.Node { return allocatedNode(5 * time.Minute) },
			wantRequeue: 15 * time.Minute,
		},
		{
			name:                "boot deadline comes before the provisioning deadline",
			provisioningTimeout: 2 * time.Hour,
			bootTimeout:         bootTimeout,
			node:                func() db.Node { return allocatedNode(5 * time.Minute) },
			wantRequeue:         15 * time.Minute,
		},
		{
			name:        "allocated past the timeout and not ready to join is recycled",
			bootTimeout: bootTimeout,
			node:        func() db.Node { return allocatedNode(2 * bootTimeout) },
			wantRecycle: true,
		},
		{
			name:        "ready to join is not recycled",
			bootTimeout: bootTimeout,
			node: func() db.Node {
				node := allocatedNode(2 * bootTimeout)
				node.Conditions.ReadyToJoin = db.NewCondition(true, "Ready to join")
				return node
			},
		},
		{
			name:        "control plane is skipped",
			bootTimeout: bootTimeout,
			node: func() db.Node {
				node := allocatedNode(2 * bootTimeout)
				node.ControlPlane = true
				return node
			},
		},
		{
			name:        "deleting is skipped",
			bootTimeout: bootTimeout,
			node: func() db.Node {
				node := allocatedNode(2 * bootTimeout)
				node.Conditions.Deleting = db.NewCondition(true, "Node deletion in progress")
				return node
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := tc.node()
			clusterID := uuid.New()
			nodePool := db.NodePool{ID: uuid.New(), ClusterID: clusterID, Name: "workers", DesiredCount: 1}
			node.NodePoolID = nodePool.ID

			mockDB := &testutil.MockDB{}
			mockTx := &testutil.MockTx{}
			mockDB.MockTx = mockTx
			mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
			mockTx.On("GetNodeForUpdate", mock.Anything, node.ID).Return(node, nil)
			if tc.wantRecycle {
				mockNodeContextFromPool(mockTx, node.NodeSetID, nodePool)
				mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{
					ID:   clusterID,
					Name: "test-cluster",
					Nico: &db.NicoClusterProvider{SiteID: uuid.New()},
				}, nil)
				mockTx.On("GetNode", mock.Anything, node.ID).Return(node, nil)
				mockTx.On("UpdateNode", mock.Anything, mock.Anything).Return(node, nil)
				mockTx.On(
					"CreateWorkflowOutboxEntry",
					mock.Anything,
					constants.TeardownNodeWorkflowType,
					constants.TeardownNodeWorkflowPrefix+node.ID.String(),
					mock.MatchedBy(func(input workflows.TeardownNodeInput) bool {
						return input.NodeID == node.ID && input.Reason == "Node boot exceeded timeout of 20m0s"
					}),
				).Return(db.WorkflowOutbox{}, nil)
			}

			controller := nodeprovisioningmonitor.NewController(
				config.Config{NodeProvisioningTimeout: tc.provisioningTimeout, NodeBootRemediationBootTimeout: tc.bootTimeout},
				slog.Default(),
				dbwrapper.New(mockDB, slog.Default()),
			)

			result, err := controller.Reconcile(t.Context(), dbreconcile.NodeKey(node.ID))
			require.NoError(t, err)
			assert.InDelta(t, tc.wantRequeue.Seconds(), result.RequeueAfter.Seconds(), 2.0)
			mockDB.AssertExpectations(t)
			mockTx.AssertExpectations(t)
		})
	}
}
