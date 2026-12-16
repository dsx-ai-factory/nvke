// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestKubeadmInitWithCNIVerifiesExternalPKI(t *testing.T) {
	tests := []struct {
		name        string
		externalPKI bool
		verifyErr   error
		wantOrder   []string
		wantFailure string
	}{
		{
			name:        "the check runs after kubeadm init and before the post-init CNI",
			externalPKI: true,
			wantOrder:   []string{"KubeadmInit", "VerifyExternalPKI", "InstallCNI"},
		},
		{
			name:        "a failed check stops provisioning before the CNI",
			externalPKI: true,
			verifyErr:   temporal.NewNonRetryableApplicationError("kubernetes CA: is self-signed", "ExternalPKIFailed", nil),
			wantOrder:   []string{"KubeadmInit", "VerifyExternalPKI"},
			wantFailure: "kubernetes CA: is self-signed",
		},
		{
			// Also how a workflow started before ExternalPKI existed replays: the field reads as false.
			name:      "a cluster without external PKI skips the check",
			wantOrder: []string{"KubeadmInit", "InstallCNI"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clusterID, nodeID := uuid.New(), uuid.New()
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()

			store := &testutil.MockDB{}
			store.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID, CniPlugin: db.CNICalico}, nil).Maybe()
			installMode := activities.NewActivities(config.Config{InstallCNIAfterInit: true}, store, nil, nil, "", nil, "")
			env.RegisterActivity(installMode.CNIInstallMode)

			var order []string
			a := &activities.Activities{}
			env.OnActivity(a.KubeadmInit, mock.Anything, mock.Anything).Return(func(context.Context, activities.KubeadmInitInput) error {
				order = append(order, "KubeadmInit")
				return nil
			})
			env.OnActivity(a.VerifyExternalPKI, mock.Anything, mock.Anything).Return(func(_ context.Context, in activities.VerifyExternalPKIInput) error {
				order = append(order, "VerifyExternalPKI")
				assert.Equal(t, activities.VerifyExternalPKIInput{ClusterID: clusterID, InitialNodeID: nodeID}, in)
				return tt.verifyErr
			})
			env.OnActivity(a.InstallCNI, mock.Anything, mock.Anything).Return(func(context.Context, activities.InstallCNIInput) error {
				order = append(order, "InstallCNI")
				return nil
			}).Maybe()

			env.ExecuteWorkflow(kubeadmInitWithCNITestWorkflow, kubeadmInitWithCNITestInput{ClusterID: clusterID, InitialNodeID: nodeID, ExternalPKI: tt.externalPKI})

			require.True(t, env.IsWorkflowCompleted())
			if tt.wantFailure != "" {
				require.ErrorContains(t, env.GetWorkflowError(), tt.wantFailure)
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			assert.Equal(t, tt.wantOrder, order)
		})
	}
}
