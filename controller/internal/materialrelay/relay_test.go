// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package materialrelay_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
)

// agentCall is one call the fake agent received.
type agentCall struct {
	step      string
	node      uuid.UUID
	clusterID uuid.UUID
	recipient materialrelay.Recipient
	sealed    materialrelay.Sealed
}

// fakeAgent records each call in order, and fails a step with its error in
// fail. A step's error is returned once, then removed. exportFail fails every
// Export from a source node.
type fakeAgent struct {
	calls           []agentCall
	fail            map[string]error
	exportFail      map[uuid.UUID]error
	exportDeadlines []time.Duration
}

func (a *fakeAgent) failing(step string) error {
	err := a.fail[step]
	delete(a.fail, step)
	return err
}

func (a *fakeAgent) BeginReceive(_ context.Context, node db.Node, clusterID uuid.UUID) (materialrelay.Recipient, error) {
	a.calls = append(a.calls, agentCall{step: "BeginReceive", node: node.ID, clusterID: clusterID})
	if err := a.failing("BeginReceive"); err != nil {
		return materialrelay.Recipient{}, err
	}
	return materialrelay.Recipient{PublicKey: []byte("one-time-public-key")}, nil
}

func (a *fakeAgent) Export(
	ctx context.Context,
	node db.Node,
	recipient materialrelay.Recipient,
	clusterID uuid.UUID,
) (materialrelay.Sealed, error) {
	a.calls = append(a.calls, agentCall{step: "Export", node: node.ID, clusterID: clusterID, recipient: recipient})
	if deadline, ok := ctx.Deadline(); ok {
		a.exportDeadlines = append(a.exportDeadlines, time.Until(deadline))
	}
	if err := a.failing("Export"); err != nil {
		return materialrelay.Sealed{}, err
	}
	if err := a.exportFail[node.ID]; err != nil {
		return materialrelay.Sealed{}, err
	}
	return materialrelay.Sealed{Payload: []byte("sealed-from-" + node.Name)}, nil
}

func (a *fakeAgent) Install(_ context.Context, node db.Node, sealed materialrelay.Sealed, clusterID uuid.UUID) error {
	a.calls = append(a.calls, agentCall{step: "Install", node: node.ID, clusterID: clusterID, sealed: sealed})
	return a.failing("Install")
}

func (a *fakeAgent) steps() []string {
	steps := make([]string, 0, len(a.calls))
	for _, call := range a.calls {
		steps = append(steps, call.step)
	}
	return steps
}

type fakeNodes struct {
	nodes   []db.Node
	err     error
	filters []db.NodeFilters
}

func (f *fakeNodes) ListNodes(_ context.Context, filters db.NodeFilters) ([]db.Node, error) {
	f.filters = append(f.filters, filters)
	return f.nodes, f.err
}

// relayFixture is a relay cluster with a joined first control-plane node and
// a joining one.
type relayFixture struct {
	agent   *fakeAgent
	nodes   *fakeNodes
	cluster db.Cluster
	first   db.Node
	joiner  db.Node
}

func newRelayFixture(mode db.SharedMaterialMode) *relayFixture {
	cluster := db.Cluster{ID: uuid.New(), Name: "cluster", SharedMaterialMode: mode}
	f := &relayFixture{agent: &fakeAgent{fail: map[string]error{}}, cluster: cluster}
	f.first = db.Node{ID: uuid.New(), Name: "cp-0", IP: "10.0.0.10", ClusterID: cluster.ID, ControlPlane: true}
	f.first.Conditions.Joined.Status = db.ConditionStatusTrue
	f.joiner = db.Node{ID: uuid.New(), Name: "cp-1", IP: "10.0.0.11", ClusterID: cluster.ID, ControlPlane: true}
	f.nodes = &fakeNodes{nodes: []db.Node{f.first, f.joiner}}
	return f
}

func (f *relayFixture) relay() *materialrelay.Relay {
	return materialrelay.NewRelay(f.agent, f.nodes)
}

func TestUnit_UsesRelay(t *testing.T) {
	tests := map[db.SharedMaterialMode]bool{
		db.SharedMaterialModeSealed: true,
		db.SharedMaterialModeLegacy: false,
		"":                          true,
		"other":                     true,
	}
	for mode, want := range tests {
		t.Run(string(mode), func(t *testing.T) {
			require.Equal(t, want, materialrelay.UsesRelay(db.Cluster{SharedMaterialMode: mode}))
		})
	}
}

// Rows where Join refuses before any agent call: a legacy or unknown mode, a
// node of another cluster, and a worker node.
func TestUnit_RelayRefusesWithoutCallingAgent(t *testing.T) {
	type parameters struct {
		mode    db.SharedMaterialMode
		node    func(f *relayFixture) db.Node
		wantErr error
	}
	tests := map[string]parameters{
		"legacy": {mode: db.SharedMaterialModeLegacy, wantErr: materialrelay.ErrNotRelayCluster},
		"empty":  {mode: "", wantErr: materialrelay.ErrUnknownMode},
		"other":  {mode: "other", wantErr: materialrelay.ErrUnknownMode},
		"a node of another cluster": {
			mode: db.SharedMaterialModeSealed,
			node: func(*relayFixture) db.Node {
				return db.Node{ID: uuid.New(), Name: "cp-other", IP: "10.0.1.10", ClusterID: uuid.New(), ControlPlane: true}
			},
			wantErr: materialrelay.ErrNotClusterControlPlane,
		},
		"a worker node": {
			mode: db.SharedMaterialModeSealed,
			node: func(f *relayFixture) db.Node {
				return db.Node{ID: uuid.New(), Name: "worker-0", IP: "10.0.0.30", ClusterID: f.cluster.ID}
			},
			wantErr: materialrelay.ErrNotClusterControlPlane,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			f := newRelayFixture(params.mode)
			node := f.joiner
			if params.node != nil {
				node = params.node(f)
			}

			err := f.relay().Join(context.Background(), f.cluster, node)

			require.ErrorIs(t, err, params.wantErr)
			require.Empty(t, f.agent.calls)
		})
	}
}

// Join runs BeginReceive on the joiner, Export on the source and Install on
// the joiner, with the cluster's ID.
func TestUnit_RelayJoinDelivers(t *testing.T) {
	f := newRelayFixture(db.SharedMaterialModeSealed)

	require.NoError(t, f.relay().Join(context.Background(), f.cluster, f.joiner))

	require.Equal(t, []string{"BeginReceive", "Export", "Install"}, f.agent.steps())
	begin, export, install := f.agent.calls[0], f.agent.calls[1], f.agent.calls[2]
	require.Equal(t, f.joiner.ID, begin.node)
	require.Equal(t, f.first.ID, export.node)
	require.Equal(t, f.joiner.ID, install.node)

	for _, call := range f.agent.calls {
		require.Equal(t, f.cluster.ID, call.clusterID)
	}
	require.Equal(t, []byte("one-time-public-key"), export.recipient.PublicKey)
	require.Equal(t, []byte("sealed-from-cp-0"), install.sealed.Payload)
	require.Equal(t, []db.NodeFilters{{ClusterID: &f.cluster.ID, ControlPlane: ptr(true)}}, f.nodes.filters)
}

// A failed agent step ends the attempt with the agent's error, and the next
// attempt starts again from BeginReceive.
func TestUnit_RelayJoinAgentFailures(t *testing.T) {
	steps := []string{"BeginReceive", "Export", "Install"}
	for i, step := range steps {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			f := newRelayFixture(db.SharedMaterialModeSealed)
			f.agent.fail[step] = status.Error(codes.Unavailable, "agent failure")
			relay := f.relay()

			err := relay.Join(ctx, f.cluster, f.joiner)

			require.ErrorContains(t, err, "agent failure")
			require.Equal(t, steps[:i+1], f.agent.steps())

			f.agent.calls = nil
			require.NoError(t, relay.Join(ctx, f.cluster, f.joiner))
			require.Equal(t, steps, f.agent.steps())
		})
	}
}

func TestUnit_RelayJoinSourceSelection(t *testing.T) {
	type parameters struct {
		nodes      func(f *relayFixture) []db.Node
		wantSource func(f *relayFixture) uuid.UUID
	}
	joined := func(name string, mutate func(*db.Node)) db.Node {
		node := db.Node{ID: uuid.New(), Name: name, IP: "10.0.0.20", ControlPlane: true}
		node.Conditions.Joined.Status = db.ConditionStatusTrue
		if mutate != nil {
			mutate(&node)
		}
		return node
	}
	ready := func(n *db.Node) {
		n.Conditions.KubernetesReady.Status = db.ConditionStatusTrue
		n.Conditions.NodeAgentReady.Status = db.ConditionStatusTrue
	}
	deleting := joined("cp-deleting", func(n *db.Node) { n.Conditions.Deleting.Status = db.ConditionStatusTrue })
	deleteRequested := joined("cp-delete-requested", func(n *db.Node) { n.Conditions.DeleteRequested.Status = db.ConditionStatusTrue })
	notJoined := joined("cp-not-joined", func(n *db.Node) { n.Conditions.Joined.Status = db.ConditionStatusFalse })
	noAddress := joined("cp-no-address", func(n *db.Node) { n.IP = "" })
	eligible := joined("cp-eligible", ready)
	tests := map[string]parameters{
		"a ready node ahead of ineligible ones and one that isn't ready": {
			nodes: func(f *relayFixture) []db.Node {
				joinerJoined := f.joiner
				joinerJoined.Conditions.Joined.Status = db.ConditionStatusTrue
				return []db.Node{joinerJoined, deleting, deleteRequested, notJoined, noAddress, f.first, eligible}
			},
			wantSource: func(*relayFixture) uuid.UUID { return eligible.ID },
		},
		"only the joiner": {
			nodes: func(f *relayFixture) []db.Node {
				joinerJoined := f.joiner
				joinerJoined.Conditions.Joined.Status = db.ConditionStatusTrue
				return []db.Node{joinerJoined}
			},
		},
		"only nodes being deleted": {
			nodes: func(*relayFixture) []db.Node { return []db.Node{deleting, deleteRequested} },
		},
		"no node joined": {
			nodes: func(*relayFixture) []db.Node { return []db.Node{notJoined, noAddress} },
		},
		"no nodes": {
			nodes: func(*relayFixture) []db.Node { return nil },
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			f := newRelayFixture(db.SharedMaterialModeSealed)
			f.nodes.nodes = params.nodes(f)

			err := f.relay().Join(context.Background(), f.cluster, f.joiner)

			if params.wantSource == nil {
				require.ErrorIs(t, err, materialrelay.ErrNoSource)
				require.Empty(t, f.agent.calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, params.wantSource(f), f.agent.calls[1].node)
		})
	}
}

// sourcesFixture is a relay fixture with three sources: a ready one, a newer
// ready one, and an older one whose kubelet stopped reporting.
type sourcesFixture struct {
	*relayFixture
	ready, newer, notReady db.Node
}

func newSourcesFixture() sourcesFixture {
	f := newRelayFixture(db.SharedMaterialModeSealed)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	source := func(name string, createdAt time.Time, ready bool) db.Node {
		node := db.Node{ID: uuid.New(), Name: name, IP: "10.0.0.20", ClusterID: f.cluster.ID, ControlPlane: true, CreatedAt: createdAt}
		node.Conditions.Joined.Status = db.ConditionStatusTrue
		node.Conditions.NodeAgentReady.Status = db.ConditionStatusTrue
		node.Conditions.KubernetesReady.Status = db.ConditionStatusUnknown
		if ready {
			node.Conditions.KubernetesReady.Status = db.ConditionStatusTrue
		}
		return node
	}
	s := sourcesFixture{
		relayFixture: f,
		notReady:     source("cp-not-ready", created, false),
		ready:        source("cp-ready", created.Add(time.Hour), true),
		newer:        source("cp-newer", created.Add(2*time.Hour), true),
	}
	f.nodes.nodes = []db.Node{s.newer, s.notReady, f.joiner, s.ready}
	return s
}

func (s sourcesFixture) exportSources() []uuid.UUID {
	var sources []uuid.UUID
	for _, call := range s.agent.calls {
		if call.step == "Export" {
			sources = append(sources, call.node)
		}
	}
	return sources
}

// Join tries the sources in order, ready nodes first, and moves past a source
// that fails for any reason. Every Export uses the one key BeginReceive made.
func TestUnit_RelayJoinFallsBackToTheNextSource(t *testing.T) {
	tests := map[string]error{
		"unreachable":           status.Error(codes.Unavailable, "down"),
		"no relay":              status.Error(codes.Unimplemented, "unknown method"),
		"no marker":             status.Error(codes.FailedPrecondition, "the PKI directory is not this cluster's: no cluster claimed this node's PKI directory"),
		"refused":               status.Error(codes.PermissionDenied, "refused"),
		"internal":              status.Error(codes.Internal, "read failed"),
		"an error without code": errors.New("connection refused"),
	}
	for name, sourceErr := range tests {
		t.Run(name, func(t *testing.T) {
			f := newSourcesFixture()
			f.agent.exportFail = map[uuid.UUID]error{f.ready.ID: sourceErr}

			require.NoError(t, f.relay().Join(context.Background(), f.cluster, f.joiner))

			require.Equal(t, []string{"BeginReceive", "Export", "Export", "Install"}, f.agent.steps())
			require.Equal(t, []uuid.UUID{f.ready.ID, f.newer.ID}, f.exportSources())
			install := f.agent.calls[3]
			for _, call := range f.agent.calls {
				require.Equal(t, f.cluster.ID, call.clusterID)
			}
			require.Equal(t, []byte("one-time-public-key"), f.agent.calls[2].recipient.PublicKey)
			require.Equal(t, []byte("sealed-from-cp-newer"), install.sealed.Payload)
		})
	}
}

// When every source fails, Join returns every source's error and installs
// nothing.
func TestUnit_RelayJoinWhenEverySourceFails(t *testing.T) {
	f := newSourcesFixture()
	f.agent.exportFail = map[uuid.UUID]error{
		f.ready.ID:    status.Error(codes.FailedPrecondition, "ready has no marker"),
		f.newer.ID:    status.Error(codes.Unavailable, "newer is down"),
		f.notReady.ID: status.Error(codes.Internal, "not-ready failed"),
	}

	err := f.relay().Join(context.Background(), f.cluster, f.joiner)

	require.ErrorContains(t, err, "joining node cp-1")
	for _, want := range []string{"ready has no marker", "newer is down", "not-ready failed"} {
		require.ErrorContains(t, err, want)
	}
	require.Equal(t, []uuid.UUID{f.ready.ID, f.newer.ID, f.notReady.ID}, f.exportSources())
	require.NotContains(t, f.agent.steps(), "Install")
}

// The source order doesn't depend on the order ListNodes returns, so every
// attempt and every caller starts at the same source.
func TestUnit_RelayJoinSourceOrderIsDeterministic(t *testing.T) {
	f := newSourcesFixture()
	all := f.nodes.nodes
	for i := range all {
		rotated := append(append([]db.Node{}, all[i:]...), all[:i]...)
		f.nodes.nodes = rotated
		f.agent.calls = nil
		f.agent.exportFail = map[uuid.UUID]error{f.ready.ID: status.Error(codes.Unavailable, "down"), f.newer.ID: status.Error(codes.Unavailable, "down")}

		require.NoError(t, f.relay().Join(context.Background(), f.cluster, f.joiner))
		require.Equal(t, []uuid.UUID{f.ready.ID, f.newer.ID, f.notReady.ID}, f.exportSources())
	}
}

// Each Export gets its own deadline, so one hung source leaves time for the
// next.
func TestUnit_RelayJoinBoundsEachExport(t *testing.T) {
	f := newSourcesFixture()
	f.agent.exportFail = map[uuid.UUID]error{f.ready.ID: status.Error(codes.DeadlineExceeded, "hung")}

	require.NoError(t, f.relay().Join(context.Background(), f.cluster, f.joiner))

	require.Len(t, f.agent.exportDeadlines, 2)
	for _, remaining := range f.agent.exportDeadlines {
		require.Greater(t, remaining, 20*time.Second)
		require.LessOrEqual(t, remaining, 30*time.Second)
	}
}

// A canceled attempt doesn't move on to the next source.
func TestUnit_RelayJoinStopsWhenTheAttemptEnds(t *testing.T) {
	f := newSourcesFixture()
	ctx, cancel := context.WithCancel(context.Background())
	f.agent.exportFail = map[uuid.UUID]error{f.ready.ID: status.Error(codes.Unavailable, "down")}
	cancel()

	err := f.relay().Join(ctx, f.cluster, f.joiner)

	require.ErrorContains(t, err, "down")
	require.Equal(t, []uuid.UUID{f.ready.ID}, f.exportSources())
}

// A node lister's db.ErrNotFound comes back as it is, and no agent is called.
func TestUnit_RelayJoinOnADeletedCluster(t *testing.T) {
	f := newRelayFixture(db.SharedMaterialModeSealed)
	f.nodes.err = db.ErrNotFound

	err := f.relay().Join(context.Background(), f.cluster, f.joiner)

	require.ErrorIs(t, err, db.ErrNotFound)
	require.Empty(t, f.agent.calls)
}

func ptr[T any](v T) *T {
	return &v
}
