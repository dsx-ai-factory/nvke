// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func expectBootstrapDatabase(cluster db.Cluster, node db.Node, nodeSet db.NodeSet, pool db.NodePool, times int) *testutil.MockDB {
	database := &testutil.MockDB{}
	database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Times(times)
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil).Times(times)
	database.On("GetNodeSet", mock.Anything, node.NodeSetID).Return(nodeSet, nil).Times(times)
	database.On("GetNodePool", mock.Anything, nodeSet.NodePoolID).Return(pool, nil).Times(times)
	return database
}

func TestInitControlPlaneActivityRetriesTheSameOperation(t *testing.T) {
	cluster, seed, nodeSet, pool := snapshotInitRecords()
	cluster.OIDCProviders = []db.ClusterOIDCProvider{snapshotOperatorProvider()}
	cluster.EtcdEncrypted = true
	cluster.SharedMaterialMode = db.SharedMaterialModeSealed
	cluster.IsolatedControlPlaneBootstrap = true
	seed.IP = "2001:db8::10"
	pool.SystemReservedMemory = "2Gi"
	pool.KubeReservedMemory = "1Gi"
	database := expectBootstrapDatabase(cluster, seed, nodeSet, pool, 2)

	input := ControlPlaneBootstrapInput{ClusterID: cluster.ID, NodeID: seed.ID, OperationID: "seed-attempt"}
	var requests []*nvkeproto.InitControlPlaneRequest
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{
		BeginSharedMaterialReceiveHook: func(_ db.Node, _ *nvkeproto.BeginSharedMaterialReceiveRequest) (*nvkeproto.BeginSharedMaterialReceiveResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "cluster ID is required")
		},
		InitControlPlaneHook: func(
			_ context.Context, _ db.Node, req *nvkeproto.InitControlPlaneRequest,
		) (*nvkeproto.InitControlPlaneResponse, error) {
			requests = append(requests, req)
			if len(requests) == 1 {
				// The agent may have accepted the first request before the response was lost.
				return nil, status.Error(codes.Unavailable, "response lost")
			}
			return &nvkeproto.InitControlPlaneResponse{
				Operation: &nvkeproto.NodeAgentOperationStatus{
					OperationId: req.GetOperationId(), Phase: nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED,
				},
				EtcdMemberId: "abcd",
			}, nil
		},
	}}

	cfg := snapshotSharedConfig()
	cfg.PodNamespace = "controller"
	cfg.LocalDevForceDockerMachineBootstrap = true
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: cfg.PodNamespace, Name: constants.EtcdEncryptionKeySecretName(cluster.ID)},
		Data: map[string][]byte{
			constants.EtcdEncryptionKeyFieldActive:     []byte("example-key"),
			constants.EtcdEncryptionKeyFieldActiveName: []byte("test-key-name"),
		},
	}
	a := snapshotActivities(database, agent, cfg, secret, nvkeRBACConfigMap("spiffe://exchange.example/capi"))
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivity(a.InitControlPlane)
	env.ExecuteWorkflow(func(ctx workflow.Context, input ControlPlaneBootstrapInput) (ControlPlaneBootstrapResult, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 30 * time.Second,
			RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Millisecond, MaximumAttempts: 2},
		})
		var result ControlPlaneBootstrapResult
		err := workflow.ExecuteActivity(ctx, a.InitControlPlane, input).Get(ctx, &result)
		return result, err
	}, input)

	require.NoError(t, env.GetWorkflowError())
	var result ControlPlaneBootstrapResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, "abcd", result.EtcdMemberID)
	require.Len(t, requests, 2)
	require.Equal(t, input.OperationID, requests[0].GetOperationId())
	require.Equal(t, input.OperationID, requests[1].GetOperationId())
	require.Equal(t, "example-key", requests[1].GetBootstrap().GetApiEncryption().GetKey())

	bootstrap := requests[0].GetBootstrap()
	require.Equal(t, cluster.ID.String(), bootstrap.GetCluster().GetClusterId())
	require.Equal(t, "[2001:db8::10]:6443", bootstrap.GetCluster().GetApiEndpoint())
	require.Equal(t, nvkeproto.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED, bootstrap.GetCluster().GetMode())
	require.Equal(t, "2Gi", bootstrap.GetHost().GetSystemReservedMemory())
	require.Equal(t, "1Gi", bootstrap.GetHost().GetKubeReservedMemory())
	require.Equal(t, nvkeproto.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_CONTAINER, bootstrap.GetHost().GetEnvironment())
	require.Equal(t, "test-key-name", bootstrap.GetApiEncryption().GetKeyName())
	var auth kubeadmconfig.OIDCAuthenticationConfig
	require.NoError(t, json.Unmarshal(bootstrap.GetCluster().GetAuthenticationConfigurationJson(), &auth))
	require.NotEmpty(t, auth.JWT)
	database.AssertExpectations(t)
}

func TestJoinControlPlaneActivityUsesExistingPeersAndReturnsRecoveryDetails(t *testing.T) {
	cluster, node, _, nodeSet, pool := snapshotJoinRecords()
	cluster.OIDCAuthEnabled = false
	cluster.SharedMaterialMode = db.SharedMaterialModeSealed
	database := expectBootstrapDatabase(cluster, node, nodeSet, pool, 1)
	now := time.Now()
	peer := db.Node{ID: uuid.New(), ClusterID: cluster.ID, ControlPlane: true, IP: "192.0.2.10"}
	peer.Conditions.Joined = db.NewCondition(true, "joined")
	peer.Conditions.Joined.LastTransitionTime = now.Add(-time.Hour)
	newerPeer := peer
	newerPeer.ID = uuid.New()
	newerPeer.IP = "2001:db8::12"
	newerPeer.Conditions.Joined.LastTransitionTime = now
	deletingPeer := peer
	deletingPeer.ID = uuid.New()
	deletingPeer.IP = "192.0.2.40"
	deletingPeer.Conditions.DeleteRequested = db.NewCondition(true, "deleting")
	otherCluster := peer
	otherCluster.ID = uuid.New()
	otherCluster.ClusterID = uuid.New()
	otherCluster.IP = "192.0.2.50"
	database.On("ListNodes", mock.Anything, mock.MatchedBy(func(filters db.NodeFilters) bool {
		return filters.ClusterID != nil && *filters.ClusterID == cluster.ID && filters.ControlPlane != nil && *filters.ControlPlane
	})).Return([]db.Node{deletingPeer, newerPeer, otherCluster, peer, node}, nil).Once()

	input := ControlPlaneBootstrapInput{ClusterID: cluster.ID, NodeID: node.ID, OperationID: "join-attempt"}
	var request *nvkeproto.JoinControlPlaneRequest
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{JoinControlPlaneHook: func(
		_ context.Context, _ db.Node, req *nvkeproto.JoinControlPlaneRequest,
	) (*nvkeproto.JoinControlPlaneResponse, error) {
		request = req
		return &nvkeproto.JoinControlPlaneResponse{
			Operation: &nvkeproto.NodeAgentOperationStatus{
				OperationId:  req.GetOperationId(),
				Phase:        nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_FAILED,
				ErrorMessage: "example-sensitive-agent-output",
			},
			EtcdMemberId:  "abce",
			FailureReason: nvkeproto.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_ETCD_RECOVERY_REQUIRED,
		}, nil
	}}}
	a := snapshotActivities(database, agent, snapshotSharedConfig())
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a.JoinControlPlane)
	_, err := env.ExecuteActivity(a.JoinControlPlane, input)

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "ControlPlaneEtcdRecoveryRequired", appErr.Type())
	require.True(t, appErr.NonRetryable())
	require.NotContains(t, err.Error(), "example-sensitive-agent-output")
	var result ControlPlaneBootstrapResult
	require.NoError(t, appErr.Details(&result))
	require.Equal(t, "abce", result.EtcdMemberID)
	require.Equal(t, input.OperationID, request.GetOperationId())
	require.Equal(t, []string{"https://192.0.2.10:2379", "https://[2001:db8::12]:2379"}, request.GetExistingEtcdEndpoints())
	require.Equal(t, "192.0.2.10:6443", request.GetBootstrap().GetCluster().GetApiEndpoint())
	require.Equal(t, nvkeproto.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED, request.GetBootstrap().GetCluster().GetMode())
	database.AssertExpectations(t)
}

func TestPollControlPlaneBootstrapWaitsForTerminalState(t *testing.T) {
	const attempt = "pending-seed"
	var calls int
	poll := func(ctx context.Context) (ControlPlaneBootstrapResult, error) {
		return pollControlPlaneBootstrap(ctx, attempt, time.Millisecond,
			func(ctx context.Context) (*nvkeproto.InitControlPlaneResponse, error) {
				if _, ok := ctx.Deadline(); !ok {
					return nil, fmt.Errorf("bootstrap RPC has no deadline")
				}
				calls++
				op := &nvkeproto.NodeAgentOperationStatus{OperationId: attempt, Phase: nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING}
				if calls == 3 {
					op.Phase = nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED
				}
				return &nvkeproto.InitControlPlaneResponse{Operation: op, EtcdMemberId: "1"}, nil
			})
	}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(poll)
	payload, err := env.ExecuteActivity(poll)
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	var result ControlPlaneBootstrapResult
	require.NoError(t, payload.Get(&result))
	require.Equal(t, "1", result.EtcdMemberID)
}
