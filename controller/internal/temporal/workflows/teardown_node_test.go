// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const (
	beforeRemoveNodeRunbook = "evict-cnpg-node"
	afterRemoveNodeRunbook  = "delete-longhorn-node"
	runbookEtcdMemberRemove = "etcd-member-remove"
)

func TestTeardownNodeHooksSkippedWhenClusterNeverProvisioned(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: false,
		cpNodeJoined:       false,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	// ExecuteClusterRunbook is NOT mocked — if the workflow calls it,
	// the test will panic with an unexpected activity call.

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

func TestTeardownNodeHooksRunWhenClusterProvisioned(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	// Expect beforeRemoveNode hook
	env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
		return input.RunbookName == beforeRemoveNodeRunbook
	})).Return(activities.ExecuteClusterRunbookResult{}, nil).Once()

	// Expect afterRemoveNode hook
	env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
		return input.RunbookName == afterRemoveNodeRunbook
	})).Return(activities.ExecuteClusterRunbookResult{}, nil).Once()

	var teardownSteps []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, args converter.EncodedValues) {
		if activityInfo.ActivityType.Name != "ExecuteClusterRunbook" {
			teardownSteps = append(teardownSteps, activityInfo.ActivityType.Name)
			return
		}

		var input activities.ExecuteClusterRunbookInput
		require.NoError(t, args.Get(&input))
		teardownSteps = append(teardownSteps, input.RunbookName)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)

	beforeHookIndex := slices.Index(teardownSteps, beforeRemoveNodeRunbook)
	gracefulShutdownIndex := slices.Index(teardownSteps, "StartControlPlaneGracefulShutdown")
	etcdRemoveIndex := slices.Index(teardownSteps, "RemoveEtcdMember")
	requestDeletionIndex := slices.Index(teardownSteps, "DeleteCAPIMachineForNode")
	preTerminateIndex := slices.Index(teardownSteps, "WaitForCAPIMachinePreTerminate")
	releaseIndex := slices.Index(teardownSteps, "ReleaseCAPIMachinePreTerminateHook")
	infraDeletionIndex := slices.Index(teardownSteps, "WaitForCAPIMachineDeletion")
	kubeNodeDeletionIndex := slices.Index(teardownSteps, "DeleteKubeNode")
	afterHookIndex := slices.Index(teardownSteps, afterRemoveNodeRunbook)
	require.NotEqual(t, -1, beforeHookIndex)
	require.NotEqual(t, -1, gracefulShutdownIndex)
	require.NotEqual(t, -1, etcdRemoveIndex)
	require.NotEqual(t, -1, requestDeletionIndex)
	require.NotEqual(t, -1, preTerminateIndex)
	require.NotEqual(t, -1, releaseIndex)
	require.NotEqual(t, -1, infraDeletionIndex)
	require.NotEqual(t, -1, kubeNodeDeletionIndex)
	require.NotEqual(t, -1, afterHookIndex)
	require.Less(t, requestDeletionIndex, preTerminateIndex)
	require.Less(t, preTerminateIndex, beforeHookIndex)
	require.Less(t, gracefulShutdownIndex, etcdRemoveIndex,
		"etcd member removal must run after graceful shutdown")
	require.Less(t, etcdRemoveIndex, releaseIndex,
		"etcd member removal must complete before NVKE releases its hook")
	require.Less(t, releaseIndex, infraDeletionIndex)
	require.Less(t, infraDeletionIndex, kubeNodeDeletionIndex,
		"infrastructure deletion must complete before Kubernetes node deletion")
	require.Less(t, kubeNodeDeletionIndex, afterHookIndex,
		"Longhorn cleanup must run after Kubernetes node deletion")
}

func TestTeardownNodeHooksRunWhenNotProvisionedButCPJoined(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: false,
		cpNodeJoined:       true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	// Expect beforeRemoveNode hook
	env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
		return input.RunbookName == beforeRemoveNodeRunbook
	})).Return(activities.ExecuteClusterRunbookResult{}, nil).Once()

	// Expect afterRemoveNode hook
	env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
		return input.RunbookName == afterRemoveNodeRunbook
	})).Return(activities.ExecuteClusterRunbookResult{}, nil).Once()

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

func TestTeardownNodeHooksSkippedWhenConfigProfileOmitted(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	// ExecuteClusterRunbook is NOT mocked — if the workflow calls it,
	// the test will panic with an unexpected activity call.
	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// Teardown hooks execute as cluster runbooks, so they must never be dispatched
// to the node being removed — on a force-delete that node is exactly the
// unreachable one.
func TestTeardownNodeHooksExcludeTargetNodeAsExecutor(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	var hookInputs []activities.ExecuteClusterRunbookInput
	env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
		return input.RunbookName == beforeRemoveNodeRunbook || input.RunbookName == afterRemoveNodeRunbook
	})).Return(func(_ context.Context, input activities.ExecuteClusterRunbookInput) (activities.ExecuteClusterRunbookResult, error) {
		hookInputs = append(hookInputs, input)
		return activities.ExecuteClusterRunbookResult{}, nil
	}, nil).Twice()

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Len(t, hookInputs, 2)
	for _, input := range hookInputs {
		require.NotNil(t, input.ExcludeNodeID, "hook %s must exclude the target node", input.RunbookName)
		require.Equal(t, res.nodeID, *input.ExcludeNodeID)
		require.NotContains(t, input.RunbookEnv, "FORCE_UNREACHABLE",
			"hook %s must not advertise force mode on a normal teardown", input.RunbookName)
	}
}

// With no surviving joined CP there is no executor for the hooks —
// the only candidate would be the node under teardown. Same skip as the
// live-removal path when there is no surviving joined CP.
func TestTeardownNodeHooksSkippedWhenNoSurvivingJoinedCP(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned:        true,
		onlyJoinedCPUnderTeardown: true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock: true,
	})

	// ExecuteClusterRunbook is NOT mocked — if the workflow calls it,
	// the test fails with an unexpected activity call.
	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// A failing teardown hook must stall a normal teardown (the hooks protect
// data) but must not stall a force-delete, where the hook's waits can never
// be satisfied because the node is gone.
func TestTeardownNodeHookFailureToleratedOnlyWhenForceUnreachable(t *testing.T) {
	tests := []struct {
		name             string
		forceUnreachable bool
		wantErr          bool
	}{
		{name: "hook failure fails teardown", forceUnreachable: false, wantErr: true},
		{name: "hook failure tolerated when force unreachable", forceUnreachable: true, wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database, res := setupTestDB(t, seedOpts{
				clusterProvisioned: true,
				cpNodeJoined:       true,
			})

			env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

			var hookEnvs []map[string]string
			env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
				return input.RunbookName == beforeRemoveNodeRunbook || input.RunbookName == afterRemoveNodeRunbook
			})).Return(func(_ context.Context, input activities.ExecuteClusterRunbookInput) (activities.ExecuteClusterRunbookResult, error) {
				hookEnvs = append(hookEnvs, input.RunbookEnv)
				return activities.ExecuteClusterRunbookResult{}, errors.New("PVCs still exist: node is unreachable")
			}, nil).Maybe()

			if !tt.forceUnreachable {
				// The normal path retries the hook forever on purpose, so the
				// workflow never finishes on its own. Bound the test explicitly
				// rather than leaning on the harness' own execution timeout:
				// cancel after an hour of skipped time and assert the teardown
				// was still stuck in the hook.
				env.RegisterDelayedCallback(env.CancelWorkflow, time.Hour)
			}

			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
				NodeID:           res.nodeID,
				AllowCPNode:      true,
				ForceUnreachable: tt.forceUnreachable,
			})

			require.True(t, env.IsWorkflowCompleted())
			if tt.wantErr {
				require.Error(t, env.GetWorkflowError())
				// Retries are unbounded without force_unreachable: the hook was
				// still being attempted when the cancel landed, well past the
				// force-delete budget.
				require.Greater(t, len(hookEnvs), forceUnreachableHookMaxAttempts,
					"the normal path must keep retrying a failing hook instead of giving up")
				for _, hookEnv := range hookEnvs {
					require.NotContains(t, hookEnv, "FORCE_UNREACHABLE",
						"hooks must not be told the node is unreachable on a normal teardown")
				}

				return
			}

			require.NoError(t, env.GetWorkflowError())
			// Both hooks ran and gave up: the retry budget must be bounded, or
			// the tolerate branch is unreachable and the workflow spins forever.
			require.Len(t, hookEnvs, 2*forceUnreachableHookMaxAttempts,
				"each hook should be attempted exactly forceUnreachableHookMaxAttempts times")
			for _, hookEnv := range hookEnvs {
				require.Equal(t, "true", hookEnv["FORCE_UNREACHABLE"],
					"hooks must be told the node is unreachable so they can skip dead-node waits")
			}
		})
	}
}

func TestTeardownNodeDrainAndRunbookActivitiesHaveHeartbeatTimeout(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	var observedRunbookHeartbeatTimeout time.Duration
	var observedDrainHeartbeatTimeout time.Duration
	var drainInput activities.DrainKubeNodeInput
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, args converter.EncodedValues) {
		if activityInfo.ActivityType.Name == "RemoveEtcdMember" {
			observedRunbookHeartbeatTimeout = activityInfo.HeartbeatTimeout
		}
		if activityInfo.ActivityType.Name == "DrainKubeNode" {
			observedDrainHeartbeatTimeout = activityInfo.HeartbeatTimeout
			require.NoError(t, args.Get(&drainInput))
		}
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, defaultRunbookActivityHeartbeatTimeout(), observedRunbookHeartbeatTimeout)
	require.Equal(t, time.Minute, observedDrainHeartbeatTimeout)
	require.False(t, drainInput.ForceDrainOnFailure, "control-plane drains must not force-delete pods by default")
}

func TestTeardownNodeCPNodeGuardSkipsTeardown(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock: true,
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: false,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.NoError(t, err, "CP guard should skip teardown before deleting the node record")
}

func TestTeardownNodeSkipRemoveFromClusterResetsOnly(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock:    true,
		omitKubeadmResetMock:      true,
		omitDeleteCAPIMachineMock: true,
	})
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.MatchedBy(func(input activities.KubeadmResetInput) bool {
		return input.NodeID == res.nodeID &&
			len(input.SkipPhases) == 1 &&
			input.SkipPhases[0] == removeEtcdMember
	})).Return(activities.KubeadmResetResult{}, nil).Once()
	env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:                res.nodeID,
		AllowCPNode:           true,
		SkipRemoveFromCluster: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "node record should be deleted after infrastructure teardown")
}

func TestTeardownNodeResetsOnlyWhenClusterIsDeletingDespiteInput(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		clusterDeleting:    true,
		workerNodePool:     true,
		omitConfigProfile:  true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock:    true,
		omitKubeadmResetMock:      true,
		omitDeleteCAPIMachineMock: true,
	})
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.MatchedBy(func(input activities.KubeadmResetInput) bool {
		return input.NodeID == res.nodeID && len(input.SkipPhases) == 0
	})).Return(activities.KubeadmResetResult{}, nil).Once()
	env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Once()

	var activityNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
	})

	// SkipRemoveFromCluster left false on purpose: this is the input the outbox
	// failed to deliver.
	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID: res.nodeID,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	require.NotContains(t, activityNames, "DrainKubeNode",
		"must not drain into a cluster that is being deleted")
	require.NotContains(t, activityNames, "DeleteKubeNode")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "node record should be deleted after infrastructure teardown")
}

// Tearing down the last joined CP with SkipRemoveFromCluster=false
// (e.g. DELETE /api/nodePools racing cluster delete) must not attempt drain —
// ExecuteClusterRunbook excludes the target, leaving zero executor candidates.
func TestTeardownNodeSkipsLiveRemovalWhenNoSurvivingJoinedCP(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned:        true,
		onlyJoinedCPUnderTeardown: true,
		omitConfigProfile:         true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock:    true,
		omitKubeadmResetMock:      true,
		omitDeleteCAPIMachineMock: true,
	})
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.MatchedBy(func(input activities.KubeadmResetInput) bool {
		return input.NodeID == res.nodeID &&
			len(input.SkipPhases) == 1 &&
			input.SkipPhases[0] == removeEtcdMember
	})).Return(activities.KubeadmResetResult{}, nil).Once()
	env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Once()

	var activityNames []string
	var runbookNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, args converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
		if activityInfo.ActivityType.Name != "ExecuteClusterRunbook" {
			return
		}
		var input activities.ExecuteClusterRunbookInput
		if err := args.Get(&input); err != nil {
			return
		}
		runbookNames = append(runbookNames, input.RunbookName)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	require.Empty(t, runbookNames, "etcd removal must not run without a surviving joined CP")
	require.NotContains(t, activityNames, "DeleteKubeNode")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "node record should be deleted after infrastructure teardown")
}

// When the only joined CP peer is itself being torn down, it cannot be relied
// on to serve the tenant API or execute runbooks. A check that only reads
// Joined treats the doomed peer as a survivor, drains through it, and fails
// terminally once its instance is gone.
func TestTeardownNodeSkipsLiveRemovalWhenOnlySurvivingCPIsDeleting(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned:  true,
		cpNodeJoined:        true,
		survivingCPDeleting: true,
		workerNodePool:      true,
		omitConfigProfile:   true,
	})

	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		omitClusterRunbookMock:    true,
		omitKubeadmResetMock:      true,
		omitDeleteCAPIMachineMock: true,
	})
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.MatchedBy(func(input activities.KubeadmResetInput) bool {
		return input.NodeID == res.nodeID && len(input.SkipPhases) == 0
	})).Return(activities.KubeadmResetResult{}, nil).Once()
	env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Once()

	var activityNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID: res.nodeID,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	require.NotContains(t, activityNames, "DrainKubeNode",
		"must not drain through a control plane that is itself being torn down")
	require.NotContains(t, activityNames, "DeleteKubeNode")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "node record should be deleted after infrastructure teardown")
}

func TestTeardownNodeForceUnreachableContinuesAfterDrainFailure(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		workerNodePool:     true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		drainErr: errors.New("eviction blocked by PodDisruptionBudget"),
	})
	var deleteInput activities.DeleteCAPIMachineForNodeInput
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, args converter.EncodedValues) {
		if info.ActivityType.Name == "DeleteCAPIMachineForNode" {
			require.NoError(t, args.Get(&deleteInput))
		}
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:           res.nodeID,
		AllowCPNode:      true,
		ForceUnreachable: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.True(t, deleteInput.ForceUnreachable)
}

func TestTeardownNodeForceUnreachableContinuesAfterGracefulShutdownFailure(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		failGracefulShutdownStart: true,
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:           res.nodeID,
		AllowCPNode:      true,
		ForceUnreachable: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// A control-plane rebalance surge can be recorded and then fail to provision,
// so it never joins: there is no kube-apiserver or etcd on it to stop and no
// agent to receive the graceful-shutdown RPC. Teardown must skip graceful
// shutdown -- otherwise it dials an agent that never existed and loops, wedging
// every later control-plane reconcile -- while still removing any etcd
// membership and deleting the node.
func TestTeardownNodeSkipsGracefulShutdownWhenCPNeverJoined(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned:  true,
		cpNodeJoined:        true, // a surviving joined CP peer exists
		targetCPNeverJoined: true, // the surge under teardown never joined
		omitConfigProfile:   true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	var activityNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NotContains(t, activityNames, "StartControlPlaneGracefulShutdown",
		"graceful shutdown must be skipped for a control-plane node that never joined")
	require.Contains(t, activityNames, "RemoveEtcdMember",
		"etcd member removal still runs and is a no-op when the member is absent")
	require.Contains(t, activityNames, "DeleteCAPIMachineForNode")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "the surge node record must be deleted once teardown completes")
}

// The agent's kubeadm join outlives a canceled JoinNode workflow. If it hasn't
// reached etcd-join when the member is removed, it adds the member back for a
// machine that is about to be deleted, so teardown waits for it first. A wait
// that ends without the join finishing must not fail the teardown.
func TestTeardownNodeWaitsForInFlightJoinBeforeEtcdRemoval(t *testing.T) {
	tests := []struct {
		name    string
		waitErr error
	}{
		{name: "wait completes"},
		// Best effort: a failed wait leaves teardown as it was before the wait existed.
		{name: "wait fails", waitErr: temporal.NewNonRetryableApplicationError("database unavailable", "test", nil)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database, res := setupTestDB(t, seedOpts{
				clusterProvisioned:  true,
				cpNodeJoined:        true,
				targetCPNeverJoined: true,
				targetReadyToJoin:   true,
				omitConfigProfile:   true,
			})
			env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{joinIdleErr: tt.waitErr})

			var activityNames []string
			var waitInput activities.WaitForKubeadmJoinIdleInput
			env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, args converter.EncodedValues) {
				activityNames = append(activityNames, activityInfo.ActivityType.Name)
				if activityInfo.ActivityType.Name == "WaitForKubeadmJoinIdle" {
					require.NoError(t, args.Get(&waitInput))
				}
			})

			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{NodeID: res.nodeID, AllowCPNode: true})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			waitAt := slices.Index(activityNames, "WaitForKubeadmJoinIdle")
			removeAt := slices.Index(activityNames, "RemoveEtcdMember")
			require.NotEqual(t, -1, waitAt, "teardown must wait for an in-flight join")
			require.Greater(t, removeAt, waitAt, "the etcd member is removed only after the wait")
			require.Contains(t, activityNames, "KubeadmReset")
			require.Contains(t, activityNames, "DeleteCAPIMachineForNode")
			require.Equal(t, res.nodeID, waitInput.NodeID)
			require.Equal(t, kubeadmJoinIdleTimeout, waitInput.Timeout)
		})
	}
}

func TestTeardownNodeSkipsJoinWait(t *testing.T) {
	neverJoined := seedOpts{clusterProvisioned: true, cpNodeJoined: true, targetCPNeverJoined: true, omitConfigProfile: true}
	readyToJoin := neverJoined
	readyToJoin.targetReadyToJoin = true

	tests := []struct {
		name       string
		seed       seedOpts
		oldHistory bool
	}{
		{name: "joined node", seed: seedOpts{clusterProvisioned: true, cpNodeJoined: true, omitConfigProfile: true}},
		{name: "node that never reached ReadyToJoin", seed: neverJoined},
		{name: "teardown recorded before the wait existed", seed: readyToJoin, oldHistory: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database, res := setupTestDB(t, tt.seed)
			env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})
			if tt.oldHistory {
				env.OnGetVersion(kubeadmJoinIdleChangeID, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}

			var activityNames []string
			env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
				activityNames = append(activityNames, activityInfo.ActivityType.Name)
			})

			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{NodeID: res.nodeID, AllowCPNode: true})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.NotContains(t, activityNames, "WaitForKubeadmJoinIdle")
			require.Contains(t, activityNames, "RemoveEtcdMember")
		})
	}
}

func TestTeardownNodeWorkerPoolSkipsEtcdRemoval(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		workerNodePool:     true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{})

	var activityNames []string
	var runbookNames []string
	var drainInput activities.DrainKubeNodeInput
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, args converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
		if activityInfo.ActivityType.Name == "DrainKubeNode" {
			require.NoError(t, args.Get(&drainInput))
		}
		if activityInfo.ActivityType.Name != "ExecuteClusterRunbook" {
			return
		}

		var input activities.ExecuteClusterRunbookInput
		if err := args.Get(&input); err != nil {
			return
		}
		runbookNames = append(runbookNames, input.RunbookName)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NotContains(t, runbookNames, "drain-kube-node")
	require.NotContains(t, runbookNames, "delete-kube-node")
	require.NotContains(t, runbookNames, runbookEtcdMemberRemove)
	require.Contains(t, activityNames, "DrainKubeNode")
	require.Contains(t, activityNames, "DeleteKubeNode")
	require.True(t, drainInput.ForceDrainOnFailure, "worker drains must preserve force-delete fallback")
}

func TestTeardownNodeDeletesInfrastructureBeforeKubeNode(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		kubeadmResetErr: temporal.NewNonRetryableApplicationError(
			"node-agent unavailable",
			"NodeAgentUnavailable",
			nil,
		),
		deleteKubeNodeErr: errors.New("tenant API unavailable"),
	})

	var activityNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "tenant API unavailable")

	releaseIndex := slices.Index(activityNames, "ReleaseCAPIMachinePreTerminateHook")
	infraDeletionIndex := slices.Index(activityNames, "WaitForCAPIMachineDeletion")
	kubeadmResetIndex := slices.Index(activityNames, "KubeadmReset")
	kubeNodeDeletionIndex := slices.Index(activityNames, "DeleteKubeNode")
	require.NotEqual(t, -1, infraDeletionIndex, "infrastructure deletion activity should run")
	require.NotEqual(t, -1, releaseIndex, "NVKE must release its hook")
	require.NotEqual(t, -1, kubeadmResetIndex, "kubeadm reset activity should run")
	require.NotEqual(t, -1, kubeNodeDeletionIndex, "Kubernetes node deletion activity should run")
	require.Less(t, kubeadmResetIndex, releaseIndex,
		"best-effort kubeadm reset must run before NVKE releases its hook")
	require.Less(t, releaseIndex, infraDeletionIndex)
	require.Less(t, infraDeletionIndex, kubeNodeDeletionIndex,
		"infrastructure deletion must complete before Kubernetes node deletion starts")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.NoError(t, err, "failed Kubernetes cleanup should retain the node row for retry and diagnosis")
}

func TestTeardownNodeDoesNotDeleteKubeNodeWhenInfrastructureDeletionFails(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{
		clusterProvisioned: true,
		cpNodeJoined:       true,
		omitConfigProfile:  true,
	})

	env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
		waitForMachineDeletionErr: temporal.NewNonRetryableApplicationError(
			"provider deletion failed",
			"ProviderDeletionFailed",
			nil,
		),
	})

	var activityNames []string
	env.SetOnActivityStartedListener(func(activityInfo *activity.Info, _ context.Context, _ converter.EncodedValues) {
		activityNames = append(activityNames, activityInfo.ActivityType.Name)
	})

	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
		NodeID:      res.nodeID,
		AllowCPNode: true,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "provider deletion failed")
	require.Contains(t, activityNames, "DeleteCAPIMachineForNode")
	require.Contains(t, activityNames, "WaitForCAPIMachineDeletion")
	require.NotContains(t, activityNames, "DeleteKubeNode",
		"Kubernetes node deletion must wait for infrastructure deletion to complete")

	_, err := database.GetNode(context.Background(), res.nodeID)
	require.NoError(t, err, "failed infrastructure deletion should retain the node row for retry and diagnosis")
}

func TestUnit_TeardownNodeCompletesWithoutCAPIMachine(t *testing.T) {
	for name, restarted := range map[string]bool{
		"Machine never created":                false,
		"restart after tenant cleanup failure": true,
	} {
		t.Run(name, func(t *testing.T) {
			database, res := setupTestDB(t, seedOpts{
				clusterProvisioned:  true,
				cpNodeJoined:        true,
				workerNodePool:      !restarted,
				targetCPNeverJoined: !restarted,
				omitConfigProfile:   true,
			})
			if restarted {
				firstRun, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{
					deleteKubeNodeErr: temporal.NewNonRetryableApplicationError("tenant API unavailable", "TestError", nil),
				})
				firstRun.ExecuteWorkflow(TeardownNode, TeardownNodeInput{NodeID: res.nodeID, AllowCPNode: true})
				require.ErrorContains(t, firstRun.GetWorkflowError(), "tenant API unavailable")
				_, err := database.GetNode(t.Context(), res.nodeID)
				require.NoError(t, err, "retain the node row after the first run fails")
			}

			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, clusterv1.AddToScheme(scheme))
			machineClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			env, _ := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{machineClient: machineClient})
			var cleanupStarted bool
			env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
				if info.ActivityType.Name == "DeleteKubeNode" {
					cleanupStarted = true
				}
			})

			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
				NodeID: res.nodeID, AllowCPNode: true, ForceUnreachable: restarted,
			})
			require.NoError(t, env.GetWorkflowError())
			require.True(t, cleanupStarted, "teardown must reach tenant Node cleanup")
			_, err := database.GetNode(t.Context(), res.nodeID)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

// --- helpers ---

var testHooksConfig = fmt.Sprintf(`
hooks:
  beforeRemoveNode:
    - runbook:
        name: %s
  afterRemoveNode:
    - runbook:
        name: %s
`, beforeRemoveNodeRunbook, afterRemoveNodeRunbook)

type seedOpts struct {
	clusterProvisioned        bool
	cpNodeJoined              bool
	onlyJoinedCPUnderTeardown bool // primary node is the sole joined CP; no surviving peer
	targetCPNeverJoined       bool // the CP node under teardown never joined (e.g. a failed rebalance surge)
	targetReadyToJoin         bool // the never-joined CP node reached ReadyToJoin, so a join may have started
	survivingCPDeleting       bool // the peer CP is joined but is itself being torn down
	clusterDeleting           bool // cluster is being torn down, whatever the workflow input says
	workerNodePool            bool
	configProfileName         string
	omitConfigProfile         bool
	forgeMachineID            string
}

type seedResult struct {
	nodeID      uuid.UUID
	profilesDir string
}

func setupTestDB(t *testing.T, opts seedOpts) (db.DB, seedResult) {
	t.Helper()
	ctx := context.Background()

	bunDB := testutil.SetupDB(ctx, t,
		(*db.Cluster)(nil),
		(*db.ControlPlaneConfiguration)(nil),
		(*db.NodePool)(nil),
		(*db.NodeSet)(nil),
		(*db.Node)(nil),
	)
	database := db.NewDB(bunDB)

	siteID := uuid.New()
	clusterID := uuid.New()
	nodePoolID := uuid.New()
	nodeSetID := uuid.New()

	configProfileName := opts.configProfileName
	if configProfileName == "" && !opts.omitConfigProfile {
		configProfileName = "test-profile"
	}
	profilesDir := t.TempDir()
	if configProfileName != "" {
		writeConfigProfile(t, profilesDir, configProfileName, testHooksConfig)
	}

	clusterConditions := db.ClusterConditions{}
	if opts.clusterProvisioned {
		clusterConditions.Provisioned = db.NewCondition(true, "Provisioned cluster")
	}
	if opts.clusterDeleting {
		clusterConditions.Deleting = db.NewCondition(true, "Cluster deletion in progress")
	}
	cluster := db.Cluster{
		ID:                clusterID,
		Name:              "test-cluster",
		KubernetesVersion: "1.30.0",
		Conditions:        clusterConditions,
	}
	cluster.SetNicoProvider(db.NicoClusterProvider{
		OrgID:  "test-org",
		SiteID: siteID,
		VpcID:  uuid.New(),
	})
	_, err := database.CreateCluster(ctx, &cluster)
	require.NoError(t, err)

	// The pools and node sets below all carry the same Forge config; it lives in
	// the nested nico payload, which is where the provisioning context reads the
	// config profile that decides whether hooks run.
	nicoProfiles := db.NicoNodePoolProvider{
		Release:        "test",
		ConfigProfile:  configProfileName,
		SubnetIDs:      []uuid.UUID{},
		VpcPrefixIDs:   []uuid.UUID{},
		SSHKeyGroupIDs: []uuid.UUID{},
	}

	testNodePoolID := nodePoolID
	testNodeSetID := nodeSetID
	if opts.workerNodePool {
		cpNodePoolID := nodePoolID
		cpNodeSetID := nodeSetID

		testNodePoolID = uuid.New()
		testNodeSetID = uuid.New()
		workerPool := db.NodePool{
			ID:             testNodePoolID,
			ClusterID:      clusterID,
			Name:           "worker-pool",
			NodeNamePrefix: "worker",
			ControlPlane:   false,
			NodeLabels:     map[string]string{},
		}
		workerPool.SetNico(nicoProfiles)
		_, err = database.CreateNodePool(ctx, &workerPool)
		require.NoError(t, err)

		workerNodeSet := db.NodeSet{
			ID:         testNodeSetID,
			NodePoolID: testNodePoolID,
		}
		workerNodeSet.SetNico(nicoProfiles)
		_, err = database.CreateNodeSet(ctx, &workerNodeSet)
		require.NoError(t, err)

		nodePoolID = cpNodePoolID
		nodeSetID = cpNodeSetID
	}

	cpPool := db.NodePool{
		ID:             nodePoolID,
		ClusterID:      clusterID,
		Name:           "cp-pool",
		NodeNamePrefix: "cp",
		ControlPlane:   true,
		NodeLabels:     map[string]string{},
	}
	cpPool.SetNico(nicoProfiles)
	_, err = database.CreateNodePool(ctx, &cpPool)
	require.NoError(t, err)

	cpNodeSet := db.NodeSet{
		ID:         nodeSetID,
		NodePoolID: nodePoolID,
	}
	cpNodeSet.SetNico(nicoProfiles)
	_, err = database.CreateNodeSet(ctx, &cpNodeSet)
	require.NoError(t, err)

	nodeID := uuid.New()
	nodeConditions := db.NodeConditions{}
	// A control-plane node under normal teardown has joined; model that so the
	// graceful-shutdown step runs against it. onlyJoinedCPUnderTeardown is the
	// sole-joined-CP case (still joined), while targetCPNeverJoined models a
	// rebalance surge that was recorded but never joined, so graceful shutdown
	// must be skipped.
	if (opts.onlyJoinedCPUnderTeardown || opts.cpNodeJoined) && !opts.targetCPNeverJoined {
		nodeConditions.Joined = db.NewCondition(true, "Joined")
	}
	if opts.targetReadyToJoin {
		nodeConditions.ReadyToJoin = db.NewCondition(true, "ReadyToJoin")
	}
	node := db.Node{
		ID:                     nodeID,
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
		ClusterID:              clusterID,
		NodePoolID:             testNodePoolID,
		NodeSetID:              testNodeSetID,
		Name:                   "test-node",
		IP:                     "10.0.0.1",
		Conditions:             nodeConditions,
	}
	node.SetNico(db.NicoNodeProvider{ForgeMachineID: opts.forgeMachineID})
	_, err = database.CreateNode(ctx, &node)
	require.NoError(t, err)

	// A separate surviving joined CP keeps the tenant API reachable and serves
	// as the runbook executor when the node under teardown is removed.
	if opts.cpNodeJoined && !opts.onlyJoinedCPUnderTeardown {
		peerConditions := db.NodeConditions{
			Joined: db.NewCondition(true, "Joined"),
		}
		if opts.survivingCPDeleting {
			peerConditions.Deleting = db.NewCondition(true, "Node deletion in progress")
		}
		_, err = database.CreateNode(ctx, &db.Node{
			ID:                     uuid.New(),
			SpireAttestationMethod: db.SpireAttestationMethodTPM,
			ClusterID:              clusterID,
			NodePoolID:             nodePoolID,
			NodeSetID:              nodeSetID,
			Name:                   "cp-node",
			IP:                     "10.0.0.2",
			Conditions:             peerConditions,
		})
		require.NoError(t, err)
	}

	return database, seedResult{nodeID: nodeID, profilesDir: profilesDir}
}

type workflowEnvOpts struct {
	machineClient             k8sclient.Client
	failGracefulShutdownStart bool
	deleteKubeNodeErr         error
	kubeadmResetErr           error
	waitForMachineDeletionErr error
	omitClusterRunbookMock    bool
	omitKubeadmResetMock      bool
	omitDeleteCAPIMachineMock bool
	omitDrainMock             bool
	drainErr                  error
	joinIdleErr               error
}

func setupWorkflowEnv(t *testing.T, database db.DB, profilesDir string, opts workflowEnvOpts) (*testsuite.TestWorkflowEnvironment, *activities.Activities) {
	t.Helper()

	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	env.SetWorkerOptions(worker.Options{
		DeadlockDetectionTimeout: 5 * time.Second,
	})

	a := activities.NewActivities(config.Config{ProfilesDir: profilesDir}, database, opts.machineClient, nil, "", nil, "")

	// Register real DB activities
	env.RegisterActivity(a.GetNodePoolForNode)
	env.RegisterActivity(a.GetNode)
	env.RegisterActivity(a.GetClusterForNode)
	env.RegisterActivity(a.ListControlPlaneNodes)
	env.RegisterActivity(a.GetNodeConfigProfile)
	env.RegisterActivity(a.DeleteNode)

	// Mock external activities and workflow operations
	env.OnActivity(a.LabelNode, mock.Anything, mock.Anything).Return(activities.LabelNodeResult{}, nil).Maybe()
	if !opts.omitDrainMock {
		env.OnActivity(a.DrainKubeNode, mock.Anything, mock.Anything).Return(opts.drainErr).Maybe()
	}
	env.OnActivity(a.DeleteKubeNode, mock.Anything, mock.Anything).Return(opts.deleteKubeNodeErr).Maybe()
	env.OnActivity(a.RemoveEtcdMember, mock.Anything, mock.Anything).Return(nil).Maybe()
	if !opts.omitClusterRunbookMock {
		env.OnActivity(a.ExecuteClusterRunbook, mock.Anything, mock.MatchedBy(func(input activities.ExecuteClusterRunbookInput) bool {
			return input.RunbookName != beforeRemoveNodeRunbook && input.RunbookName != afterRemoveNodeRunbook
		})).Return(
			clusterRunbookResultFunc(),
			nil,
		).Maybe()
	}
	env.OnActivity(a.StartControlPlaneGracefulShutdown, mock.Anything, mock.Anything).Return(
		gracefulShutdownStartResultFunc(opts),
		nil,
	).Maybe()
	if !opts.omitKubeadmResetMock {
		env.OnActivity(a.KubeadmReset, mock.Anything, mock.Anything).
			Return(activities.KubeadmResetResult{}, opts.kubeadmResetErr).Maybe()
	}
	if opts.machineClient != nil {
		env.RegisterActivity(a.DeleteCAPIMachineForNode)
		env.RegisterActivity(a.WaitForCAPIMachinePreTerminate)
		env.RegisterActivity(a.ReleaseCAPIMachinePreTerminateHook)
		env.RegisterActivity(a.WaitForCAPIMachineDeletion)
	} else {
		if !opts.omitDeleteCAPIMachineMock {
			env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Maybe()
		}
		env.OnActivity(a.WaitForCAPIMachinePreTerminate, mock.Anything, mock.Anything).Return(nil).Maybe()
		env.OnActivity(a.ReleaseCAPIMachinePreTerminateHook, mock.Anything, mock.Anything).Return(nil).Maybe()
		env.OnActivity(a.WaitForCAPIMachineDeletion, mock.Anything, mock.Anything).Return(opts.waitForMachineDeletionErr).Maybe()
	}
	env.OnActivity(a.WaitForKubeadmJoinIdle, mock.Anything, mock.Anything).
		Return(activities.KubeadmJoinIdle, opts.joinIdleErr).Maybe()
	env.OnActivity(a.UpdateNodeConditions, mock.Anything, mock.Anything).Return(nil).Maybe()
	env.OnRequestCancelExternalWorkflow(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	return env, a
}

func clusterRunbookResultFunc() func(context.Context, activities.ExecuteClusterRunbookInput) (activities.ExecuteClusterRunbookResult, error) {
	return func(_ context.Context, _ activities.ExecuteClusterRunbookInput) (activities.ExecuteClusterRunbookResult, error) {
		return activities.ExecuteClusterRunbookResult{
			NodeID:   uuid.New(),
			NodeName: "executor-node",
			NodeIP:   "10.0.0.2",
		}, nil
	}
}

func gracefulShutdownStartResultFunc(opts workflowEnvOpts) func(context.Context, activities.StartControlPlaneGracefulShutdownInput) (activities.ControlPlaneGracefulShutdownOperation, error) {
	return func(_ context.Context, input activities.StartControlPlaneGracefulShutdownInput) (activities.ControlPlaneGracefulShutdownOperation, error) {
		if opts.failGracefulShutdownStart {
			return activities.ControlPlaneGracefulShutdownOperation{
				ID:    input.OperationID,
				Phase: activities.ControlPlaneGracefulShutdownPhaseFailed,
				Step:  "stop-kube-apiserver",
				Error: "apiserver stuck",
			}, nil
		}

		return activities.ControlPlaneGracefulShutdownOperation{
			ID:    input.OperationID,
			Phase: activities.ControlPlaneGracefulShutdownPhaseSucceeded,
		}, nil
	}
}

func writeConfigProfile(t *testing.T, profilesDir, name, content string) {
	t.Helper()
	dir := filepath.Join(profilesDir, "configProfiles")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(content), 0o644))
}

func TestClusterTeardownDeletesInfrastructureWhenAgentResetFails(t *testing.T) {
	database, res := setupTestDB(t, seedOpts{clusterProvisioned: true, cpNodeJoined: true, omitConfigProfile: true})
	env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{omitClusterRunbookMock: true, omitKubeadmResetMock: true, omitDeleteCAPIMachineMock: true})
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.Anything).Return(activities.KubeadmResetResult{}, errors.New("agent connection refused")).Times(3)
	env.OnActivity(a.DeleteCAPIMachineForNode, mock.Anything, mock.Anything).Return(nil).Once()
	env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{NodeID: res.nodeID, AllowCPNode: true, SkipRemoveFromCluster: true})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	_, err := database.GetNode(context.Background(), res.nodeID)
	require.ErrorIs(t, err, db.ErrNotFound, "agent failure must not prevent infrastructure and node deletion")
}

func TestNodeDeletionStopsOnCleanupFailureWithoutForceUnreachable(t *testing.T) {
	for _, test := range []struct {
		name              string
		opts              workflowEnvOpts
		wantError         string
		wantDrainAttempts int
	}{
		{
			name:              "agent cannot shut down gracefully",
			opts:              workflowEnvOpts{failGracefulShutdownStart: true},
			wantError:         "apiserver stuck",
			wantDrainAttempts: 1,
		},
		{
			name:              "drain fails with a non-retryable error",
			opts:              workflowEnvOpts{drainErr: temporal.NewNonRetryableApplicationError("node not found in database", "db.ErrNotFound", nil)},
			wantError:         "node not found in database",
			wantDrainAttempts: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, res := setupTestDB(t, seedOpts{clusterProvisioned: true, cpNodeJoined: true, omitConfigProfile: true})
			env, _ := setupWorkflowEnv(t, database, res.profilesDir, test.opts)
			var activityNames []string
			env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
				activityNames = append(activityNames, info.ActivityType.Name)
			})
			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{NodeID: res.nodeID, AllowCPNode: true, ForceUnreachable: false})
			require.True(t, env.IsWorkflowCompleted())
			require.ErrorContains(t, env.GetWorkflowError(), test.wantError)
			require.Contains(t, activityNames, "DeleteCAPIMachineForNode")
			require.NotContains(t, activityNames, "ReleaseCAPIMachinePreTerminateHook")
			drainAttempts := 0
			for _, name := range activityNames {
				if name == "DrainKubeNode" {
					drainAttempts++
				}
			}
			require.Equal(t, test.wantDrainAttempts, drainAttempts)
			_, err := database.GetNode(t.Context(), res.nodeID)
			require.NoError(t, err, "failed graceful cleanup must retain the node")
		})
	}
}

func TestDrainActivityOptions(t *testing.T) {
	for _, test := range []struct {
		name                string
		forceDrainOnFailure bool
		wantMaxAttempts     int32
	}{
		{name: "drain that cannot force-delete pods retries with no limit", wantMaxAttempts: 0},
		{name: "drain that can force-delete pods has a limit", forceDrainOnFailure: true, wantMaxAttempts: forceDrainMaxAttempts},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := drainActivityOptions(test.forceDrainOnFailure)
			require.Equal(t, test.wantMaxAttempts, options.RetryPolicy.MaximumAttempts)
			require.Zero(t, options.ScheduleToCloseTimeout)
			// The 100 s drain of each attempt must fit in StartToClose.
			require.Equal(t, 3*time.Minute, options.StartToCloseTimeout)
			require.Equal(t, time.Minute, options.HeartbeatTimeout)
			require.Equal(t, time.Minute, options.RetryPolicy.InitialInterval)
			require.Equal(t, 5*time.Minute, options.RetryPolicy.MaximumInterval)
		})
	}
}

func TestTeardownNodeDrainRetryBudget(t *testing.T) {
	// The value is more than forceDrainMaxAttempts and less than 10. The Temporal
	// test environment changes an unlimited retry policy to 10 attempts.
	const blockedDrains = 6

	for _, test := range []struct {
		name             string
		workerNodePool   bool
		forceUnreachable bool
		wantDrains       int
		wantForceDrain   bool
		wantError        string
	}{
		{
			name:       "control-plane drain retries until the PodDisruptionBudget allows the eviction",
			wantDrains: blockedDrains + 1,
		},
		{
			name:             "force-unreachable control-plane drain gives up and the teardown continues",
			forceUnreachable: true,
			wantDrains:       forceDrainMaxAttempts,
			wantForceDrain:   true,
		},
		{
			name:           "worker drain gives up and the teardown fails",
			workerNodePool: true,
			wantDrains:     forceDrainMaxAttempts,
			wantForceDrain: true,
			wantError:      "failed to drain node",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, res := setupTestDB(t, seedOpts{
				clusterProvisioned: true,
				cpNodeJoined:       true,
				workerNodePool:     test.workerNodePool,
				omitConfigProfile:  true,
			})
			env, a := setupWorkflowEnv(t, database, res.profilesDir, workflowEnvOpts{omitDrainMock: true})
			env.OnActivity(a.DrainKubeNode, mock.Anything, mock.Anything).
				Return(errors.New("eviction blocked by PodDisruptionBudget")).Times(blockedDrains)
			env.OnActivity(a.DrainKubeNode, mock.Anything, mock.Anything).Return(nil).Maybe()

			var drainInputs []activities.DrainKubeNodeInput
			env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, args converter.EncodedValues) {
				if info.ActivityType.Name != "DrainKubeNode" {
					return
				}
				var input activities.DrainKubeNodeInput
				require.NoError(t, args.Get(&input))
				drainInputs = append(drainInputs, input)
			})

			env.ExecuteWorkflow(TeardownNode, TeardownNodeInput{
				NodeID:           res.nodeID,
				AllowCPNode:      true,
				ForceUnreachable: test.forceUnreachable,
			})

			require.True(t, env.IsWorkflowCompleted())
			if test.wantError != "" {
				require.ErrorContains(t, env.GetWorkflowError(), test.wantError)
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			require.Len(t, drainInputs, test.wantDrains)
			for _, input := range drainInputs {
				require.Equal(t, test.wantForceDrain, input.ForceDrainOnFailure)
			}
		})
	}
}
