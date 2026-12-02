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

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

type kubeadmStatusAnswer func(context.Context) (*nvkeproto.KubeadmStatusResponse, error)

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
