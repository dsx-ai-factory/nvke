// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodeset_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/nodeset"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// setupProfilesDir creates a temp dir with a configProfiles entry so
// isConfigProfileDeprecated returns false for the test profile name.
func setupProfilesDir(t *testing.T, configProfile string) string {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "configProfiles", configProfile+".yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte(""), 0o644))
	return dir
}

func TestUnit_Reconcile(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clusterID := uuid.New()
	nodePoolID := uuid.New()
	nodeSetID := uuid.New()
	instanceTypeID := uuid.New()
	configProfile := "test-config-profile"

	baseNodePool := db.NodePool{
		ID:                    nodePoolID,
		ClusterID:             clusterID,
		NodeNamePrefix:        "w",
		CurrentNodeSetID:      &nodeSetID,
		AutoProvisionDisabled: false,
		Conditions:            db.NodePoolConditions{},
	}
	baseNodePool.SetNico(db.NicoNodePoolProvider{
		InstanceTypeID: instanceTypeID,
	})
	controlPlaneNodePool := baseNodePool
	controlPlaneNodePool.ControlPlane = true
	baseNodeSet := db.NodeSet{
		ID:           nodeSetID,
		NodePoolID:   nodePoolID,
		DesiredCount: 1,
	}
	type parameters struct {
		nodeSet db.NodeSet
		cfg     config.Config
		setup   func(*testutil.MockDB, *testutil.MockTx, db.NodeSet)
		verify  func(*testing.T, *testutil.MockDB, *testutil.MockTx)
	}

	tests := map[string]parameters{
		"skips control plane node set creation": {
			nodeSet: baseNodeSet,
			cfg:     config.Config{},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(controlPlaneNodePool, nil)
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "ListNodes", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "GetCluster", mock.Anything, clusterID)
				mockTx.AssertNotCalled(t, "ListClusterNodeNames", mock.Anything, clusterID)
				mockTx.AssertNotCalled(t, "CreateNode", mock.Anything, mock.Anything)
			},
		},
		"skips control plane node set deletion": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 0,
			},
			cfg: config.Config{},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(controlPlaneNodePool, nil)
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "ListNodes", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "CreateNode", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
			},
		},
		"skips missing node set": {
			nodeSet: db.NodeSet{ID: nodeSetID},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(db.NodeSet{}, db.ErrNotFound)
			},
			verify: func(t *testing.T, mockDB *testutil.MockDB, _ *testutil.MockTx) {
				t.Helper()

				mockDB.AssertNotCalled(t, "ListNodeSets", mock.Anything, mock.Anything)
			},
		},
		"pins the node set's node-agent token source on a new node": {
			nodeSet: func() db.NodeSet {
				nodeSet := baseNodeSet
				nodeSet.SetCapi(db.CAPINodePoolProvider{})
				nodeSet.NodeAgent = db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, "")
				return nodeSet
			}(),
			cfg: config.Config{
				NodeAgentExternalMTLSEnabled: true,
				NodeAgent:                    config.NodeAgentConfig{TLSJWT: config.TLSJWTConfig{Enabled: true}},
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				capiNodePool := baseNodePool
				capiNodePool.SetCapi(db.CAPINodePoolProvider{})
				capiNodePool.NodeAgent = db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, "")
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(capiNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{}, nil).Once()
				mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID, Name: "c", ProviderType: db.ProviderTypeCAPI}, nil).Once()
				mockTx.On("ListClusterNodeNames", mock.Anything, clusterID).Return([]string{}, nil).Once()
				mockTx.On("CreateNode", mock.Anything, mock.MatchedBy(func(node *db.Node) bool {
					return node.NodeAgentTokenSource() == db.NodeAgentTokenSourceMetadataService
				})).Return(db.Node{}, nil).Once()
			},
		},
		"a worker of an external-PKI cluster keeps a node-scoped agent identity": {
			nodeSet: func() db.NodeSet {
				nodeSet := baseNodeSet
				nodeSet.SetCapi(db.CAPINodePoolProvider{})
				return nodeSet
			}(),
			cfg: config.Config{SpiffeEnabled: true},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				capiNodePool := baseNodePool
				capiNodePool.SetCapi(db.CAPINodePoolProvider{})
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(capiNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{}, nil).Once()
				mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{
					ID: clusterID, Name: "c", ProviderType: db.ProviderTypeCAPI,
					ExternalPKI: &db.ClusterExternalPKI{VaultRole: "nvke-cluster-" + clusterID.String()},
				}, nil).Once()
				mockTx.On("ListClusterNodeNames", mock.Anything, clusterID).Return([]string{}, nil).Once()
				mockTx.On("CreateNode", mock.Anything, mock.MatchedBy(func(node *db.Node) bool {
					return !node.ControlPlane && !node.AgentIdentityClusterScoped
				})).Return(db.Node{}, nil).Once()
			},
		},
		"tears down unclaimed pending node when above desired count": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 0,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				pendingNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(false, "Provisioning workflow has not claimed node"),
					},
				}
				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID: &nodeSetID,
					Pending:   ptr.To(true),
					Deleting:  ptr.To(false),
				}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, pendingNode.ID).Return(pendingNode, nil).Twice()
				mockTx.On("GetNode", mock.Anything, pendingNode.ID).Return(pendingNode, nil).Twice()
				mockTx.On("UpdateNode", mock.Anything, mock.MatchedBy(func(n *db.Node) bool {
					return n.ID == pendingNode.ID && n.Conditions.Deleting.Status == db.ConditionStatusTrue
				})).Return(pendingNode, nil).Once()
				mockTx.On("CreateWorkflowOutboxEntry",
					mock.Anything,
					constants.TeardownNodeWorkflowType,
					constants.TeardownNodeWorkflowPrefix+pendingNode.ID.String(),
					nodes.TeardownNodeInput{
						NodeID: pendingNode.ID,
						Reason: "NodeSet scale-down of pending node",
					},
				).Return(db.WorkflowOutbox{}, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
			},
		},
		"tears down claimed unallocated pending node when above desired count": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 0,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				claimedNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(true, "Provisioning workflow claimed node"),
					},
				}

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{claimedNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID: &nodeSetID,
					Pending:   ptr.To(true),
					Deleting:  ptr.To(false),
				}).Return([]db.Node{claimedNode}, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, claimedNode.ID).Return(claimedNode, nil).Twice()
				mockTx.On("GetNode", mock.Anything, claimedNode.ID).Return(claimedNode, nil).Twice()
				mockTx.On("UpdateNode", mock.Anything, mock.MatchedBy(func(n *db.Node) bool {
					return n.ID == claimedNode.ID && n.Conditions.Deleting.Status == db.ConditionStatusTrue
				})).Return(claimedNode, nil).Once()
				mockTx.On("CreateWorkflowOutboxEntry",
					mock.Anything,
					constants.TeardownNodeWorkflowType,
					constants.TeardownNodeWorkflowPrefix+claimedNode.ID.String(),
					nodes.TeardownNodeInput{
						NodeID: claimedNode.ID,
						Reason: "NodeSet scale-down of pending node",
					},
				).Return(db.WorkflowOutbox{}, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
			},
		},
		"prefers unclaimed pending nodes before claimed when tearing down surplus": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 1,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				claimedNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(true, "Provisioning workflow claimed node"),
					},
				}
				unclaimedNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-1",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(false, "Provisioning workflow has not claimed node"),
					},
				}

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{claimedNode, unclaimedNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID: &nodeSetID,
					Pending:   ptr.To(true),
					Deleting:  ptr.To(false),
				}).Return([]db.Node{claimedNode, unclaimedNode}, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, unclaimedNode.ID).Return(unclaimedNode, nil).Twice()
				mockTx.On("GetNode", mock.Anything, unclaimedNode.ID).Return(unclaimedNode, nil).Twice()
				mockTx.On("UpdateNode", mock.Anything, mock.MatchedBy(func(n *db.Node) bool {
					return n.ID == unclaimedNode.ID && n.Conditions.Deleting.Status == db.ConditionStatusTrue
				})).Return(unclaimedNode, nil).Once()
				mockTx.On("CreateWorkflowOutboxEntry",
					mock.Anything,
					constants.TeardownNodeWorkflowType,
					constants.TeardownNodeWorkflowPrefix+unclaimedNode.ID.String(),
					nodes.TeardownNodeInput{
						NodeID: unclaimedNode.ID,
						Reason: "NodeSet scale-down of pending node",
					},
				).Return(db.WorkflowOutbox{}, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
			},
		},
		"excludes already deleting nodes from surplus calculation": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 1,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				deletingNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:  db.NewCondition(true, "Pending node provisioning"),
						Deleting: db.NewCondition(true, "Node deletion in progress"),
					},
				}
				pendingNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-1",
					Conditions: db.NodeConditions{
						Pending: db.NewCondition(true, "Pending node provisioning"),
					},
				}

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{deletingNode, pendingNode}, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "GetNodeForUpdate", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "CreateWorkflowOutboxEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			},
		},
		"skips pending node that started provisioning after stale list": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 0,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				pendingNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(true, "Provisioning workflow claimed node"),
					},
				}
				provisioningNode := pendingNode
				provisioningNode.IP = "10.0.0.10"
				provisioningNode.Conditions.Pending = db.NewCondition(false, "Provisioning started")
				provisioningNode.Conditions.Provisioning = db.NewCondition(true, "Provisioning node")

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID: &nodeSetID,
					Pending:   ptr.To(true),
					Deleting:  ptr.To(false),
				}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, pendingNode.ID).Return(provisioningNode, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "UpdateNode", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "CreateWorkflowOutboxEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			},
		},
		"skips pending node with allocated instance": {
			nodeSet: db.NodeSet{
				ID:           nodeSetID,
				NodePoolID:   nodePoolID,
				DesiredCount: 0,
			},
			setup: func(mockDB *testutil.MockDB, mockTx *testutil.MockTx, nodeSet db.NodeSet) {
				allocatedNode := db.Node{
					ID:        uuid.New(),
					ClusterID: clusterID,
					NodeSetID: nodeSetID,
					Name:      "w-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(true, "Provisioning workflow claimed node"),
					},
				}
				allocatedNode.SetNico(db.NicoNodeProvider{
					ForgeInstanceID: "inst-123",
				})

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{allocatedNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID: &nodeSetID,
					Pending:   ptr.To(true),
					Deleting:  ptr.To(false),
				}).Return([]db.Node{allocatedNode}, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, allocatedNode.ID).Return(allocatedNode, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "UpdateNode", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "CreateWorkflowOutboxEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockDB := &testutil.MockDB{}
			mockTx := &testutil.MockTx{}
			params.setup(mockDB, mockTx, params.nodeSet)
			params.cfg.ProfilesDir = setupProfilesDir(t, configProfile)
			controller := nodeset.NewController(params.cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

			result, err := controller.Reconcile(ctx, dbreconcile.NodeSetKey(params.nodeSet.ID))

			require.NoError(t, err)
			require.Zero(t, result)
			mockDB.AssertExpectations(t)
			mockTx.AssertExpectations(t)
			if params.verify != nil {
				params.verify(t, mockDB, mockTx)
			}
		})
	}
}
