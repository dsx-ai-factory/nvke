// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

func TestProvisionClusterMarksProvisioningFalseWhenTheWorkflowFails(t *testing.T) {
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	env.OnActivity(a.ApplyCAPIClusterResources, mock.Anything, mock.Anything).
		Return(temporal.NewNonRetryableApplicationError("capi apply failed", "Test", nil)).Once()
	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.MatchedBy(func(u activities.ClusterConditionsUpdate) bool {
		p := u.Conditions.Provisioning
		return u.ClusterID == clusterID && p != nil && p.Status == db.ConditionStatusFalse &&
			strings.HasPrefix(p.Message, "Workflow failed: ")
	})).Return(nil).Once()

	env.ExecuteWorkflow(ProvisionCluster, ProvisionClusterInput{ClusterID: clusterID})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

// TestProvisionClusterAdoptedSkipsControlPlaneBuild pins that an adopted
// cluster gets only its CAPI scaffold: no node wait, kube-vip, kubeadm init,
// node-local DNS or PSA labels. Only the activities mocked here may run.
func TestProvisionClusterAdoptedSkipsControlPlaneBuild(t *testing.T) {
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	env.OnActivity(a.ApplyCAPIClusterResources, mock.Anything, mock.Anything).Return(nil).Once()
	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.MatchedBy(func(u activities.ClusterConditionsUpdate) bool {
		return u.ClusterID == clusterID && u.Conditions.Provisioned != nil && u.Conditions.Provisioned.Status == db.ConditionStatusTrue
	})).Return(nil).Once()

	env.ExecuteWorkflow(ProvisionCluster, ProvisionClusterInput{ClusterID: clusterID, Adopted: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

func TestInstallKubeLocalDNSSchedulesInProcessActivity(t *testing.T) {
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	env.OnActivity(a.InstallKubeLocalDNS, mock.Anything, activities.InstallKubeLocalDNSInput{
		ClusterID:                           clusterID,
		ClusterProvisioningConditionMessage: "Installing kube-local DNS",
	}).Return(nil).Once()

	env.ExecuteWorkflow(installKubeLocalDNSTestWorkflow, clusterID)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

func installKubeLocalDNSTestWorkflow(ctx workflow.Context, clusterID uuid.UUID) error {
	return installKubeLocalDNS(ctx, clusterID)
}

func TestLabelSystemNamespacesForPSASchedulesActivityWithConditionMessage(t *testing.T) {
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	env.OnActivity(a.LabelSystemNamespacesForPSA, mock.Anything, activities.LabelSystemNamespacesForPSAInput{
		ClusterID:                           clusterID,
		ClusterProvisioningConditionMessage: "Labeling system namespaces for Pod Security Admission",
	}).Return(nil).Once()

	env.ExecuteWorkflow(labelSystemNamespacesForPSATestWorkflow, clusterID)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

func TestLabelSystemNamespacesForPSARetriesAreBounded(t *testing.T) {
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	env.OnActivity(a.LabelSystemNamespacesForPSA, mock.Anything, mock.Anything).
		Return(errors.New("getting namespace kube-system: not found"))

	attempts := 0
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		if info.ActivityType.Name == "LabelSystemNamespacesForPSA" {
			attempts++
		}
	})

	env.ExecuteWorkflow(labelSystemNamespacesForPSATestWorkflow, clusterID)

	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "failed to label system namespaces for Pod Security Admission")
	require.Equal(t, 10, attempts)
}

func labelSystemNamespacesForPSATestWorkflow(ctx workflow.Context, clusterID uuid.UUID) error {
	return labelSystemNamespacesForPSA(ctx, clusterID, "Labeling system namespaces for Pod Security Admission")
}

// provisionUntilNodeWait runs ProvisionCluster with the CAPI scaffold and, when ensure is set, the Vault step, and stops
// it at the wait for a control-plane node, recording the order they ran in.
func provisionUntilNodeWait(t *testing.T, externalPKI bool, ensure func(context.Context, activities.EnsureClusterVaultAccessInput) error) ([]string, error) {
	t.Helper()
	clusterID := uuid.New()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}
	var calls []string

	env.OnActivity(a.ApplyCAPIClusterResources, mock.Anything, mock.Anything).
		Return(func(context.Context, activities.ApplyCAPIClusterResourcesInput) error {
			calls = append(calls, "ApplyCAPIClusterResources")
			return nil
		}).Once()
	if ensure != nil {
		env.OnActivity(a.EnsureClusterVaultAccess, mock.Anything, activities.EnsureClusterVaultAccessInput{
			ClusterID:                           clusterID,
			ClusterProvisioningConditionMessage: "Creating the cluster's Vault role and policy",
		}).Return(func(ctx context.Context, in activities.EnsureClusterVaultAccessInput) error {
			calls = append(calls, "EnsureClusterVaultAccess")
			return ensure(ctx, in)
		}).Once()
	}
	env.OnActivity(a.WaitForControlPlaneNodeReadyToJoin, mock.Anything, mock.Anything).
		Return(func(context.Context, activities.WaitForControlPlaneNodeReadyToJoinInput) (activities.WaitForControlPlaneNodeReadyToJoinResult, error) {
			calls = append(calls, "WaitForControlPlaneNodeReadyToJoin")
			return activities.WaitForControlPlaneNodeReadyToJoinResult{}, temporal.NewNonRetryableApplicationError("stop here", "Test", nil)
		}).Maybe()
	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.Anything).Return(nil).Maybe()

	env.ExecuteWorkflow(ProvisionCluster, ProvisionClusterInput{ClusterID: clusterID, ExternalPKI: externalPKI})

	require.True(t, env.IsWorkflowCompleted())
	env.AssertExpectations(t)
	return calls, env.GetWorkflowError()
}

func TestProvisionClusterEnsuresVaultAccessBeforeTheControlPlane(t *testing.T) {
	tests := []struct {
		name        string
		externalPKI bool
		ensure      func(context.Context, activities.EnsureClusterVaultAccessInput) error
		wantCalls   []string
		wantErr     string
	}{
		{
			name:        "after the CAPI scaffold and before the node wait",
			externalPKI: true,
			ensure:      func(context.Context, activities.EnsureClusterVaultAccessInput) error { return nil },
			wantCalls:   []string{"ApplyCAPIClusterResources", "EnsureClusterVaultAccess", "WaitForControlPlaneNodeReadyToJoin"},
			wantErr:     "stop here",
		},
		{
			name:        "a Vault refusal stops provisioning before any node is used",
			externalPKI: true,
			ensure: func(context.Context, activities.EnsureClusterVaultAccessInput) error {
				return temporal.NewNonRetryableApplicationError("permission denied", "ClusterVaultAccess", nil)
			},
			wantCalls: []string{"ApplyCAPIClusterResources", "EnsureClusterVaultAccess"},
			wantErr:   "failed to create the cluster's Vault role and policy",
		},
		{
			// Also how a workflow started before ExternalPKI existed replays: the field reads as false.
			name:      "a cluster without external PKI skips it",
			wantCalls: []string{"ApplyCAPIClusterResources", "WaitForControlPlaneNodeReadyToJoin"},
			wantErr:   "stop here",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, err := provisionUntilNodeWait(t, tt.externalPKI, tt.ensure)

			require.ErrorContains(t, err, tt.wantErr)
			require.Equal(t, tt.wantCalls, calls)
		})
	}
}
