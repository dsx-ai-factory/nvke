// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

func TestProvisionClusterSelectsBootstrapMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		optedIn  bool
		version  workflow.Version
		isolated bool
	}{
		{name: "default cluster uses kubeadm"},
		{name: "earlier workflow version keeps kubeadm", optedIn: true, version: workflow.DefaultVersion},
		{name: "opted-in cluster initializes isolated seed", optedIn: true, version: 1, isolated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID, seedID := uuid.New(), uuid.New()
			a := &activities.Activities{}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			if tc.optedIn {
				env.OnGetVersion(isolatedControlPlaneBootstrapChangeID, workflow.DefaultVersion, 1).Return(tc.version).Once()
			}
			env.OnActivity(a.ApplyCAPIClusterResources, mock.Anything, activities.ApplyCAPIClusterResourcesInput{ClusterID: clusterID}).
				Return(nil).Once()
			env.OnActivity(a.WaitForControlPlaneNodeReadyToJoin, mock.Anything, mock.Anything).
				Return(activities.WaitForControlPlaneNodeReadyToJoinResult{NodeID: seedID}, nil).Once()
			vip := env.OnActivity(a.ConfigureKubeVip, mock.Anything, mock.MatchedBy(func(in activities.ConfigureKubeVipInput) bool {
				return in.ClusterID == clusterID && in.NodeID == seedID && !in.ConfigureSuperAdmin
			})).Return(activities.ConfigureKubeVipResult{}, nil).Once()
			if tc.isolated {
				env.OnActivity(a.VerifyIsolatedControlPlaneOptIn, mock.Anything, clusterID).Return(nil).Once()
				init := env.OnActivity(a.InitControlPlane, mock.Anything, activities.ControlPlaneBootstrapInput{
					ClusterID: clusterID, NodeID: seedID, OperationID: "isolated-control-plane-init-" + seedID.String(),
				}).Return(activities.ControlPlaneBootstrapResult{EtcdMemberID: "a1"}, nil).Once().NotBefore(vip)
				cni := env.OnActivity(a.InstallCNI, mock.Anything, mock.MatchedBy(func(in activities.InstallCNIInput) bool {
					return in.ClusterID == clusterID && in.InitialNodeID == seedID && in.SkipIfDisabled
				})).Return(nil).Once().NotBefore(init)
				env.OnActivity(a.RecordIsolatedControlPlaneMember, mock.Anything, activities.IsolatedControlPlaneMember{
					ClusterID: clusterID, NodeID: seedID, EtcdMemberID: "a1",
				}).Return(nil).Once().NotBefore(cni)
			} else {
				env.OnActivity(a.CNIInstallMode, mock.Anything, clusterID).Return(false, nil).Once()
				init := env.OnActivity(a.KubeadmInit, mock.Anything, mock.MatchedBy(func(in activities.KubeadmInitInput) bool {
					return in.ClusterID == clusterID && in.InitialNodeID == seedID
				})).Return(nil).Once().NotBefore(vip)
				env.OnActivity(a.UpdateNodeConditions, mock.Anything, mock.MatchedBy(func(in activities.NodeConditionsUpdate) bool {
					return in.NodeID == seedID && in.Conditions.Joined != nil && in.Conditions.Joined.Status == db.ConditionStatusTrue
				})).Return(nil).Once().NotBefore(init)
			}
			env.OnActivity(a.InstallKubeLocalDNS, mock.Anything, mock.Anything).Return(nil).Once()
			env.OnActivity(a.LabelSystemNamespacesForPSA, mock.Anything, mock.Anything).Return(nil).Once()
			env.OnActivity(a.UpdateClusterConditions, mock.Anything, mock.MatchedBy(func(in activities.ClusterConditionsUpdate) bool {
				return in.ClusterID == clusterID && in.Conditions.Provisioned != nil && in.Conditions.Provisioned.Status == db.ConditionStatusTrue
			})).Return(nil).Once()

			env.ExecuteWorkflow(ProvisionCluster, ProvisionClusterInput{ClusterID: clusterID, IsolatedControlPlaneBootstrap: tc.optedIn})

			require.NoError(t, env.GetWorkflowError())
			env.AssertExpectations(t)
		})
	}
}

func TestJoinNodeIsolatedControlPlane(t *testing.T) {
	for _, tc := range []struct {
		name     string
		joined   bool
		recovery bool
	}{
		{name: "delivers material before joining and recording the voter"},
		{name: "already joined host leaves membership alone", joined: true},
		{name: "conflicting membership stops without cleanup", recovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID, nodeID := uuid.New(), uuid.New()
			a := &activities.Activities{}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.OnActivity(a.GetNodePoolForNode, mock.Anything, nodeID).Return(db.NodePool{ControlPlane: true}, nil).Once()
			env.OnActivity(a.GetClusterForNode, mock.Anything, nodeID).Return(db.Cluster{ID: clusterID, Name: "test"}, nil).Once()
			env.OnActivity(a.GetNodeProvisioningContext, mock.Anything, nodeID).Return(activities.NodeProvisioningContext{
				NodeID: nodeID, ControlPlane: true,
			}, nil).Once()
			node := db.Node{ID: nodeID, ClusterID: clusterID, ControlPlane: true}
			node.Conditions.Joined = db.NewCondition(tc.joined, "test")
			env.OnActivity(a.GetNode, mock.Anything, nodeID).Return(node, nil).Once()
			env.OnGetVersion(isolatedControlPlaneBootstrapChangeID, workflow.DefaultVersion, 1).Return(workflow.Version(1)).Once()
			env.OnActivity(a.VerifyIsolatedControlPlaneOptIn, mock.Anything, clusterID).Return(nil).Once()

			if !tc.joined {
				relay := env.OnActivity(a.DeliverSharedMaterial, mock.Anything, activities.SharedMaterialInput{NodeID: nodeID}).Return(nil).Once()
				var runErr error
				result := activities.ControlPlaneBootstrapResult{EtcdMemberID: "a2"}
				if tc.recovery {
					runErr = temporal.NewNonRetryableApplicationError("recovery required", "ControlPlaneEtcdRecoveryRequired", nil, result)
					env.OnActivity(a.UpdateNodeConditions, mock.Anything, mock.Anything).Return(nil).Once()
				}
				join := env.OnActivity(a.JoinControlPlane, mock.Anything, activities.ControlPlaneBootstrapInput{
					ClusterID: clusterID, NodeID: nodeID, OperationID: "isolated-control-plane-join-" + nodeID.String(),
				}).Return(result, runErr).Once().NotBefore(relay)
				if !tc.recovery {
					vip := env.OnActivity(a.ConfigureKubeVip, mock.Anything, mock.MatchedBy(func(in activities.ConfigureKubeVipInput) bool {
						return in.ClusterID == clusterID && in.NodeID == nodeID && !in.ConfigureSuperAdmin
					})).Return(activities.ConfigureKubeVipResult{}, nil).Once().NotBefore(join)
					env.OnActivity(a.RecordIsolatedControlPlaneMember, mock.Anything, activities.IsolatedControlPlaneMember{
						ClusterID: clusterID, NodeID: nodeID, EtcdMemberID: "a2",
					}).Return(nil).Once().NotBefore(vip)
				}
			}

			env.ExecuteWorkflow(JoinNode, JoinNodeInput{NodeID: nodeID, ClusterID: clusterID, IsolatedControlPlaneBootstrap: true})

			if tc.recovery {
				var appErr *temporal.ApplicationError
				require.ErrorAs(t, env.GetWorkflowError(), &appErr)
				require.True(t, appErr.NonRetryable())
				require.Equal(t, "ControlPlaneEtcdRecoveryRequired", appErr.Type())
				var details activities.ControlPlaneBootstrapResult
				require.NoError(t, appErr.Details(&details))
				require.Equal(t, "a2", details.EtcdMemberID)
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			env.AssertExpectations(t)
		})
	}
}
