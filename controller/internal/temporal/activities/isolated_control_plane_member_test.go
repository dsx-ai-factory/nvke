// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestVerifyIsolatedControlPlaneOptIn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		optedIn   bool
		mode      db.SharedMaterialMode
		wantError string
	}{
		{name: "default cluster fails closed", wantError: "IsolatedControlPlaneBootstrapDisabled"},
		{name: "legacy mode cannot support isolation", optedIn: true, mode: db.SharedMaterialModeLegacy, wantError: "IsolatedControlPlaneRequiresSealedMaterial"},
		{name: "unknown mode cannot support isolation", optedIn: true, mode: "future", wantError: "IsolatedControlPlaneRequiresSealedMaterial"},
		{name: "cluster has opted in with sealed mode", optedIn: true, mode: db.SharedMaterialModeSealed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			database := &testutil.MockDB{}
			database.On("GetCluster", mock.Anything, id).Return(db.Cluster{
				ID: id, IsolatedControlPlaneBootstrap: tc.optedIn, SharedMaterialMode: tc.mode,
			}, nil).Once()
			a := &Activities{db: database}
			err := a.VerifyIsolatedControlPlaneOptIn(t.Context(), id)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.True(t, appErr.NonRetryable())
				require.Equal(t, tc.wantError, appErr.Type())
			}
			database.AssertExpectations(t)
		})
	}
}

func TestRecordIsolatedControlPlaneMember(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recordedID string
		joined     bool
		deleting   bool
		wantUpdate bool
		wantError  string
	}{
		{name: "records new member and join together", wantUpdate: true},
		{name: "replaying the joined member is a no-op", recordedID: "abcd", joined: true},
		{name: "different member is preserved", recordedID: "1234", joined: true, wantError: "ControlPlaneEtcdRecoveryRequired"},
		{name: "node with a pending delete is rejected", deleting: true, wantError: "InvalidIsolatedControlPlaneMember"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), ClusterID: uuid.New(), ControlPlane: true, EtcdMemberID: tc.recordedID}
			node.Conditions.Joined = db.NewCondition(tc.joined, "existing join")
			node.Conditions.DeleteRequested = db.NewCondition(tc.deleting, "delete")
			tx := &testutil.MockTx{}
			tx.On("GetNodeForUpdate", mock.Anything, node.ID).Return(node, nil).Once()
			if tc.wantUpdate {
				tx.On("UpdateNodeControlPlaneMembership", mock.Anything, mock.MatchedBy(func(updated *db.Node) bool {
					return updated.ID == node.ID && updated.EtcdMemberID == "abcd" &&
						updated.Conditions.Joined.Status == db.ConditionStatusTrue &&
						updated.Conditions.Provisioned == node.Conditions.Provisioned
				})).Return(nil).Once()
			}
			database := &testutil.MockDB{MockTx: tx}
			database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
			a := &Activities{db: database}
			err := a.RecordIsolatedControlPlaneMember(t.Context(), IsolatedControlPlaneMember{
				ClusterID: node.ClusterID, NodeID: node.ID, EtcdMemberID: "ABCD",
			})

			if tc.wantError != "" {
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, tc.wantError, appErr.Type())
				require.True(t, appErr.NonRetryable())
			} else {
				require.NoError(t, err)
			}
			tx.AssertExpectations(t)
			database.AssertExpectations(t)
		})
	}
}
