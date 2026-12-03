// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const relayWorkerJoinString = "kubeadm join 192.0.2.10:6443 --token example-token.REDACTED --discovery-token-ca-cert-hash sha256:REDACTED"

// relayJoinAgent is a node agent whose joins succeed at once. A mutex guards
// its records so joins can run concurrently. It counts legacy join-string
// requests, which upload certificates, and records the node each one asked.
type relayJoinAgent struct {
	*agenttest.FakeClient
	mu                sync.Mutex
	joinRequests      map[uuid.UUID]*nvkeproto.KubeadmJoinRequest
	legacyJoinCalls   int
	legacyJoinSources []uuid.UUID
	legacyJoinErr     error
}

func newRelayJoinAgent() *relayJoinAgent {
	agent := &relayJoinAgent{FakeClient: &agenttest.FakeClient{}, joinRequests: map[uuid.UUID]*nvkeproto.KubeadmJoinRequest{}}
	agent.GetKubeadmJoinCommandHook = func(db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
		return &nvkeproto.GetKubeadmJoinCommandResponse{JoinCommand: relayWorkerJoinString + "\n"}, nil
	}
	return agent
}

func (f *relayJoinAgent) GetKubeadmJoinCommand(ctx context.Context, node db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.FakeClient.GetKubeadmJoinCommand(ctx, node)
}

func (f *relayJoinAgent) UpdateAndFetchKubeAdmJoinStrings(
	_ context.Context,
	node db.Node,
	_ *nvkeproto.KubeadmJoinStringRequest,
) (*nvkeproto.KubeadmJoinStringResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.legacyJoinCalls++
	f.legacyJoinSources = append(f.legacyJoinSources, node.ID)
	if f.legacyJoinErr != nil {
		return nil, f.legacyJoinErr
	}
	return &nvkeproto.KubeadmJoinStringResponse{
		ControlplaneJoinString: relayWorkerJoinString + " --control-plane --certificate-key REDACTED",
		WorkerJoinString:       relayWorkerJoinString,
	}, nil
}

func (f *relayJoinAgent) SupportsKubeadmFiles(context.Context, db.Node) (bool, error) {
	return true, nil
}

func (f *relayJoinAgent) ExecuteKubeadmJoin(_ context.Context, node db.Node, req *nvkeproto.KubeadmJoinRequest) (*nvkeproto.KubeadmJoinStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joinRequests[node.ID] = req
	return &nvkeproto.KubeadmJoinStatusResponse{}, nil
}

func (f *relayJoinAgent) GetKubeadmStatus(context.Context, db.Node) (*nvkeproto.KubeadmStatusResponse, error) {
	return &nvkeproto.KubeadmStatusResponse{KubeadmPhase: kubeadmPhaseJoin, KubeadmStatus: kubeadmStatusReady}, nil
}

func (f *relayJoinAgent) joinRequest(t *testing.T, nodeID uuid.UUID) *nvkeproto.KubeadmJoinRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.joinRequests[nodeID]
	require.True(t, ok, "no join request for node %s", nodeID)
	return req
}

// relayJoinRecords are a cluster with a joined control-plane node, a joining
// control-plane node and a joining worker.
type relayJoinRecords struct {
	cluster      db.Cluster
	joined       db.Node
	controlPlane db.Node
	worker       db.Node
}

func newRelayJoinRecords(mode db.SharedMaterialMode) relayJoinRecords {
	cluster, controlPlane, joined, _, _ := snapshotJoinRecords()
	cluster.SharedMaterialMode = mode
	cluster.OIDCAuthEnabled = false
	worker := db.Node{
		ID:         uuid.New(),
		ClusterID:  cluster.ID,
		NodePoolID: uuid.New(),
		NodeSetID:  uuid.New(),
		Name:       "worker-0",
		IP:         "192.0.2.20",
	}
	return relayJoinRecords{cluster: cluster, joined: joined, controlPlane: controlPlane, worker: worker}
}

// database serves either join or both, in either order and at once. Only the
// control-plane join takes the mutation admission.
func (r relayJoinRecords) database() *testutil.MockDB {
	return r.databaseWithSources([]db.Node{r.joined})
}

// databaseWithSources is database with sources as the cluster's joined
// control-plane nodes.
func (r relayJoinRecords) databaseWithSources(sources []db.Node) *testutil.MockDB {
	database := &testutil.MockDB{MockTx: snapshotAdmissionTx(r.cluster, r.controlPlane)}
	database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
	database.On("GetCluster", mock.Anything, r.cluster.ID).Return(r.cluster, nil)
	database.On("ListNodes", mock.Anything, mock.Anything).Return(sources, nil)
	for _, node := range []db.Node{r.controlPlane, r.worker} {
		nodePool := db.NodePool{ID: node.NodePoolID, ClusterID: r.cluster.ID, ControlPlane: node.ControlPlane}
		database.On("GetNodeSet", mock.Anything, node.NodeSetID).Return(db.NodeSet{ID: node.NodeSetID, NodePoolID: node.NodePoolID}, nil).Maybe()
		database.On("GetNodePool", mock.Anything, node.NodePoolID).Return(nodePool, nil).Maybe()
	}
	return database
}

func (r relayJoinRecords) activities(t *testing.T, database *testutil.MockDB, agent *relayJoinAgent) *Activities {
	t.Helper()
	tenantClient := newKubeadmConfigTenantClient(t, snapshotKubeadmClusterConfiguration())
	require.NoError(t, tenantClient.Create(context.Background(), etcdMirrorPod(r.joined.Name,
		"--quota-backend-bytes="+kubeadmconfig.EtcdQuotaBackendBytes)))
	return &Activities{
		cfg:                  config.Config{NodeAgent: config.NodeAgentConfig{Port: "15005"}},
		db:                   database,
		nodeAgentClient:      agent,
		tenantClientProvider: &fakeTenantClientProvider{tenantClient: tenantClient},
	}
}

func executeKubeadmJoin(t *testing.T, a *Activities, node db.Node) error {
	t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a.kubeadmJoin)
	_, err := env.ExecuteActivity(a.kubeadmJoin, node)
	return err
}

// relayCapableAgent is an init agent whose node agent has the relay: it
// refuses an empty BeginSharedMaterialReceive with InvalidArgument.
func relayCapableAgent() *snapshotWiringAgent {
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
	agent.BeginSharedMaterialReceiveHook = func(db.Node, *nvkeproto.BeginSharedMaterialReceiveRequest) (*nvkeproto.BeginSharedMaterialReceiveResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "invalid shared material request: cluster_id is not a UUID")
	}
	return agent
}

// A relay init carries the cluster ID, which the node pins, and runs without
// --upload-certs. A legacy init carries neither.
func TestKubeadmInitRelaysSharedMaterialOnRelayClusters(t *testing.T) {
	tests := map[db.SharedMaterialMode]bool{
		db.SharedMaterialModeLegacy: false,
		db.SharedMaterialModeSealed: true,
	}
	for mode, want := range tests {
		t.Run(string(mode), func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.SharedMaterialMode = mode
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := relayCapableAgent()
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			require.NoError(t, executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}))

			req := requireSingleInitRequest(t, agent)
			assert.Equal(t, want, req.GetRelaySharedMaterial())
			wantClusterID := ""
			if want {
				wantClusterID = cluster.ID.String()
			}
			assert.Equal(t, wantClusterID, req.GetClusterId())
			database.AssertExpectations(t)
		})
	}
}

// Before a relay init, the controller checks that the init node's agent has
// the relay, with an empty BeginSharedMaterialReceive. An agent without it
// fails the init before kubeadm runs, and no retry helps. A legacy init makes
// no check.
func TestKubeadmInitChecksTheAgentHasTheRelay(t *testing.T) {
	type parameters struct {
		mode             db.SharedMaterialMode
		probeErr         error
		wantProbe        bool
		wantInit         bool
		wantNonRetryable string
		wantErr          string
	}
	tests := map[string]parameters{
		"an agent with the relay": {
			mode:      db.SharedMaterialModeSealed,
			probeErr:  status.Error(codes.InvalidArgument, "invalid shared material request: cluster_id is not a UUID"),
			wantProbe: true,
			wantInit:  true,
		},
		"an agent without the relay": {
			mode: db.SharedMaterialModeSealed,
			probeErr: fmt.Errorf("node agent on node cp-0 does not support BeginSharedMaterialReceive; upgrade the node agent before retrying: %w",
				status.Error(codes.Unimplemented, "unknown method BeginSharedMaterialReceive")),
			wantProbe:        true,
			wantNonRetryable: SharedMaterialRelayUnsupportedType,
			wantErr:          "the node agent on node cp-0 does not support the shared-material relay; upgrade it",
		},
		"an unreachable agent": {
			mode:      db.SharedMaterialModeSealed,
			probeErr:  status.Error(codes.Unavailable, "connection refused"),
			wantProbe: true,
			wantErr:   "failed to check shared-material relay support on node cp-0",
		},
		"legacy": {
			mode:     db.SharedMaterialModeLegacy,
			probeErr: status.Error(codes.Unimplemented, "unknown method BeginSharedMaterialReceive"),
			wantInit: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.SharedMaterialMode = params.mode
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := relayCapableAgent()
			var probes []*nvkeproto.BeginSharedMaterialReceiveRequest
			agent.BeginSharedMaterialReceiveHook = func(_ db.Node, req *nvkeproto.BeginSharedMaterialReceiveRequest) (*nvkeproto.BeginSharedMaterialReceiveResponse, error) {
				probes = append(probes, req)
				return nil, params.probeErr
			}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			err := executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID})

			if params.wantProbe {
				require.Len(t, probes, 1)
				assert.True(t, proto.Equal(&nvkeproto.BeginSharedMaterialReceiveRequest{}, probes[0]), "the probe request is empty")
				assert.Equal(t, []uuid.UUID{initialNode.ID}, agent.BeginSharedMaterialReceiveCalls)
			} else {
				assert.Empty(t, probes)
			}
			if params.wantInit {
				require.NoError(t, err)
				requireSingleInitRequest(t, agent)
				return
			}
			require.ErrorContains(t, err, params.wantErr)
			assert.Empty(t, agent.initRequests, "kubeadm init must not run")
			var appErr *temporal.ApplicationError
			require.ErrorAs(t, err, &appErr)
			if params.wantNonRetryable == "" {
				assert.False(t, appErr.NonRetryable())
				return
			}
			assert.True(t, appErr.NonRetryable())
			assert.Equal(t, params.wantNonRetryable, appErr.Type())
			assert.Equal(t, 1, strings.Count(err.Error(), "does not support"), "the error states the cause once: %v", err)
		})
	}
}

// A relay control-plane join takes the token-only join command and renders
// controlPlane from the node record, with no certificate key.
func TestRelayControlPlaneJoinRendersControlPlaneWithoutCertificateKey(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeSealed)
	agent := newRelayJoinAgent()
	database := records.database()
	a := records.activities(t, database, agent)

	require.NoError(t, executeKubeadmJoin(t, a, records.controlPlane))

	req := agent.joinRequest(t, records.controlPlane.ID)
	assert.Equal(t, relayWorkerJoinString, req.GetKubeadmJoinString())
	assert.Contains(t, req.GetJoinConfig(), "controlPlane:\n")
	assert.Contains(t, req.GetJoinConfig(), "advertiseAddress: "+records.controlPlane.IP+"\n")
	assert.NotContains(t, req.GetJoinConfig(), "certificateKey")
	assert.Equal(t, []uuid.UUID{records.joined.ID}, agent.GetKubeadmJoinCommandCalls)
	assert.Zero(t, agent.legacyJoinCalls)
	database.AssertExpectations(t)
}

// A legacy join keeps the join strings that carry the certificate key.
func TestLegacyJoinKeepsTheCertificateKey(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeLegacy)
	resetJoinStringCache(t)
	agent := newRelayJoinAgent()
	a := records.activities(t, records.database(), agent)

	require.NoError(t, executeKubeadmJoin(t, a, records.controlPlane))
	require.NoError(t, executeKubeadmJoin(t, a, records.worker))

	controlPlane := agent.joinRequest(t, records.controlPlane.ID)
	assert.Equal(t, relayWorkerJoinString+" --control-plane --certificate-key REDACTED", controlPlane.GetKubeadmJoinString())
	assert.Contains(t, controlPlane.GetJoinConfig(), "certificateKey: REDACTED\n")
	worker := agent.joinRequest(t, records.worker.ID)
	assert.Equal(t, relayWorkerJoinString, worker.GetKubeadmJoinString())
	assert.NotContains(t, worker.GetJoinConfig(), "controlPlane:")
	assert.Equal(t, 1, agent.legacyJoinCalls, "the cached join strings serve the second join")
	assert.Empty(t, agent.GetKubeadmJoinCommandCalls)
}

// A worker join and a control-plane join that run at once on a relay cluster
// both succeed, and neither uploads certificates.
func TestRelayWorkerAndControlPlaneJoinConcurrently(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeSealed)
	agent := newRelayJoinAgent()
	database := records.database()
	a := records.activities(t, database, agent)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, node := range []db.Node{records.worker, records.controlPlane} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = executeKubeadmJoin(t, a, node)
		}()
	}
	wg.Wait()

	require.NoError(t, errs[0], "worker join")
	require.NoError(t, errs[1], "control-plane join")
	assert.NotContains(t, agent.joinRequest(t, records.worker.ID).GetJoinConfig(), "controlPlane:")
	assert.Contains(t, agent.joinRequest(t, records.controlPlane.ID).GetJoinConfig(), "controlPlane:\n")
	assert.Len(t, agent.GetKubeadmJoinCommandCalls, 1, "the cached join command serves the second join")
	assert.Zero(t, agent.legacyJoinCalls)
	database.AssertExpectations(t)
}

// A relay join whose join-command request fails, as on an agent too old to
// have it, fails without falling back to join strings that upload certificates.
func TestRelayJoinCommandFailureNeverFallsBack(t *testing.T) {
	for _, node := range []string{"worker", "control-plane"} {
		t.Run(node, func(t *testing.T) {
			records := newRelayJoinRecords(db.SharedMaterialModeSealed)
			agent := newRelayJoinAgent()
			agent.GetKubeadmJoinCommandHook = func(db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
				return nil, status.Error(codes.Unimplemented, "unknown method GetKubeadmJoinCommand")
			}
			a := records.activities(t, records.database(), agent)
			joining := records.worker
			if node == "control-plane" {
				joining = records.controlPlane
			}

			err := executeKubeadmJoin(t, a, joining)

			require.ErrorContains(t, err, "unknown method GetKubeadmJoinCommand")
			assert.Equal(t, []uuid.UUID{records.joined.ID}, agent.GetKubeadmJoinCommandCalls)
			assert.Zero(t, agent.legacyJoinCalls)
			assert.Empty(t, agent.joinRequests)
		})
	}
}

// A relay join whose control-plane node prints no join command fails before
// any join, and the next join fetches the command again.
func TestRelayJoinWithAnEmptyJoinCommandFails(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeSealed)
	agent := newRelayJoinAgent()
	joinCommand := "\n"
	agent.GetKubeadmJoinCommandHook = func(db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
		return &nvkeproto.GetKubeadmJoinCommandResponse{JoinCommand: joinCommand}, nil
	}
	a := records.activities(t, records.database(), agent)

	err := executeKubeadmJoin(t, a, records.worker)

	require.ErrorContains(t, err, "agent returned empty kubeadm join string")
	assert.Empty(t, agent.joinRequests)

	joinCommand = relayWorkerJoinString + "\n"
	require.NoError(t, executeKubeadmJoin(t, a, records.worker))
	assert.Equal(t, relayWorkerJoinString, agent.joinRequest(t, records.worker.ID).GetKubeadmJoinString())
	assert.Len(t, agent.GetKubeadmJoinCommandCalls, 2, "the empty command is not cached")
}

// A legacy join whose join-string request fails sends no join.
func TestLegacyJoinStringsFailureFailsTheJoin(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeLegacy)
	resetJoinStringCache(t)
	agent := newRelayJoinAgent()
	agent.legacyJoinErr = status.Error(codes.Unavailable, "node agent unavailable")
	a := records.activities(t, records.database(), agent)

	err := executeKubeadmJoin(t, a, records.worker)

	require.ErrorContains(t, err, "node agent unavailable")
	assert.Empty(t, agent.joinRequests)
	assert.Empty(t, agent.GetKubeadmJoinCommandCalls)
}

// twoJoinSources returns the joined control-plane node, ready, and a newer
// ready one.
func (r relayJoinRecords) twoJoinSources() (db.Node, db.Node) {
	first := r.joined
	first.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first.Conditions.KubernetesReady.Status = db.ConditionStatusTrue
	first.Conditions.NodeAgentReady.Status = db.ConditionStatusTrue
	second := first
	second.ID = uuid.New()
	second.Name = "cp-2"
	second.IP = "192.0.2.12"
	second.CreatedAt = first.CreatedAt.Add(time.Hour)
	return first, second
}

// A relay join takes its join command from the next source while one is
// unreachable, times out or runs an agent without the relay, and stops at any
// other error.
func TestRelayJoinCommandFallBackToTheNextSource(t *testing.T) {
	type parameters struct {
		code         codes.Code
		wantFallback bool
	}
	tests := map[string]parameters{
		"Unavailable":        {code: codes.Unavailable, wantFallback: true},
		"DeadlineExceeded":   {code: codes.DeadlineExceeded, wantFallback: true},
		"Unimplemented":      {code: codes.Unimplemented, wantFallback: true},
		"FailedPrecondition": {code: codes.FailedPrecondition},
		"Internal":           {code: codes.Internal},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			records := newRelayJoinRecords(db.SharedMaterialModeSealed)
			first, second := records.twoJoinSources()
			agent := newRelayJoinAgent()
			agent.GetKubeadmJoinCommandHook = func(node db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
				if node.ID == first.ID {
					return nil, status.Error(params.code, "source failed on "+node.Name)
				}
				return &nvkeproto.GetKubeadmJoinCommandResponse{JoinCommand: relayWorkerJoinString}, nil
			}
			a := records.activities(t, records.databaseWithSources([]db.Node{second, first}), agent)

			err := executeKubeadmJoin(t, a, records.worker)

			if !params.wantFallback {
				require.ErrorContains(t, err, "source failed on cp-0")
				assert.Equal(t, []uuid.UUID{first.ID}, agent.GetKubeadmJoinCommandCalls)
				assert.Empty(t, agent.joinRequests)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []uuid.UUID{first.ID, second.ID}, agent.GetKubeadmJoinCommandCalls)
			assert.Equal(t, relayWorkerJoinString, agent.joinRequest(t, records.worker.ID).GetKubeadmJoinString())
		})
	}
}

// When every source is unreachable, the relay join fails with the last
// source's error.
func TestRelayJoinCommandWhenEverySourceIsUnreachable(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeSealed)
	first, second := records.twoJoinSources()
	agent := newRelayJoinAgent()
	agent.GetKubeadmJoinCommandHook = func(node db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
		return nil, status.Error(codes.Unavailable, "connection refused by "+node.Name)
	}
	a := records.activities(t, records.databaseWithSources([]db.Node{first, second}), agent)

	err := executeKubeadmJoin(t, a, records.worker)

	require.ErrorContains(t, err, "connection refused by cp-2")
	assert.Equal(t, []uuid.UUID{first.ID, second.ID}, agent.GetKubeadmJoinCommandCalls)
	assert.Empty(t, agent.joinRequests)
}

// A legacy join asks only the first source, in the relay's order, for its
// join strings, because each request uploads certificates.
func TestLegacyJoinStringsComeFromOneSource(t *testing.T) {
	records := newRelayJoinRecords(db.SharedMaterialModeLegacy)
	resetJoinStringCache(t)
	first, second := records.twoJoinSources()
	first.Conditions.KubernetesReady.Status = db.ConditionStatusFalse
	agent := newRelayJoinAgent()
	agent.legacyJoinErr = status.Error(codes.Unavailable, "node agent unavailable")
	a := records.activities(t, records.databaseWithSources([]db.Node{first, second}), agent)

	err := executeKubeadmJoin(t, a, records.worker)

	require.ErrorContains(t, err, "node agent unavailable")
	assert.Equal(t, []uuid.UUID{second.ID}, agent.legacyJoinSources, "the ready node, ahead of an older one that isn't")
	assert.Empty(t, agent.GetKubeadmJoinCommandCalls)
}
