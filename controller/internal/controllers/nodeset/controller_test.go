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
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/nodeset"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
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
		"deletes unclaimed pending node when above desired count": {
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
					Name:      "cp-0",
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
					NodeSetID:           &nodeSetID,
					Pending:             ptr.To(true),
					ProvisioningClaimed: ptr.To(false),
				}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("TryAcquireNodeProvisioningLock", mock.Anything, pendingNode.ID).Return(true, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, pendingNode.ID).Return(pendingNode, nil).Twice()
				mockTx.On("DeleteNode", mock.Anything, pendingNode.ID).Return(nil).Once()
			},
		},
		"skips pending node claimed after stale list": {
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
					Name:      "cp-0",
					Conditions: db.NodeConditions{
						Pending:             db.NewCondition(true, "Pending node provisioning"),
						ProvisioningClaimed: db.NewCondition(false, "Provisioning workflow has not claimed node"),
					},
				}
				claimedNode := pendingNode
				claimedNode.Conditions.ProvisioningClaimed = db.NewCondition(true, "Provisioning workflow claimed node")

				mockDB.MockTx = mockTx
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil)
				mockTx.On("GetNodePool", mock.Anything, nodePoolID).Return(baseNodePool, nil)
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &nodeSetID}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("ListNodes", mock.Anything, db.NodeFilters{
					NodeSetID:           &nodeSetID,
					Pending:             ptr.To(true),
					ProvisioningClaimed: ptr.To(false),
				}).Return([]db.Node{pendingNode}, nil).Once()
				mockTx.On("TryAcquireNodeProvisioningLock", mock.Anything, pendingNode.ID).Return(true, nil).Once()
				mockTx.On("GetNodeForUpdate", mock.Anything, pendingNode.ID).Return(claimedNode, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
			},
		},
		"does not request claimed pending nodes for surplus deletion": {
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
					Name:      "cp-0",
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
					NodeSetID:           &nodeSetID,
					Pending:             ptr.To(true),
					ProvisioningClaimed: ptr.To(false),
				}).Return([]db.Node{}, nil).Once()
			},
			verify: func(t *testing.T, _ *testutil.MockDB, mockTx *testutil.MockTx) {
				t.Helper()

				mockTx.AssertNotCalled(t, "TryAcquireNodeProvisioningLock", mock.Anything, mock.Anything)
				mockTx.AssertNotCalled(t, "DeleteNode", mock.Anything, mock.Anything)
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
