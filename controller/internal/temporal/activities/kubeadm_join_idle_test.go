// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

type kubeadmStatusAnswer func(context.Context) (*nvkeproto.KubeadmStatusResponse, error)

// cancelUnimplemented answers CancelKubeadmJoin as an agent that predates it.
func cancelUnimplemented(context.Context, db.Node) (bool, error) {
	return false, status.Error(codes.Unimplemented, "unknown method CancelKubeadmJoin")
}

// The poll, as it runs against an agent that can't cancel the join.
func TestWaitForKubeadmJoinIdle(t *testing.T) {
	const unreachableAfter = 500 * time.Millisecond
	status := func(phase, state string) kubeadmStatusAnswer {
		return func(context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
			return &nvkeproto.KubeadmStatusResponse{KubeadmPhase: phase, KubeadmStatus: state}, nil
		}
	}
	joining, failed := status("join", "pending"), status("join", "error")
	refused := func(context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
		return nil, errors.New("connection refused")
	}
	hung := func(ctx context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	tests := []struct {
		name string
		// answers are returned in order; the last one repeats.
		answers     []kubeadmStatusAnswer
		wantOutcome KubeadmJoinIdleOutcome
		maxElapsed  time.Duration
	}{
		{name: "no join running", answers: []kubeadmStatusAnswer{failed}, wantOutcome: KubeadmJoinIdle},
		{name: "waits for a running join to end", answers: []kubeadmStatusAnswer{joining, joining, failed}, wantOutcome: KubeadmJoinIdle},
		// One refused call, then an answer one poll later: far inside the window.
		{name: "a single failed call does not end the wait", answers: []kubeadmStatusAnswer{joining, refused, failed}, wantOutcome: KubeadmJoinIdle},
		{name: "an agent that keeps refusing", answers: []kubeadmStatusAnswer{refused}, wantOutcome: KubeadmJoinAgentUnreachable},
		// The window counts from the start of the call that hung, so the wait
		// ends after one window, not two.
		{name: "a hung agent", answers: []kubeadmStatusAnswer{hung}, wantOutcome: KubeadmJoinAgentUnreachable, maxElapsed: 2*unreachableAfter - 100*time.Millisecond},
		// The window counts from the first failed call, so a call that hangs
		// after a run of refusals gets only what is left of it.
		{
			name:        "an agent that refuses, then hangs",
			answers:     append(slices.Repeat([]kubeadmStatusAnswer{refused}, 20), hung),
			wantOutcome: KubeadmJoinAgentUnreachable,
			maxElapsed:  unreachableAfter + 250*time.Millisecond,
		},
		{name: "a join still reported at the timeout", answers: []kubeadmStatusAnswer{joining}, wantOutcome: KubeadmJoinStillPending},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), Name: "cp-joining", ControlPlane: true}
			database := &testutil.MockDB{}
			database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Once()

			calls := 0
			fakeAgent := &agenttest.FakeClient{
				CancelKubeadmJoinHook: cancelUnimplemented,
				GetKubeadmStatusHook: func(ctx context.Context, got db.Node) (*nvkeproto.KubeadmStatusResponse, error) {
					assert.Equal(t, node.ID, got.ID)
					next := tt.answers[min(calls, len(tt.answers)-1)]
					calls++
					return next(ctx)
				},
			}
			a := &Activities{db: database, nodeAgentClient: fakeAgent}

			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(a.WaitForKubeadmJoinIdle)
			start := time.Now()
			val, err := env.ExecuteActivity(a.WaitForKubeadmJoinIdle, WaitForKubeadmJoinIdleInput{
				NodeID:           node.ID,
				Timeout:          2 * time.Second,
				PollInterval:     20 * time.Millisecond,
				UnreachableAfter: unreachableAfter,
			})
			elapsed := time.Since(start)
			require.NoError(t, err)

			var outcome KubeadmJoinIdleOutcome
			require.NoError(t, val.Get(&outcome))
			assert.Equal(t, tt.wantOutcome, outcome)
			if tt.maxElapsed > 0 {
				assert.Less(t, elapsed, tt.maxElapsed)
			}
			database.AssertExpectations(t)
		})
	}
}

// The activity cancels the join first, and falls back to the poll on any error.
func TestWaitForKubeadmJoinIdleCancelsTheJoin(t *testing.T) {
	const unreachableAfter = 500 * time.Millisecond
	answer := func(canceled bool, err error) func(context.Context, db.Node) (bool, error) {
		return func(context.Context, db.Node) (bool, error) { return canceled, err }
	}
	hung := func(ctx context.Context, _ db.Node) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}
	joinFailed := func(context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
		return &nvkeproto.KubeadmStatusResponse{KubeadmPhase: "join", KubeadmStatus: "error"}, nil
	}
	refused := func(context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
		return nil, errors.New("connection refused")
	}
	// joinFailedInTime answers like a gRPC call: not at all once its deadline
	// has passed.
	joinFailedInTime := func(ctx context.Context) (*nvkeproto.KubeadmStatusResponse, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return joinFailed(ctx)
	}

	tests := []struct {
		name        string
		cancel      func(context.Context, db.Node) (bool, error)
		status      kubeadmStatusAnswer
		wantOutcome KubeadmJoinIdleOutcome
		wantPolled  bool
		maxElapsed  time.Duration
	}{
		{name: "a running join is canceled", cancel: answer(true, nil), wantOutcome: KubeadmJoinIdle},
		{name: "no join running", cancel: answer(false, nil), wantOutcome: KubeadmJoinIdle},
		{name: "an agent without the RPC falls back to the poll", cancel: cancelUnimplemented, status: joinFailed, wantOutcome: KubeadmJoinIdle, wantPolled: true},
		{name: "another error falls back to the poll", cancel: answer(false, errors.New("connection refused")), status: joinFailed, wantOutcome: KubeadmJoinIdle, wantPolled: true},
		// A cancel that times out, as on an agent busy with a reset, leaves the
		// first poll time to reach an agent that answers.
		{name: "a cancel that times out falls back to the poll", cancel: hung, status: joinFailedInTime, wantOutcome: KubeadmJoinIdle, wantPolled: true},
		// The cancel's time counts toward the poll's unreachable window, so the
		// wait still ends after one window.
		{
			name:        "an agent that doesn't answer",
			cancel:      hung,
			status:      refused,
			wantOutcome: KubeadmJoinAgentUnreachable,
			wantPolled:  true,
			maxElapsed:  unreachableAfter + 250*time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), Name: "cp-joining", ControlPlane: true}
			database := &testutil.MockDB{}
			database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Once()

			polled := false
			fakeAgent := &agenttest.FakeClient{
				CancelKubeadmJoinHook: func(ctx context.Context, got db.Node) (bool, error) {
					assert.Equal(t, node.ID, got.ID)
					return tt.cancel(ctx, got)
				},
				GetKubeadmStatusHook: func(ctx context.Context, _ db.Node) (*nvkeproto.KubeadmStatusResponse, error) {
					polled = true
					return tt.status(ctx)
				},
			}
			a := &Activities{db: database, nodeAgentClient: fakeAgent}

			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(a.WaitForKubeadmJoinIdle)
			start := time.Now()
			val, err := env.ExecuteActivity(a.WaitForKubeadmJoinIdle, WaitForKubeadmJoinIdleInput{
				NodeID:           node.ID,
				Timeout:          2 * time.Second,
				PollInterval:     20 * time.Millisecond,
				UnreachableAfter: unreachableAfter,
			})
			elapsed := time.Since(start)
			require.NoError(t, err)

			var outcome KubeadmJoinIdleOutcome
			require.NoError(t, val.Get(&outcome))
			assert.Equal(t, tt.wantOutcome, outcome)
			assert.Equal(t, tt.wantPolled, polled)
			if tt.maxElapsed > 0 {
				assert.Less(t, elapsed, tt.maxElapsed)
			}
			database.AssertExpectations(t)
		})
	}
}

// The activity cancels the agent's join only once JoinNode has closed, so
// JoinNode can't send another join after the cancel.
func TestWaitForKubeadmJoinIdleWaitsForJoinNode(t *testing.T) {
	const closeTimeout = 300 * time.Millisecond
	type check struct {
		running bool
		err     error
	}
	running, closed, failed := check{running: true}, check{}, check{err: errors.New("unavailable")}

	tests := []struct {
		name           string
		workflowID     string
		checks         []check // returned in order; the last one repeats.
		wantChecks     int     // the number of checks before the cancel; -1 for at least two.
		wantMinElapsed time.Duration
	}{
		{name: "JoinNode already closed", workflowID: "join-node-x", checks: []check{closed}, wantChecks: 1},
		{name: "waits for JoinNode to close", workflowID: "join-node-x", checks: []check{running, running, closed}, wantChecks: 3},
		{name: "keeps checking after an error", workflowID: "join-node-x", checks: []check{failed, closed}, wantChecks: 2},
		{name: "cancels anyway when JoinNode doesn't close", workflowID: "join-node-x", checks: []check{running}, wantChecks: -1, wantMinElapsed: closeTimeout},
		{name: "no JoinNode to wait for", checks: []check{running}, wantChecks: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), Name: "cp-joining", ControlPlane: true}
			database := &testutil.MockDB{}
			database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Once()

			var checks, checksAtCancel int
			fakeAgent := &agenttest.FakeClient{
				CancelKubeadmJoinHook: func(context.Context, db.Node) (bool, error) {
					checksAtCancel = checks
					return true, nil
				},
			}
			a := &Activities{
				db:              database,
				nodeAgentClient: fakeAgent,
				workflowRunning: func(_ context.Context, workflowID string) (bool, error) {
					assert.Equal(t, tt.workflowID, workflowID)
					next := tt.checks[min(checks, len(tt.checks)-1)]
					checks++
					return next.running, next.err
				},
			}

			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(a.WaitForKubeadmJoinIdle)
			start := time.Now()
			val, err := env.ExecuteActivity(a.WaitForKubeadmJoinIdle, WaitForKubeadmJoinIdleInput{
				NodeID:           node.ID,
				Timeout:          2 * time.Second,
				PollInterval:     20 * time.Millisecond,
				UnreachableAfter: 500 * time.Millisecond,
				JoinWorkflowID:   tt.workflowID,
				JoinCloseTimeout: closeTimeout,
			})
			elapsed := time.Since(start)
			require.NoError(t, err)

			var outcome KubeadmJoinIdleOutcome
			require.NoError(t, val.Get(&outcome))
			assert.Equal(t, KubeadmJoinIdle, outcome)
			if tt.wantChecks >= 0 {
				assert.Equal(t, tt.wantChecks, checksAtCancel)
			} else {
				assert.GreaterOrEqual(t, checksAtCancel, 2)
			}
			assert.Equal(t, checks, checksAtCancel, "checked JoinNode after the cancel")
			assert.GreaterOrEqual(t, elapsed, tt.wantMinElapsed)
			database.AssertExpectations(t)
		})
	}
}
