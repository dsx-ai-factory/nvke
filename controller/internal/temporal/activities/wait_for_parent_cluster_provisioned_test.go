// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestWaitForParentClusterProvisionedAdmitsNodePools(t *testing.T) {
	for _, tc := range []struct {
		name        string
		isolated    bool
		provisioned bool
		bootstrap   db.Condition
		admitted    bool
	}{
		{name: "registered and provisioned", provisioned: true, admitted: true},
		{name: "registered and provisioning", bootstrap: db.NewCondition(true, "seed ready")},
		{name: "isolated and provisioning before seed", isolated: true},
		{name: "isolated and provisioning after seed", isolated: true, bootstrap: db.NewCondition(true, "seed ready"), admitted: true},
		{name: "previous isolated cluster already provisioned", isolated: true, provisioned: true, admitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := db.Cluster{
				ID: uuid.New(),
				Conditions: db.ClusterConditions{
					Provisioned:                db.NewCondition(tc.provisioned, "cluster provisioning"),
					ControlPlaneBootstrapReady: tc.bootstrap,
				},
				IsolatedControlPlaneBootstrap: tc.isolated,
			}
			pool := db.NodePool{ID: uuid.New(), ClusterID: cluster.ID}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			database := &testutil.MockDB{}
			database.On("GetNodePool", mock.Anything, pool.ID).Return(pool, nil).Once()
			database.On("GetCluster", mock.Anything, cluster.ID).Run(func(mock.Arguments) {
				// Observe whether the activity returns success or tries to keep polling.
				if !tc.admitted {
					cancel()
				}
			}).Return(cluster, nil).Once()
			a := &Activities{db: database}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.SetWorkerOptions(worker.Options{BackgroundActivityContext: ctx})
			env.RegisterActivity(a.WaitForParentClusterProvisioned)

			_, err := env.ExecuteActivity(a.WaitForParentClusterProvisioned, WaitForParentClusterProvisionedInput{NodePoolID: pool.ID})

			if tc.admitted {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, context.Canceled.Error())
			}
			database.AssertExpectations(t)
		})
	}
}
