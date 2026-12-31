// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodes_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

func TestPickControlPlaneRunbookCandidates(t *testing.T) {
	healthyA := node("a", db.ConditionStatusTrue, db.ConditionStatusTrue, db.ConditionStatusFalse)
	healthyB := node("b", db.ConditionStatusTrue, db.ConditionStatusTrue, db.ConditionStatusFalse)
	healthyC := node("c", db.ConditionStatusTrue, db.ConditionStatusTrue, db.ConditionStatusFalse)
	unreachable := node("dead", db.ConditionStatusTrue, db.ConditionStatusFalse, db.ConditionStatusFalse)
	unknown := node("unknown", db.ConditionStatusTrue, db.ConditionStatusUnknown, db.ConditionStatusFalse)
	deleting := node("deleting", db.ConditionStatusTrue, db.ConditionStatusTrue, db.ConditionStatusTrue)
	notJoined := node("not-joined", db.ConditionStatusFalse, db.ConditionStatusTrue, db.ConditionStatusFalse)

	type parameters struct {
		input                 []db.Node
		wantNames             []string
		wantHealthyCandidates bool
		wantCandidates        int
	}

	tests := map[string]parameters{
		"all joined and healthy returns all": {
			input:                 []db.Node{healthyA, healthyB, healthyC},
			wantNames:             []string{"a", "b", "c"},
			wantHealthyCandidates: true,
			wantCandidates:        3,
		},
		"skips unreachable joined node": {
			input:                 []db.Node{healthyA, unreachable, healthyB},
			wantNames:             []string{"a", "b"},
			wantHealthyCandidates: true,
			wantCandidates:        2,
		},
		"skips KubernetesReady unknown joined node": {
			input:                 []db.Node{healthyA, unknown, healthyB},
			wantNames:             []string{"a", "b"},
			wantHealthyCandidates: true,
			wantCandidates:        2,
		},
		"skips deleting node even if KubernetesReady true": {
			input:                 []db.Node{healthyA, deleting, healthyB},
			wantNames:             []string{"a", "b"},
			wantHealthyCandidates: true,
			wantCandidates:        2,
		},
		"skips not joined node entirely": {
			input:                 []db.Node{healthyA, notJoined, healthyB},
			wantNames:             []string{"a", "b"},
			wantHealthyCandidates: true,
			wantCandidates:        2,
		},
		"falls back to joined when no node is healthy": {
			input:                 []db.Node{unreachable, unknown},
			wantNames:             []string{"dead", "unknown"},
			wantHealthyCandidates: false,
			wantCandidates:        2,
		},
		"fallback excludes not joined nodes": {
			input:                 []db.Node{unreachable, notJoined},
			wantNames:             []string{"dead"},
			wantHealthyCandidates: false,
			wantCandidates:        1,
		},
		"no joined nodes returns empty": {
			input:                 []db.Node{notJoined},
			wantNames:             []string{},
			wantHealthyCandidates: false,
			wantCandidates:        0,
		},
		"empty input returns empty": {
			input:                 []db.Node{},
			wantNames:             []string{},
			wantHealthyCandidates: false,
			wantCandidates:        0,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			candidates, healthyCandidates := nodes.PickControlPlaneRunbookCandidates(params.input)

			require.Len(t, candidates, params.wantCandidates)
			assert.Equal(t, params.wantHealthyCandidates, healthyCandidates)

			gotNames := make([]string, 0, len(candidates))
			for _, c := range candidates {
				gotNames = append(gotNames, c.Name)
			}
			assert.ElementsMatch(t, params.wantNames, gotNames)
		})
	}
}

func node(name string, joined, kubernetesReady, deleting db.ConditionStatus) db.Node {
	return db.Node{
		ID:   uuid.New(),
		Name: name,
		Conditions: db.NodeConditions{
			Joined:          db.Condition{Status: joined},
			KubernetesReady: db.Condition{Status: kubernetesReady},
			Deleting:        db.Condition{Status: deleting},
		},
	}
}

func TestJoinSourceCandidates(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	source := func(name string, age time.Duration, mutate func(*db.Node)) db.Node {
		n := db.Node{ID: uuid.New(), Name: name, IP: "10.0.0.10", ControlPlane: true, CreatedAt: created.Add(-age)}
		n.Conditions.Joined.Status = db.ConditionStatusTrue
		n.Conditions.KubernetesReady.Status = db.ConditionStatusTrue
		n.Conditions.NodeAgentReady.Status = db.ConditionStatusTrue
		if mutate != nil {
			mutate(&n)
		}
		return n
	}
	healthyOld := source("healthy-old", 3*time.Hour, nil)
	healthyNew := source("healthy-new", time.Hour, nil)
	kubeletDown := source("kubelet-down", 5*time.Hour, func(n *db.Node) { n.Conditions.KubernetesReady.Status = db.ConditionStatusUnknown })
	agentDown := source("agent-down", 4*time.Hour, func(n *db.Node) { n.Conditions.NodeAgentReady.Status = db.ConditionStatusFalse })
	deleting := source("deleting", 6*time.Hour, func(n *db.Node) { n.Conditions.Deleting.Status = db.ConditionStatusTrue })
	deleteRequested := source("delete-requested", 6*time.Hour, func(n *db.Node) { n.Conditions.DeleteRequested.Status = db.ConditionStatusTrue })
	notJoined := source("not-joined", 6*time.Hour, func(n *db.Node) { n.Conditions.Joined.Status = db.ConditionStatusFalse })
	noAddress := source("no-address", 6*time.Hour, func(n *db.Node) { n.IP = "" })
	joiner := source("joiner", 6*time.Hour, nil)
	twinA := source("twin-a", 2*time.Hour, func(n *db.Node) { n.ID = uuid.MustParse("00000000-0000-4000-8000-00000000000a") })
	twinB := source("twin-b", 2*time.Hour, func(n *db.Node) { n.ID = uuid.MustParse("00000000-0000-4000-8000-00000000000b") })

	type parameters struct {
		input     []db.Node
		wantNames []string
	}
	tests := map[string]parameters{
		"healthy nodes first, then the oldest": {
			input:     []db.Node{healthyNew, kubeletDown, healthyOld, agentDown},
			wantNames: []string{"healthy-old", "healthy-new", "kubelet-down", "agent-down"},
		},
		"leaves out the joiner and nodes that can't serve": {
			input:     []db.Node{joiner, deleting, deleteRequested, notJoined, noAddress, healthyNew},
			wantNames: []string{"healthy-new"},
		},
		"breaks a creation-time tie by ID": {
			input:     []db.Node{twinB, twinA},
			wantNames: []string{"twin-a", "twin-b"},
		},
		"no candidate": {
			input:     []db.Node{joiner, deleting},
			wantNames: []string{},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			candidates := nodes.JoinSourceCandidates(params.input, joiner.ID)

			gotNames := make([]string, 0, len(candidates))
			for _, c := range candidates {
				gotNames = append(gotNames, c.Name)
			}
			assert.Equal(t, params.wantNames, gotNames)

			// The order doesn't depend on the order the database returned.
			reversed := make([]db.Node, len(params.input))
			for i, n := range params.input {
				reversed[len(params.input)-1-i] = n
			}
			assert.Equal(t, candidates, nodes.JoinSourceCandidates(reversed, joiner.ID))
		})
	}
}

func TestTryEachSource(t *testing.T) {
	a, b, c := db.Node{Name: "a"}, db.Node{Name: "b"}, db.Node{Name: "c"}
	errA, errB, errC := errors.New("a failed"), errors.New("b failed"), errors.New("c failed")

	type parameters struct {
		fail      map[string]error
		wantTried []string
		want      string
		wantErrs  []error
	}
	tests := map[string]parameters{
		"the first source answers": {
			wantTried: []string{"a"},
			want:      "a",
		},
		"any error moves to the next source": {
			fail:      map[string]error{"a": errA, "b": errB},
			wantTried: []string{"a", "b", "c"},
			want:      "c",
		},
		"every source fails": {
			fail:      map[string]error{"a": errA, "b": errB, "c": errC},
			wantTried: []string{"a", "b", "c"},
			wantErrs:  []error{errA, errB, errC},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			var tried []string
			got, err := nodes.TryEachSource(context.Background(), []db.Node{a, b, c}, func(ctx context.Context, source db.Node) (string, error) {
				tried = append(tried, source.Name)
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline, "each call is bounded")
				if err := params.fail[source.Name]; err != nil {
					return "", err
				}
				return source.Name, nil
			})

			assert.Equal(t, params.wantTried, tried)
			assert.Equal(t, params.want, got)
			if params.wantErrs == nil {
				require.NoError(t, err)
			}
			for _, want := range params.wantErrs {
				require.ErrorIs(t, err, want)
			}
		})
	}

	t.Run("stops when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var tried []string
		_, err := nodes.TryEachSource(ctx, []db.Node{a, b, c}, func(_ context.Context, source db.Node) (string, error) {
			tried = append(tried, source.Name)
			cancel()
			return "", errA
		})

		assert.Equal(t, []string{"a"}, tried)
		require.ErrorIs(t, err, errA)
	})

	t.Run("no sources", func(t *testing.T) {
		_, err := nodes.TryEachSource(context.Background(), nil, func(context.Context, db.Node) (string, error) {
			t.Fatal("no call without a source")
			return "", nil
		})
		require.Error(t, err)
	})
}
