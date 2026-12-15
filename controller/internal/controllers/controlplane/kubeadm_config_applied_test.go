// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	tc "go.temporal.io/sdk/client"
	temporalmocks "go.temporal.io/sdk/mocks"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/workflows"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestReconcileKubeadmConfigApplied(t *testing.T) {
	clusterID := uuid.New()
	oldID, currentID := uuid.New(), uuid.New()
	workflowID := constants.UpdateKubeadmCMWorkflowPrefix + clusterID.String() + "-" + currentID.String()

	base := db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.3"}
	withArgs := base
	withArgs.SchedulerExtraArgs = map[string]string{"feature-gates": "SchedulerAsyncAPICalls=true"}

	notFound := func() (*tc.WorkflowExecutionDescription, error) {
		return nil, serviceerror.NewNotFound("workflow not found")
	}
	completed := func() (*tc.WorkflowExecutionDescription, error) {
		return &tc.WorkflowExecutionDescription{RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
				CloseTime: timestamppb.New(time.Now()),
				Status:    enums.WORKFLOW_EXECUTION_STATUS_COMPLETED,
			},
		}}, nil
	}

	tests := []struct {
		name        string
		current     db.ControlPlaneConfigSpec
		recorded    uuid.UUID
		pinned      db.ControlPlaneConfigSpec // every node's pinned snapshot
		unprovision bool
		adopted     bool
		describe    func() (*tc.WorkflowExecutionDescription, error)
		ran         uuid.UUID // the snapshot a completed run reports
		wantStart   bool
		wantRerun   bool // started again over a completed run
		wantRecord  bool
		wantApplied bool
	}{
		{
			name:        "already recorded",
			current:     withArgs,
			recorded:    currentID,
			wantApplied: true,
		},
		{
			// With nothing recorded, X's run can write kubeadm-config and a change
			// back to the nodes' arguments land before X is recorded.
			name:      "an existing cluster whose nodes agree still starts the rewrite",
			current:   withArgs,
			pinned:    withArgs,
			describe:  notFound,
			wantStart: true,
		},
		{
			name:        "an unchanged cluster is recorded once the rewrite completes",
			current:     withArgs,
			pinned:      withArgs,
			describe:    completed,
			ran:         currentID,
			wantRecord:  true,
			wantApplied: true,
		},
		{
			name:        "a new cluster whose nodes agree is recorded before kubeadm init",
			current:     withArgs,
			pinned:      withArgs,
			unprovision: true,
			wantRecord:  true,
			wantApplied: true,
		},
		{
			name:      "an argument change starts the rewrite and waits",
			current:   withArgs,
			pinned:    base,
			describe:  notFound,
			wantStart: true,
		},
		{
			name:        "the snapshot is recorded once the rewrite completes",
			current:     withArgs,
			pinned:      base,
			describe:    completed,
			ran:         currentID,
			wantRecord:  true,
			wantApplied: true,
		},
		{
			// A worker from before the arguments step finished the run during a
			// rolling deploy: kubeadm-config has the old arguments.
			name:      "a run that skipped the arguments starts again",
			current:   withArgs,
			pinned:    base,
			describe:  completed,
			wantStart: true,
			wantRerun: true,
		},
		{
			name:      "a run that wrote another snapshot's arguments starts again",
			current:   withArgs,
			pinned:    base,
			describe:  completed,
			ran:       oldID,
			wantStart: true,
			wantRerun: true,
		},
		{
			name:      "any change after a recorded snapshot starts the rewrite",
			current:   withArgs,
			recorded:  oldID,
			pinned:    withArgs,
			describe:  notFound,
			wantStart: true,
		},
		{
			// Y is recorded, Z1's run writes other arguments, and Z2 restores Y's
			// before Z1 is recorded: kubeadm-config holds Z1's until Z2's run.
			name:      "a change back to the recorded arguments still starts the rewrite",
			current:   base,
			recorded:  oldID,
			pinned:    base,
			describe:  notFound,
			wantStart: true,
		},
		{
			name:        "an adopted cluster's kubeadm-config is left to its operator",
			current:     withArgs,
			pinned:      withArgs,
			adopted:     true,
			wantApplied: true,
		},
		{
			name:        "an adopted cluster is left alone after another snapshot",
			current:     withArgs,
			recorded:    oldID,
			pinned:      base,
			adopted:     true,
			wantApplied: true,
		},
		{
			name:        "nothing is rewritten before kubeadm init",
			current:     withArgs,
			pinned:      base,
			unprovision: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{
				ID:                clusterID,
				Name:              "tenant",
				KubernetesVersion: tt.current.KubernetesVersion,
				ControlPlaneConfig: db.ControlPlaneConfig{
					ConfigurationID:        currentID,
					ControlPlaneConfigSpec: tt.current,
				},
				Conditions: db.ClusterConditions{
					Provisioned:               db.NewCondition(!tt.unprovision, "provisioned"),
					Adopted:                   db.NewCondition(tt.adopted, "adopted"),
					ControlPlaneConfigApplied: tt.recorded,
				},
			}
			cp := &controlPlane{nodePinnedControlPlaneConfigs: map[uuid.UUID]db.ControlPlaneConfigSpec{oldID: tt.pinned}}

			database := &testutil.MockTx{}
			var stored db.Cluster
			if tt.wantRecord {
				database.On("GetCluster", mock.Anything, clusterID).Return(cluster, nil).Once()
				database.On("UpdateClusterConditions", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					stored = *args.Get(1).(*db.Cluster)
				}).Return(nil).Once()
			}
			temporalClient := &temporalmocks.Client{}
			if tt.describe != nil {
				desc, err := tt.describe()
				temporalClient.On("DescribeWorkflow", mock.Anything, workflowID, "").Return(desc, err).Once()
				if err == nil {
					finished := &temporalmocks.WorkflowRun{}
					finished.On("Get", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
						*args.Get(1).(*workflows.UpdateKubeadmConfigMapResult) = workflows.UpdateKubeadmConfigMapResult{ConfigurationID: tt.ran}
					}).Return(nil).Once()
					temporalClient.On("GetWorkflow", mock.Anything, workflowID, "").Return(finished).Once()
				}
			}
			var started tc.StartWorkflowOptions
			if tt.wantStart {
				run := &temporalmocks.WorkflowRun{}
				run.On("GetRunID").Return("run").Maybe()
				temporalClient.On("ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					started = args.Get(1).(tc.StartWorkflowOptions)
				}).Return(run, nil).Once()
			}

			r := &reconciler{
				cfg:                      config.Config{TemporalTaskQueue: "test-task-queue"},
				logger:                   slog.New(slog.DiscardHandler),
				db:                       database,
				controllerTemporalClient: temporalClient,
			}
			applied, err := r.reconcileKubeadmConfigApplied(t.Context(), cluster, cp)
			require.NoError(t, err)
			assert.Equal(t, tt.wantApplied, applied)
			if tt.wantRecord {
				assert.Equal(t, currentID, stored.Conditions.ControlPlaneConfigApplied)
			}
			if tt.wantStart {
				assert.Equal(t, upgradeWaitRequeueInterval, r.requeue)
				wantPolicy := enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY
				if tt.wantRerun {
					wantPolicy = enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
				}
				assert.Equal(t, wantPolicy, started.WorkflowIDReusePolicy)
			}
			database.AssertExpectations(t)
			temporalClient.AssertExpectations(t)
		})
	}
}
