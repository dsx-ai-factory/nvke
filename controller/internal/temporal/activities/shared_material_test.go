// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// sharedMaterialFixture is a relay cluster in an in-memory database, with a
// joined first control-plane node, and activities whose fake agent answers
// the shared-material RPCs through its hooks.
type sharedMaterialFixture struct {
	database   db.DB
	agent      *agenttest.FakeClient
	activities *Activities
	cluster    db.Cluster
	first      db.Node
	// exportSources, installs and beginClusterIDs record the source node of
	// each Export, each Install request and the cluster ID of each
	// BeginReceive.
	exportSources   []uuid.UUID
	installs        []*nvkeproto.InstallSharedMaterialRequest
	beginClusterIDs []string
	nodeCount       int
}

func newSharedMaterialFixture(t *testing.T, mode db.SharedMaterialMode) *sharedMaterialFixture {
	t.Helper()
	ctx := context.Background()
	bunDB := testutil.SetupDB(ctx, t, (*db.Cluster)(nil), (*db.NodePool)(nil), (*db.NodeSet)(nil), (*db.Node)(nil))
	database := db.NewDB(bunDB)
	cluster, err := database.CreateCluster(ctx, &db.Cluster{
		ID:                 uuid.New(),
		Name:               "relay-" + uuid.NewString(),
		KubernetesVersion:  "1.34.0",
		SharedMaterialMode: mode,
	})
	require.NoError(t, err)

	f := &sharedMaterialFixture{
		database: database,
		agent:    &agenttest.FakeClient{},
		cluster:  cluster,
	}
	f.activities = &Activities{db: database, nodeAgentClient: f.agent}
	f.first = f.addNode(t, "cp-0", true, func(node *db.Node) { node.Conditions.Joined = db.NewCondition(true, "joined") })

	f.agent.BeginSharedMaterialReceiveHook = func(_ db.Node, req *nvkeproto.BeginSharedMaterialReceiveRequest) (*nvkeproto.BeginSharedMaterialReceiveResponse, error) {
		f.beginClusterIDs = append(f.beginClusterIDs, req.GetClusterId())
		return &nvkeproto.BeginSharedMaterialReceiveResponse{Recipient: &nvkeproto.SharedMaterialRecipient{PublicKey: []byte("one-time-public-key")}}, nil
	}
	f.agent.ExportSharedMaterialHook = func(node db.Node, _ *nvkeproto.ExportSharedMaterialRequest) (*nvkeproto.ExportSharedMaterialResponse, error) {
		f.exportSources = append(f.exportSources, node.ID)
		return &nvkeproto.ExportSharedMaterialResponse{Sealed: &nvkeproto.SealedSharedMaterial{Payload: []byte("sealed-payload")}}, nil
	}
	f.agent.InstallSharedMaterialHook = func(_ db.Node, req *nvkeproto.InstallSharedMaterialRequest) (*nvkeproto.InstallSharedMaterialResponse, error) {
		f.installs = append(f.installs, req)
		return &nvkeproto.InstallSharedMaterialResponse{}, nil
	}
	return f
}

func (f *sharedMaterialFixture) addNode(t *testing.T, name string, controlPlane bool, mutate func(*db.Node)) db.Node {
	t.Helper()
	node := db.Node{
		ID:                     uuid.New(),
		ClusterID:              f.cluster.ID,
		Name:                   name,
		IP:                     fmt.Sprintf("10.0.0.%d", 10+f.nodeCount),
		ControlPlane:           controlPlane,
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
	}
	if mutate != nil {
		mutate(&node)
	}
	f.nodeCount++
	created, err := f.database.CreateNode(context.Background(), &node)
	require.NoError(t, err)
	return created
}

func requireNonRetryable(t *testing.T, err error, want bool) {
	t.Helper()
	var appErr *temporal.ApplicationError
	if !want {
		require.False(t, errors.As(err, &appErr) && appErr.NonRetryable(), "error must be retryable: %v", err)
		return
	}
	require.ErrorAs(t, err, &appErr)
	require.True(t, appErr.NonRetryable(), "error must be non-retryable: %v", err)
}

func TestDeliverSharedMaterialSkipsLegacyClusters(t *testing.T) {
	f := newSharedMaterialFixture(t, db.SharedMaterialModeLegacy)
	joiner := f.addNode(t, "cp-1", true, nil)
	ctx := context.Background()

	require.NoError(t, f.activities.DeliverSharedMaterial(ctx, SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID}))

	require.Empty(t, f.agent.BeginSharedMaterialReceiveCalls)
}

// A cluster whose mode is none of the known ones fails closed: delivery fails
// without a retry and calls no agent.
func TestDeliverSharedMaterialRejectsAnUnknownMode(t *testing.T) {
	f := newSharedMaterialFixture(t, db.SharedMaterialMode("bogus"))
	joiner := f.addNode(t, "cp-1", true, nil)
	ctx := context.Background()

	deliverErr := f.activities.DeliverSharedMaterial(ctx, SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID})

	requireNonRetryable(t, deliverErr, true)
	require.ErrorContains(t, deliverErr, materialrelay.ErrUnknownMode.Error())
	require.Empty(t, f.agent.BeginSharedMaterialReceiveCalls)
}

// Scale-out, replacement and upgrade-by-replacement all deliver from a joined
// control-plane node that no delete is pending or running on.
func TestDeliverSharedMaterialToEachJoiningControlPlaneNode(t *testing.T) {
	type parameters struct {
		// replaced marks the delete in flight on cp-0, the node being replaced.
		replaced     func(*db.Node)
		wantFromPeer bool
	}
	tests := map[string]parameters{
		"scale-out": {},
		"replacement of a node being torn down": {
			replaced:     func(node *db.Node) { node.Conditions.Deleting = db.NewCondition(true, "deleting") },
			wantFromPeer: true,
		},
		"upgrade by replacement of a node with a requested delete": {
			replaced:     func(node *db.Node) { node.Conditions.DeleteRequested = db.NewCondition(true, "replaced by upgrade") },
			wantFromPeer: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
			ctx := context.Background()
			wantSource := f.first.ID
			if params.replaced != nil {
				replaced := f.first
				params.replaced(&replaced)
				_, err := f.database.UpdateNode(ctx, &replaced)
				require.NoError(t, err)
			}
			if params.wantFromPeer {
				wantSource = f.addNode(t, "cp-1", true, func(node *db.Node) { node.Conditions.Joined = db.NewCondition(true, "joined") }).ID
			}
			joiner := f.addNode(t, "cp-new", true, nil)

			require.NoError(t, f.activities.DeliverSharedMaterial(ctx, SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID}))

			require.Equal(t, []uuid.UUID{wantSource}, f.exportSources)
			require.Equal(t, []uuid.UUID{joiner.ID}, f.agent.InstallSharedMaterialCalls)
			require.Len(t, f.installs, 1)
			require.Equal(t, []byte("sealed-payload"), f.installs[0].GetSealed().GetPayload())
		})
	}
}

// A join after a failed attempt receives the material again, with a new
// BeginReceive.
func TestDeliverSharedMaterialAgainAfterAFailedAttempt(t *testing.T) {
	f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
	ctx := context.Background()
	joiner := f.addNode(t, "cp-1", true, nil)
	input := SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID}

	require.NoError(t, f.activities.DeliverSharedMaterial(ctx, input))
	require.NoError(t, f.activities.DeliverSharedMaterial(ctx, input))

	require.Equal(t, []uuid.UUID{joiner.ID, joiner.ID}, f.agent.InstallSharedMaterialCalls)
	require.Equal(t, []string{f.cluster.ID.String(), f.cluster.ID.String()}, f.beginClusterIDs)
}

func TestDeliverSharedMaterialSkipsWorkers(t *testing.T) {
	f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
	worker := f.addNode(t, "worker-1", false, nil)

	require.NoError(t, f.activities.DeliverSharedMaterial(context.Background(), SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: worker.ID}))

	require.Empty(t, f.agent.BeginSharedMaterialReceiveCalls)
	require.Empty(t, f.agent.InstallSharedMaterialCalls)
}

// A permanent relay error is non-retryable; a transient one is left to the
// activity's retry policy.
func TestSharedMaterialActivityErrorRetryability(t *testing.T) {
	type parameters struct {
		code          codes.Code
		wantPermanent bool
	}
	tests := map[string]parameters{
		"unavailable":         {code: codes.Unavailable},
		"deadline exceeded":   {code: codes.DeadlineExceeded},
		"aborted":             {code: codes.Aborted},
		"invalid argument":    {code: codes.InvalidArgument, wantPermanent: true},
		"permission denied":   {code: codes.PermissionDenied, wantPermanent: true},
		"unimplemented":       {code: codes.Unimplemented, wantPermanent: true},
		"failed precondition": {code: codes.FailedPrecondition, wantPermanent: true},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
			ctx := context.Background()
			joiner := f.addNode(t, "cp-1", true, nil)
			agentErr := status.Error(params.code, "agent failure")
			f.agent.InstallSharedMaterialHook = func(db.Node, *nvkeproto.InstallSharedMaterialRequest) (*nvkeproto.InstallSharedMaterialResponse, error) {
				return nil, agentErr
			}

			deliverErr := f.activities.DeliverSharedMaterial(ctx, SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID})

			require.ErrorContains(t, deliverErr, "failed to deliver shared material")
			requireNonRetryable(t, deliverErr, params.wantPermanent)
			if !params.wantPermanent {
				require.Equal(t, params.code, status.Code(deliverErr))
			}
		})
	}
}

// A relay error with no agent call behind it, such as no source to export
// from, is permanent.
func TestDeliverSharedMaterialWithoutASourceIsNonRetryable(t *testing.T) {
	f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
	ctx := context.Background()
	first := f.first
	first.Conditions.Deleting = db.NewCondition(true, "deleting")
	_, err := f.database.UpdateNode(ctx, &first)
	require.NoError(t, err)
	joiner := f.addNode(t, "cp-1", true, nil)

	err = f.activities.DeliverSharedMaterial(ctx, SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: joiner.ID})

	requireNonRetryable(t, err, true)
	require.ErrorContains(t, err, materialrelay.ErrNoSource.Error())
	require.Empty(t, f.agent.BeginSharedMaterialReceiveCalls)
}

// A cluster or node that is gone fails delivery without a retry, and calls no
// agent.
func TestDeliverSharedMaterialForAMissingRecordIsNonRetryable(t *testing.T) {
	tests := map[string]func(f *sharedMaterialFixture, joiner db.Node) SharedMaterialInput{
		"missing cluster": func(_ *sharedMaterialFixture, joiner db.Node) SharedMaterialInput {
			return SharedMaterialInput{ClusterID: uuid.New(), NodeID: joiner.ID}
		},
		"missing node": func(f *sharedMaterialFixture, _ db.Node) SharedMaterialInput {
			return SharedMaterialInput{ClusterID: f.cluster.ID, NodeID: uuid.New()}
		},
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSharedMaterialFixture(t, db.SharedMaterialModeSealed)
			joiner := f.addNode(t, "cp-1", true, nil)

			err := f.activities.DeliverSharedMaterial(context.Background(), input(f, joiner))

			requireNonRetryable(t, err, true)
			require.ErrorIs(t, err, db.ErrNotFound)
			require.Empty(t, f.agent.BeginSharedMaterialReceiveCalls)
			require.Empty(t, f.agent.ExportSharedMaterialCalls)
			require.Empty(t, f.agent.InstallSharedMaterialCalls)
		})
	}
}
