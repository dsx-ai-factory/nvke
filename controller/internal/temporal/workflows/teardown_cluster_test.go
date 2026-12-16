// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

// callRecorder records the order teardown steps run in.
type callRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *callRecorder) record(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, name)
}

func (r *callRecorder) indexOf(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Index(r.calls, name)
}

// TestTeardownClusterDeletesCAPIClusterBeforeClusterRow pins the ordering that
// makes tenant-access cleanup safe without an explicit teardown step: the
// tenant-access controller owns its published Secrets by a reference to the
// CAPI Cluster, so deleting that Cluster (and waiting for it to finish
// deleting) before the DB row is what lets Kubernetes GC remove them, with no
// Temporal-driven Secret deletion required.
func TestTeardownClusterDeletesCAPIClusterBeforeClusterRow(t *testing.T) {
	clusterID := uuid.New()

	rec := &callRecorder{}

	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{DeadlockDetectionTimeout: 5 * time.Second})

	a := activities.NewActivities(config.Config{}, nil, nil, nil, "", nil, "")

	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.Anything).Return(nil).Maybe()
	env.OnActivity(a.TriggerClusterTeardownNodePools, mock.Anything, mock.Anything).
		Return(activities.TriggerClusterTeardownNodePoolsResult{}, nil)
	env.OnActivity(a.WaitForClusterNodePoolsDeleted, mock.Anything, mock.Anything).
		Return(activities.WaitForClusterNodePoolsDeletedResult{}, nil)
	env.OnActivity(a.TriggerClusterTeardownControlPlaneNodes, mock.Anything, mock.Anything).
		Return(activities.TriggerClusterTeardownControlPlaneNodesResult{}, nil)
	env.OnActivity(a.WaitForClusterControlPlaneNodesDeleted, mock.Anything, mock.Anything).
		Return(activities.WaitForClusterControlPlaneNodesDeletedResult{}, nil)
	env.OnActivity(a.DeleteEtcdEncryptionKeySecret, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.DeleteClusterVaultAccess, mock.Anything, mock.Anything).Return(nil).Maybe()

	env.OnActivity(a.DeleteCAPIClusterResources, mock.Anything, mock.Anything).
		Return(func(context.Context, activities.DeleteCAPIClusterResourcesInput) error {
			rec.record("DeleteCAPIClusterResources")
			return nil
		})
	env.OnActivity(a.DeleteCluster, mock.Anything, mock.Anything).
		Return(func(context.Context, uuid.UUID) error {
			rec.record("DeleteCluster")
			return nil
		})

	env.OnRequestCancelExternalWorkflow(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	env.ExecuteWorkflow(TeardownCluster, TeardownClusterInput{ClusterID: clusterID})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	capiIdx := rec.indexOf("DeleteCAPIClusterResources")
	rowIdx := rec.indexOf("DeleteCluster")
	require.NotEqual(t, -1, capiIdx, "DeleteCAPIClusterResources should run")
	require.NotEqual(t, -1, rowIdx, "DeleteCluster should run")
	assert.Less(t, capiIdx, rowIdx,
		"the CAPI cluster (and, via GC, its owned tenant-access Secrets) must be deleted before the cluster row")
}

// TestTeardownClusterForgetsAnAdoptedCluster pins that deleting an adopted
// cluster removes its Cluster API objects and then its records, and never
// tears down a node: no node pool or control-plane teardown runs.
func TestTeardownClusterForgetsAnAdoptedCluster(t *testing.T) {
	clusterID := uuid.New()
	rec := &callRecorder{}

	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{DeadlockDetectionTimeout: 5 * time.Second})

	a := activities.NewActivities(config.Config{}, nil, nil, nil, "", nil, "")

	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.Anything).Return(nil).Maybe()
	env.OnActivity(a.DeleteEtcdEncryptionKeySecret, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.DeleteCAPIClusterResources, mock.Anything, mock.Anything).
		Return(func(context.Context, activities.DeleteCAPIClusterResourcesInput) error {
			rec.record("DeleteCAPIClusterResources")
			return nil
		})
	env.OnActivity(a.DeleteAdoptedClusterRecords, mock.Anything, clusterID).
		Return(func(context.Context, uuid.UUID) error {
			rec.record("DeleteAdoptedClusterRecords")
			return nil
		})
	env.OnRequestCancelExternalWorkflow(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	env.ExecuteWorkflow(TeardownCluster, TeardownClusterInput{ClusterID: clusterID, Adopted: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	// Any other activity, such as a node pool or control-plane teardown, is not
	// mocked or registered here, so running it would fail the workflow.
	assert.Equal(t, []string{"DeleteCAPIClusterResources", "DeleteAdoptedClusterRecords"}, rec.calls)
}

// teardownClusterEnv returns a workflow environment in which every step of a full cluster teardown succeeds and
// records its name in rec.
func teardownClusterEnv(t *testing.T, rec *callRecorder) (*testsuite.TestWorkflowEnvironment, *activities.Activities) {
	t.Helper()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{DeadlockDetectionTimeout: 5 * time.Second})
	a := activities.NewActivities(config.Config{}, nil, nil, nil, "", nil, "")

	env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.Anything).Return(nil).Maybe()
	env.OnActivity(a.TriggerClusterTeardownNodePools, mock.Anything, mock.Anything).
		Return(activities.TriggerClusterTeardownNodePoolsResult{}, nil)
	env.OnActivity(a.WaitForClusterNodePoolsDeleted, mock.Anything, mock.Anything).
		Return(activities.WaitForClusterNodePoolsDeletedResult{}, nil)
	env.OnActivity(a.TriggerClusterTeardownControlPlaneNodes, mock.Anything, mock.Anything).
		Return(activities.TriggerClusterTeardownControlPlaneNodesResult{}, nil)
	env.OnActivity(a.WaitForClusterControlPlaneNodesDeleted, mock.Anything, mock.Anything).
		Return(func(context.Context, activities.WaitForClusterControlPlaneNodesDeletedInput) (activities.WaitForClusterControlPlaneNodesDeletedResult, error) {
			rec.record("WaitForClusterControlPlaneNodesDeleted")
			return activities.WaitForClusterControlPlaneNodesDeletedResult{}, nil
		})
	env.OnActivity(a.DeleteEtcdEncryptionKeySecret, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.DeleteCAPIClusterResources, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.DeleteCluster, mock.Anything, mock.Anything).
		Return(func(context.Context, uuid.UUID) error {
			rec.record("DeleteCluster")
			return nil
		})
	env.OnRequestCancelExternalWorkflow(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	return env, a
}

// TestTeardownClusterDeletesVaultAccessAfterControlPlane pins that the cluster's Vault role and policy are deleted
// once no control-plane agent is left to use them, and before the cluster row that names them goes.
func TestTeardownClusterDeletesVaultAccessAfterControlPlane(t *testing.T) {
	clusterID := uuid.New()
	rec := &callRecorder{}
	env, a := teardownClusterEnv(t, rec)
	env.OnActivity(a.DeleteClusterVaultAccess, mock.Anything, activities.DeleteClusterVaultAccessInput{
		ClusterID:                       clusterID,
		ClusterDeletingConditionMessage: "Deleting the cluster's Vault role and policy",
	}).Return(func(context.Context, activities.DeleteClusterVaultAccessInput) error {
		rec.record("DeleteClusterVaultAccess")
		return nil
	}).Once()

	env.ExecuteWorkflow(TeardownCluster, TeardownClusterInput{ClusterID: clusterID, ExternalPKI: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{"WaitForClusterControlPlaneNodesDeleted", "DeleteClusterVaultAccess", "DeleteCluster"}, rec.calls)
}

// TestTeardownClusterGoesOnWhenVaultCannotDelete pins that a Vault the controller cannot use never keeps a cluster
// from being deleted: a refusal goes on at once, an outage once clusterVaultCleanupTimeout has passed.
func TestTeardownClusterGoesOnWhenVaultCannotDelete(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "Vault refuses", err: temporal.NewNonRetryableApplicationError("permission denied", "ClusterVaultAccess", nil)},
		{name: "Vault stays unreachable", err: errors.New("calling vault: connection refused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &callRecorder{}
			env, a := teardownClusterEnv(t, rec)
			env.OnActivity(a.DeleteClusterVaultAccess, mock.Anything, mock.Anything).Return(tt.err)

			env.ExecuteWorkflow(TeardownCluster, TeardownClusterInput{ClusterID: uuid.New(), ExternalPKI: true})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			assert.Equal(t, []string{"WaitForClusterControlPlaneNodesDeleted", "DeleteCluster"}, rec.calls)
		})
	}
}

// TestTeardownClusterWithoutExternalPKISkipsVault pins that a cluster without external PKI never reaches Vault, which
// is also how a teardown started before ExternalPKI existed replays: the field reads as false.
func TestTeardownClusterWithoutExternalPKISkipsVault(t *testing.T) {
	rec := &callRecorder{}
	env, _ := teardownClusterEnv(t, rec)

	env.ExecuteWorkflow(TeardownCluster, TeardownClusterInput{ClusterID: uuid.New()})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	// DeleteClusterVaultAccess is not mocked, so running it would fail the workflow.
	assert.Equal(t, []string{"WaitForClusterControlPlaneNodesDeleted", "DeleteCluster"}, rec.calls)
}
