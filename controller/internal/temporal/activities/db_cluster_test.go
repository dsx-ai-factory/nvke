// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestUpdateClusterConditionsLocksAndPreservesOtherConditions(t *testing.T) {
	for _, status := range []db.ConditionStatus{db.ConditionStatusTrue, db.ConditionStatusFalse, db.ConditionStatusUnknown} {
		t.Run(string(status), func(t *testing.T) {
			clusterID := uuid.New()
			updateFailed := db.Condition{Status: status, Message: "previous update failure", LastTransitionTime: time.Now()}
			upgrading := db.NewCondition(true, "Upgrade in progress")
			bootstrapReady := db.NewCondition(true, "Control plane can accept node joins")
			database := &testutil.MockDB{MockTx: &testutil.MockTx{}}
			database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
			database.MockTx.On("GetClusterForUpdate", mock.Anything, clusterID).Return(db.Cluster{
				ID: clusterID,
				Conditions: db.ClusterConditions{
					UpdateFailed: &updateFailed, ControlPlaneUpgrading: upgrading, ControlPlaneBootstrapReady: bootstrapReady,
				},
			}, nil).Once()
			database.MockTx.On("UpdateCluster", mock.Anything, mock.MatchedBy(func(c *db.Cluster) bool {
				return c.ID == clusterID && c.Conditions.UpdateFailed.Equal(updateFailed) &&
					c.Conditions.ControlPlaneUpgrading.Equal(upgrading) &&
					c.Conditions.ControlPlaneBootstrapReady.Equal(bootstrapReady) &&
					c.Conditions.Provisioned.Status == db.ConditionStatusTrue && c.Conditions.Provisioned.Message == "Provisioned"
			})).Return(db.Cluster{}, nil).Once()
			a := &Activities{db: database}
			err := a.UpdateClusterConditions(context.Background(), ClusterConditionsUpdate{
				ClusterID:  clusterID,
				Conditions: ClusterConditions{Provisioned: &ConditionUpdate{Status: db.ConditionStatusTrue, Message: "Provisioned"}},
			})
			require.NoError(t, err)
			database.AssertExpectations(t)
			database.MockTx.AssertExpectations(t)
		})
	}
}

func TestUpdateClusterConditionsErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readErr  error
		writeErr error
	}{
		{name: "missing", readErr: db.ErrNotFound},
		{name: "read failed", readErr: errors.New("read failed")},
		{name: "write failed", writeErr: errors.New("write failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := uuid.New()
			database := &testutil.MockDB{MockTx: &testutil.MockTx{}}
			database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
			database.MockTx.On("GetClusterForUpdate", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID}, tc.readErr).Once()
			if tc.readErr == nil {
				database.MockTx.On("UpdateCluster", mock.Anything, mock.Anything).Return(db.Cluster{}, tc.writeErr).Once()
			}
			a := &Activities{db: database}
			err := a.UpdateClusterConditions(context.Background(), ClusterConditionsUpdate{ClusterID: clusterID})
			require.Error(t, err)
			switch {
			case errors.Is(tc.readErr, db.ErrNotFound):
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.True(t, appErr.NonRetryable())
			case tc.readErr != nil:
				require.ErrorIs(t, err, tc.readErr)
			default:
				require.ErrorIs(t, err, tc.writeErr)
			}
			database.AssertExpectations(t)
			database.MockTx.AssertExpectations(t)
		})
	}
}

// TestDeleteAdoptedClusterRecords pins that forgetting an adopted cluster
// deletes its adopted node rows before the cluster row, and refuses when a
// node that is not adopted, a worker, is still recorded.
func TestDeleteAdoptedClusterRecords(t *testing.T) {
	clusterID := uuid.New()
	cpA := db.Node{ID: uuid.New(), Name: "cp-a", ClusterID: clusterID}
	cpA.Conditions.Adopted = db.NewCondition(true, "Adopted")
	cpB := db.Node{ID: uuid.New(), Name: "cp-b", ClusterID: clusterID}
	cpB.Conditions.Adopted = db.NewCondition(true, "Adopted")
	worker := db.Node{ID: uuid.New(), Name: "worker-a", ClusterID: clusterID}

	tests := []struct {
		name    string
		nodes   []db.Node
		wantErr string
	}{
		{name: "adopted nodes, then the cluster, are deleted", nodes: []db.Node{cpA, cpB}},
		{name: "a recorded worker refuses the delete", nodes: []db.Node{cpA, worker}, wantErr: "node pool must be deleted first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var order []string
			database := &testutil.MockDB{MockTx: &testutil.MockTx{}}
			database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
			database.MockTx.On("ListNodes", mock.Anything, db.NodeFilters{ClusterID: &clusterID}).Return(tt.nodes, nil).Once()
			database.MockTx.On("DeleteNode", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { order = append(order, args.Get(1).(uuid.UUID).String()) }).Return(nil)
			database.MockTx.On("DeleteCluster", mock.Anything, clusterID).
				Run(func(mock.Arguments) { order = append(order, "cluster") }).Return(nil).Maybe()
			a := &Activities{db: database}

			err := a.DeleteAdoptedClusterRecords(context.Background(), clusterID)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				database.MockTx.AssertNotCalled(t, "DeleteCluster", mock.Anything, mock.Anything)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{cpA.ID.String(), cpB.ID.String(), "cluster"}, order)
		})
	}
}
