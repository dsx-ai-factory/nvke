// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"encoding/json"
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

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/workflows"
)

func TestReconcileControlPlaneJoinsOmitsEmptyNodePoolIDFromLookupLog(t *testing.T) {
	clusterID := uuid.MustParse("cccccccc-cccc-cccc-cccc-cccccccccccc")
	nodeID := uuid.MustParse("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
	const (
		workflowID = "join-node-eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
		runID      = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	)

	temporalClient := &temporalmocks.Client{}
	temporalClient.On("DescribeWorkflow", mock.Anything, workflowID, "").
		Return(nil, serviceerror.NewNotFound("workflow not found")).Once()
	workflowRun := &temporalmocks.WorkflowRun{}
	workflowRun.On("GetRunID").Return(runID).Once()
	temporalClient.On("ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(workflowRun, nil).Once()

	var logs bytes.Buffer
	r := &reconciler{
		cfg:                      config.Config{TemporalTaskQueue: "test-task-queue"},
		logger:                   slog.New(slog.NewJSONHandler(&logs, nil)),
		controllerTemporalClient: temporalClient,
	}
	cluster := db.Cluster{
		ID:   clusterID,
		Name: "test-cluster",
		Conditions: db.ClusterConditions{
			Provisioned: db.NewCondition(true, "provisioned"),
		},
	}
	cp := &controlPlane{nodes: []db.Node{{
		ID:           nodeID,
		Name:         "test-control-plane-node",
		ControlPlane: true,
		NodePoolID:   uuid.Nil,
		Conditions: db.NodeConditions{
			ReadyToJoin: db.NewCondition(true, "ready"),
		},
	}}}

	started, err := r.reconcileControlPlaneJoins(t.Context(), cluster, cp, true)
	require.NoError(t, err)
	require.True(t, started)
	temporalClient.AssertExpectations(t)
	workflowRun.AssertExpectations(t)

	var record map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &record))
	require.Equal(t, "Started control-plane JoinNode workflow", record["msg"])
	require.Equal(t, clusterID.String(), record["cluster_id"])
	require.NotContains(t, record, "node_pool_id")
	require.Equal(t, nodeID.String(), record["node_id"])
	require.Equal(t, "test-control-plane-node", record["node_name"])
	require.Equal(t, workflowID, record["workflow_id"])
	require.Equal(t, runID, record["run_id"])
}

func TestReconcileControlPlaneJoinsStartsAfterIsolatedSeedBootstrap(t *testing.T) {
	clusterID, nodeID := uuid.New(), uuid.New()
	workflowID := "join-node-" + nodeID.String()
	cluster := db.Cluster{
		ID: clusterID,
		Conditions: db.ClusterConditions{
			Provisioned:                db.NewCondition(false, "DNS installation pending"),
			ControlPlaneBootstrapReady: db.NewCondition(true, "seed ready"),
		},
		IsolatedControlPlaneBootstrap: true,
	}
	cp := &controlPlane{nodes: []db.Node{{
		ID: nodeID, ControlPlane: true, Conditions: db.NodeConditions{ReadyToJoin: db.NewCondition(true, "ready")},
	}}}
	workflowRun := &temporalmocks.WorkflowRun{}
	workflowRun.On("GetRunID").Return("run-id").Once()
	temporalClient := &temporalmocks.Client{}
	temporalClient.On("DescribeWorkflow", mock.Anything, workflowID, "").
		Return(nil, serviceerror.NewNotFound("workflow not found")).Once()
	temporalClient.On("ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, workflows.JoinNodeInput{
		NodeID: nodeID, ClusterID: clusterID, IsolatedControlPlaneBootstrap: true,
	}).Return(workflowRun, nil).Once()
	r := &reconciler{logger: slog.New(slog.DiscardHandler), controllerTemporalClient: temporalClient}

	started, err := r.reconcileControlPlaneJoins(t.Context(), cluster, cp, true)
	require.NoError(t, err)
	require.True(t, started)
	temporalClient.AssertExpectations(t)
	workflowRun.AssertExpectations(t)
}

// Until kubeadm-config carries the current snapshot no join starts, but a join
// already in flight still holds the slot, so a queued delete keeps waiting.
func TestReconcileControlPlaneJoinsWaitsForKubeadmConfig(t *testing.T) {
	nodeID := uuid.New()
	workflowID := "join-node-" + nodeID.String()
	tests := []struct {
		name         string
		describe     *tc.WorkflowExecutionDescription
		wantInFlight bool
	}{
		{name: "a ready node doesn't start"},
		{
			name: "a join in flight still holds the slot",
			describe: &tc.WorkflowExecutionDescription{RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{
				WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING},
			}},
			wantInFlight: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			temporalClient := &temporalmocks.Client{}
			if tt.describe == nil {
				temporalClient.On("DescribeWorkflow", mock.Anything, workflowID, "").
					Return(nil, serviceerror.NewNotFound("workflow not found")).Once()
			} else {
				temporalClient.On("DescribeWorkflow", mock.Anything, workflowID, "").Return(tt.describe, nil).Once()
			}
			r := &reconciler{logger: slog.New(slog.DiscardHandler), controllerTemporalClient: temporalClient}
			cluster := db.Cluster{ID: uuid.New(), Conditions: db.ClusterConditions{Provisioned: db.NewCondition(true, "provisioned")}}
			cp := &controlPlane{nodes: []db.Node{{
				ID: nodeID, ControlPlane: true,
				Conditions: db.NodeConditions{ReadyToJoin: db.NewCondition(true, "ready")},
			}}}

			inFlight, err := r.reconcileControlPlaneJoins(t.Context(), cluster, cp, false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantInFlight, inFlight)
			if tt.wantInFlight {
				assert.Equal(t, joinWaitRequeueInterval, r.requeue, "a held join checks back")
			}
			temporalClient.AssertExpectations(t) // ExecuteWorkflow is never called
		})
	}
}

func TestControlPlaneJoinCandidates(t *testing.T) {
	t.Parallel()

	older := time.Now().Add(-2 * time.Minute)
	newer := time.Now().Add(-1 * time.Minute)

	readyOlder := readyNode("cp-old", older)
	readyNewer := readyNode("cp-new", newer)
	alreadyProvisioned := db.Node{
		ID:        uuid.New(),
		Name:      "cp-done",
		CreatedAt: older.Add(-time.Minute),
		Conditions: db.NodeConditions{
			ReadyToJoin: db.NewCondition(true, "ready"),
			Provisioned: db.NewCondition(true, "done"),
		},
	}
	deleting := db.Node{
		ID:        uuid.New(),
		Name:      "cp-deleting",
		CreatedAt: older.Add(-2 * time.Minute),
		Conditions: db.NodeConditions{
			ReadyToJoin: db.NewCondition(true, "ready"),
			Provisioned: db.NewCondition(false, "not yet"),
			Deleting:    db.NewCondition(true, "deleting"),
		},
	}
	notReady := db.Node{
		ID:        uuid.New(),
		Name:      "cp-booting",
		CreatedAt: older.Add(-3 * time.Minute),
		Conditions: db.NodeConditions{
			ReadyToJoin: db.NewCondition(false, "not ready"),
			Provisioned: db.NewCondition(false, "not yet"),
		},
	}

	got := controlPlaneJoinCandidates([]db.Node{readyNewer, alreadyProvisioned, deleting, notReady, readyOlder})
	// Provisioned, deleting, and not-ready nodes are filtered out.
	assert.ElementsMatch(t, []uuid.UUID{readyOlder.ID, readyNewer.ID}, nodeIDs(got))

	assert.Empty(t, controlPlaneJoinCandidates([]db.Node{alreadyProvisioned, notReady}))
}

func TestSelectControlPlaneJoin(t *testing.T) {
	t.Parallel()

	base := time.Now().Add(-10 * time.Minute)
	// Node creation times (older node = smaller offset).
	nodeA := readyNode("cp-a", base)
	nodeB := readyNode("cp-b", base.Add(1*time.Minute))
	nodeC := readyNode("cp-c", base.Add(2*time.Minute))
	// A node whose delete was accepted but whose teardown hasn't started.
	leaving := readyNode("cp-leaving", base.Add(-time.Minute))
	leaving.Conditions.DeleteRequested = db.NewCondition(true, "Delete accepted")

	tests := []struct {
		name       string
		candidates []joinCandidate
		wantNodeID uuid.UUID
		wantOK     bool
	}{
		{
			name:       "no candidates",
			candidates: nil,
			wantOK:     false,
		},
		{
			name:       "single fresh node starts",
			candidates: []joinCandidate{{node: nodeA, status: joinStatusNotStarted}},
			wantNodeID: nodeA.ID,
			wantOK:     true,
		},
		{
			name: "fresh: starts the oldest node",
			candidates: []joinCandidate{
				{node: nodeB, status: joinStatusNotStarted},
				{node: nodeA, status: joinStatusNotStarted},
			},
			wantNodeID: nodeA.ID,
			wantOK:     true,
		},
		{
			name: "waits while any node's join is in flight",
			candidates: []joinCandidate{
				{node: nodeA, status: joinStatusNotStarted},
				{node: nodeB, status: joinStatusJoining},
			},
			wantOK: false,
		},
		{
			// Post-join work does not hold the serial slot: a node whose kubeadm
			// join already finished (Joined) must not block the next node's join.
			name: "starts next join while another node is in post-join",
			candidates: []joinCandidate{
				{node: nodeA, status: joinStatusPostJoin},
				{node: nodeB, status: joinStatusNotStarted},
			},
			wantNodeID: nodeB.ID,
			wantOK:     true,
		},
		{
			// Settling (completed, awaiting Provisioned) also does not block.
			name: "starts next join while another node is settling",
			candidates: []joinCandidate{
				{node: nodeA, status: joinStatusSettling},
				{node: nodeB, status: joinStatusNotStarted},
			},
			wantNodeID: nodeB.ID,
			wantOK:     true,
		},
		{
			name: "post-join and settling nodes alone start nothing new",
			candidates: []joinCandidate{
				{node: nodeA, status: joinStatusPostJoin},
				{node: nodeB, status: joinStatusSettling},
			},
			wantOK: false,
		},
		{
			// The rotation: an exhausted node is deprioritized behind a fresh one,
			// even though the exhausted node is older.
			name: "prefers a fresh node over an older exhausted one",
			candidates: []joinCandidate{
				{node: nodeA, status: joinStatusExhausted, closeTime: base.Add(5 * time.Minute)},
				{node: nodeB, status: joinStatusNotStarted},
			},
			wantNodeID: nodeB.ID,
			wantOK:     true,
		},
		{
			// Once nothing fresh remains, retry exhausted nodes oldest-failure-first.
			name: "retries the exhausted node whose failure is oldest",
			candidates: []joinCandidate{
				{node: nodeB, status: joinStatusExhausted, closeTime: base.Add(9 * time.Minute)},
				{node: nodeC, status: joinStatusExhausted, closeTime: base.Add(6 * time.Minute)},
			},
			wantNodeID: nodeC.ID,
			wantOK:     true,
		},
		{
			// Retrying it would hold the slot again, and the delete queued behind
			// the slot would never start.
			name:       "never retries a node whose delete was accepted",
			candidates: []joinCandidate{{node: leaving, status: joinStatusExhausted, closeTime: base}},
			wantOK:     false,
		},
		{
			name: "never starts a node whose delete was accepted",
			candidates: []joinCandidate{
				{node: leaving, status: joinStatusNotStarted},
				{node: nodeB, status: joinStatusNotStarted},
			},
			wantNodeID: nodeB.ID,
			wantOK:     true,
		},
		{
			// Joins stay serial: its join is still changing etcd membership.
			name: "a join in flight for a node whose delete was accepted still holds the slot",
			candidates: []joinCandidate{
				{node: leaving, status: joinStatusJoining},
				{node: nodeB, status: joinStatusNotStarted},
			},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node, ok := selectControlPlaneJoin(tc.candidates)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantNodeID, node.ID)
			}
		})
	}
}

func TestFirstJoiningNode(t *testing.T) {
	t.Parallel()

	a := readyNode("a", time.Now())
	b := readyNode("b", time.Now())
	c := readyNode("c", time.Now())

	blocker, ok := firstJoiningNode([]joinCandidate{
		{node: a, status: joinStatusPostJoin},
		{node: b, status: joinStatusJoining},
		{node: c, status: joinStatusSettling},
	})
	assert.True(t, ok)
	assert.Equal(t, b.ID, blocker.node.ID)
	assert.Equal(t, joinStatusJoining, blocker.status)

	// Post-join and settling nodes are not "joining" — nothing holds the slot.
	_, ok = firstJoiningNode([]joinCandidate{
		{node: a, status: joinStatusPostJoin},
		{node: b, status: joinStatusSettling},
	})
	assert.False(t, ok)
}

func readyNode(name string, createdAt time.Time) db.Node {
	return db.Node{
		ID:        uuid.New(),
		Name:      name,
		CreatedAt: createdAt,
		Conditions: db.NodeConditions{
			ReadyToJoin: db.NewCondition(true, "ready"),
			Provisioned: db.NewCondition(false, "not yet"),
		},
	}
}

func nodeIDs(nodes []db.Node) []uuid.UUID {
	ids := make([]uuid.UUID, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	return ids
}

// TestControlPlaneJoinDeleteGate covers what reconcileControlPlaneJoins holds
// joins on. A join and an etcd member removal both mutate etcd membership, so a
// teardown actually in flight blocks a join. A delete that is only queued does
// not: it has not touched etcd, and the reconcile order deliberately finishes
// growing before it starts shrinking.
func TestControlPlaneJoinDeleteGate(t *testing.T) {
	t.Parallel()

	healthy := db.Node{
		ID:   uuid.MustParse("00000000-0000-0000-0000-0000000000a1"),
		Name: "cp-healthy",
		Conditions: db.NodeConditions{
			Joined:          db.NewCondition(true, "Joined"),
			KubernetesReady: db.NewCondition(true, "Ready"),
		},
	}
	tearingDown := db.Node{
		ID:         uuid.MustParse("00000000-0000-0000-0000-0000000000b2"),
		Name:       "cp-tearing-down",
		Conditions: db.NodeConditions{Deleting: db.NewCondition(true, "Node deletion in progress")},
	}
	deleteRequested := db.Node{
		ID:         uuid.MustParse("00000000-0000-0000-0000-0000000000c3"),
		Name:       "cp-delete-requested",
		Conditions: db.NodeConditions{DeleteRequested: db.NewCondition(true, "Delete accepted")},
	}

	tests := []struct {
		name        string
		nodes       []db.Node
		wantInFlght bool
		wantName    string
	}{
		{
			name:  "no delete in flight lets joins proceed",
			nodes: []db.Node{healthy},
		},
		{
			name:        "a running teardown holds joins",
			nodes:       []db.Node{healthy, tearingDown},
			wantInFlght: true,
			wantName:    "cp-tearing-down",
		},
		{
			// Grow before shrink: a queued delete waits for the join, not the
			// other way round, so it must not register here.
			name:  "an accepted but not yet started delete does not hold joins",
			nodes: []db.Node{healthy, deleteRequested},
		},
		{
			name:  "no control-plane nodes at all",
			nodes: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			node, inFlight := (&controlPlane{nodes: tt.nodes}).nodeTearingDown()
			assert.Equal(t, tt.wantInFlght, inFlight)
			if tt.wantInFlght {
				assert.Equal(t, tt.wantName, node.Name, "the blocked-on node should be named for the log line")
			}
		})
	}
}
