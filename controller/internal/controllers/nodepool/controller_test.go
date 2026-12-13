// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodepool_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/nodepool"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestUnit_NewController(t *testing.T) {
	npc := nodepool.NewController(config.Config{}, slog.Default(), nil)
	assert.NotNil(t, npc)
}

// mustParse returns uuid.MustParse(s). Use for static UUIDs in tests.
func mustParse(s string) uuid.UUID {
	return uuid.MustParse(s)
}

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

func TestUnit_NodePoolControllerReconcile(t *testing.T) {
	ctx := context.Background()
	release := "test-os-profile"
	configProfile := "test-config-profile"

	t.Run("node_pool_not_found", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx
		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(db.NodePool{}, db.ErrNotFound)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("creates_node_set_when_none", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		clusterID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		subnetID := mustParse("550e8400-e29b-41d4-a716-446655440003")
		newNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440004")
		pool := db.NodePool{
			ID:           poolID,
			ClusterID:    clusterID,
			Name:         "worker",
			DesiredCount: 2,
			Conditions:   db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		newNodeSet := db.NodeSet{
			ID:                   newNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
		}
		newNodeSet.SetNico(nicoNodePoolProvider)
		poolWithCurrent := pool
		poolWithCurrent.CurrentNodeSetID = &newNodeSetID

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("CreateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			nico, err := ns.NicoProvider()
			return err == nil && ns.NodePoolID == poolID && nico.Release == release && nico.ConfigProfile == configProfile
		})).Return(newNodeSet, nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("UpdateNodePool", mock.Anything, mock.MatchedBy(func(np *db.NodePool) bool {
			return np.ID == poolID && np.CurrentNodeSetID != nil && *np.CurrentNodeSetID == newNodeSetID
		})).Return(poolWithCurrent, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.MatchedBy(func(f db.NodeSetFilters) bool {
			return f.NodePoolID != nil && *f.NodePoolID == poolID
		})).Return([]db.NodeSet{newNodeSet}, nil).Once()
		// ListNodes is only called for non-current node sets; with a single (current) set it is not called
		mockTx.On("GetNodeSet", mock.Anything, newNodeSetID).Return(newNodeSet, nil)
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == newNodeSetID && ns.DesiredCount == 2
		})).Return(newNodeSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("skips_when_auto_provision_disabled", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		pool := db.NodePool{
			ID:                    poolID,
			ClusterID:             mustParse("550e8400-e29b-41d4-a716-446655440002"),
			Name:                  "worker",
			AutoProvisionDisabled: true,
			Conditions:            db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
		})

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()
		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertNotCalled(t, "GetNodeSet", mock.Anything, mock.Anything)
		mockTx.AssertNotCalled(t, "CreateNodeSet", mock.Anything, mock.Anything)
	})

	t.Run("skips_when_pool_deleting", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		pool := db.NodePool{
			ID:        poolID,
			ClusterID: mustParse("550e8400-e29b-41d4-a716-446655440002"),
			Name:      "worker",
			Conditions: db.NodePoolConditions{
				Deleting: db.Condition{Status: db.ConditionStatusTrue},
			},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
		})

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()
		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertNotCalled(t, "GetNodeSet", mock.Anything, mock.Anything)
		mockTx.AssertNotCalled(t, "CreateNodeSet", mock.Anything, mock.Anything)
	})

	t.Run("no_new_node_set_when_config_unchanged", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		currentNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		subnetID := mustParse("550e8400-e29b-41d4-a716-446655440003")
		pool := db.NodePool{
			ID:                   poolID,
			ClusterID:            mustParse("550e8400-e29b-41d4-a716-446655440004"),
			Name:                 "worker",
			DesiredCount:         3,
			CurrentNodeSetID:     &currentNodeSetID,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
			Conditions:           db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		// Current NodeSet matches pool config exactly — no drift expected.
		currentNodeSet := db.NodeSet{
			ID:                   currentNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
		}
		currentNodeSet.SetNico(nicoNodePoolProvider)

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("GetNodeSet", mock.Anything, currentNodeSetID).Return(currentNodeSet, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{currentNodeSet}, nil).Once()
		// ListNodes is only called for non-current node sets; with a single (current) set it is not called
		updatedSet := currentNodeSet
		updatedSet.DesiredCount = 3
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == currentNodeSetID && ns.DesiredCount == 3
		})).Return(updatedSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
		mockTx.AssertNotCalled(t, "CreateNodeSet", mock.Anything, mock.Anything)
		mockTx.AssertNotCalled(t, "UpdateNodePool", mock.Anything, mock.Anything)
	})

	t.Run("creates_new_node_set_when_subnet_changed", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		oldNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		oldSubnet := mustParse("550e8400-e29b-41d4-a716-446655440003")
		newSubnet := mustParse("550e8400-e29b-41d4-a716-446655440004")
		newNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440005")
		pool := db.NodePool{
			ID:               poolID,
			ClusterID:        mustParse("550e8400-e29b-41d4-a716-446655440006"),
			Name:             "worker",
			DesiredCount:     2,
			CurrentNodeSetID: &oldNodeSetID,
			Conditions:       db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{newSubnet},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		// Old NodeSet has the previous subnet — this is what triggers drift.
		oldNodeSet := db.NodeSet{
			ID:                   oldNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
		}
		oldNodeSet.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{oldSubnet},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		// New NodeSet matches the pool's current Nico provider.
		newNodeSet := db.NodeSet{
			ID:                   newNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
		}
		newNodeSet.SetNico(nicoNodePoolProvider)
		poolWithNewCurrent := pool
		poolWithNewCurrent.CurrentNodeSetID = &newNodeSetID

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
		mockTx.On("CreateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			nico, err := ns.NicoProvider()
			return err == nil && ns.NodePoolID == poolID && len(nico.SubnetIDs) == 1 && nico.SubnetIDs[0] == newSubnet
		})).Return(newNodeSet, nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("UpdateNodePool", mock.Anything, mock.MatchedBy(func(np *db.NodePool) bool {
			return np.CurrentNodeSetID != nil && *np.CurrentNodeSetID == newNodeSetID
		})).Return(poolWithNewCurrent, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{oldNodeSet, newNodeSet}, nil).Once()
		mockTx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{}, nil)
		mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
		mockTx.On("DeleteNodeSet", mock.Anything, oldNodeSetID).Return(nil)
		updatedNewSet := newNodeSet
		updatedNewSet.DesiredCount = 2
		mockTx.On("GetNodeSet", mock.Anything, newNodeSetID).Return(newNodeSet, nil)
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == newNodeSetID && ns.DesiredCount == 2
		})).Return(updatedNewSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		mockDB.GetTx = func() db.Tx { return mockTx }
		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("creates_new_node_set_when_vpc_prefix_ids_changed", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		oldNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		oldVpcPrefix := mustParse("550e8400-e29b-41d4-a716-446655440003")
		newVpcPrefix := mustParse("550e8400-e29b-41d4-a716-446655440004")
		subnetID := mustParse("550e8400-e29b-41d4-a716-446655440005")
		newNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440006")
		pool := db.NodePool{
			ID:               poolID,
			ClusterID:        mustParse("550e8400-e29b-41d4-a716-446655440007"),
			Name:             "worker",
			DesiredCount:     2,
			CurrentNodeSetID: &oldNodeSetID,
			Conditions:       db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{newVpcPrefix},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		// Old NodeSet has the previous VPC prefix — this is what triggers drift.
		oldNodeSet := db.NodeSet{
			ID:                   oldNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
		}
		oldNodeSet.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{oldVpcPrefix},
		})
		// New NodeSet matches the pool's current Nico provider.
		newNodeSet := db.NodeSet{
			ID:                   newNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
		}
		newNodeSet.SetNico(nicoNodePoolProvider)
		poolWithNewCurrent := pool
		poolWithNewCurrent.CurrentNodeSetID = &newNodeSetID

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
		mockTx.On("CreateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			nico, err := ns.NicoProvider()
			return err == nil && ns.NodePoolID == poolID && len(nico.VpcPrefixIDs) == 1 && nico.VpcPrefixIDs[0] == newVpcPrefix
		})).Return(newNodeSet, nil)
		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("UpdateNodePool", mock.Anything, mock.MatchedBy(func(np *db.NodePool) bool {
			return np.CurrentNodeSetID != nil && *np.CurrentNodeSetID == newNodeSetID
		})).Return(poolWithNewCurrent, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{oldNodeSet, newNodeSet}, nil).Once()
		mockTx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{}, nil)
		mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
		mockTx.On("DeleteNodeSet", mock.Anything, oldNodeSetID).Return(nil)
		updatedNewSet := newNodeSet
		updatedNewSet.DesiredCount = 2
		mockTx.On("GetNodeSet", mock.Anything, newNodeSetID).Return(newNodeSet, nil)
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == newNodeSetID && ns.DesiredCount == 2
		})).Return(updatedNewSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("auto_deprecates_node_set_on_k8s_version_change", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		currentNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		oldNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440003")
		subnetID := mustParse("550e8400-e29b-41d4-a716-446655440004")
		pool := db.NodePool{
			ID:                   poolID,
			ClusterID:            mustParse("550e8400-e29b-41d4-a716-446655440005"),
			Name:                 "worker",
			DesiredCount:         2,
			CurrentNodeSetID:     &currentNodeSetID,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "v1.30.0",
			Conditions:           db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		// Both NodeSets share the same Nico config; only KubernetesVersion differs.
		currentNodeSet := db.NodeSet{
			ID:                   currentNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "v1.30.0",
		}
		currentNodeSet.SetNico(nicoNodePoolProvider)
		oldNodeSet := db.NodeSet{
			ID:                   oldNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         2,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "v1.29.0",
		}
		oldNodeSet.SetNico(nicoNodePoolProvider)
		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("GetNodeSet", mock.Anything, currentNodeSetID).Return(currentNodeSet, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{currentNodeSet, oldNodeSet}, nil).Once()
		mockTx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{}, nil)
		mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
		mockTx.On("DeleteNodeSet", mock.Anything, oldNodeSetID).Return(nil)
		updatedCurrentSet := currentNodeSet
		updatedCurrentSet.DesiredCount = 2
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == currentNodeSetID && ns.DesiredCount == 2
		})).Return(updatedCurrentSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})

	t.Run("desired_count_on_current_node_set", func(t *testing.T) {
		poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
		currentNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
		subnetID := mustParse("550e8400-e29b-41d4-a716-446655440003")
		pool := db.NodePool{
			ID:                   poolID,
			ClusterID:            mustParse("550e8400-e29b-41d4-a716-446655440004"),
			Name:                 "worker",
			DesiredCount:         5,
			CurrentNodeSetID:     &currentNodeSetID,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
			Conditions:           db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			Release:       release,
			ConfigProfile: configProfile,
			SubnetIDs:     []uuid.UUID{subnetID},
			VpcPrefixIDs:  []uuid.UUID{},
		})
		nicoNodePoolProvider, _ := pool.NicoProvider()
		// Current NodeSet matches pool config exactly — only DesiredCount needs updating.
		currentNodeSet := db.NodeSet{
			ID:                   currentNodeSetID,
			NodePoolID:           poolID,
			DesiredCount:         0,
			SystemReservedMemory: "16Gi",
			KubernetesVersion:    "",
		}
		currentNodeSet.SetNico(nicoNodePoolProvider)

		mockDB := &testutil.MockDB{}
		mockTx := &testutil.MockTx{}
		mockDB.MockTx = mockTx

		mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)

		mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()

		mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
		mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeNico}, nil)
		mockTx.On("GetNodeSet", mock.Anything, currentNodeSetID).Return(currentNodeSet, nil)
		mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{currentNodeSet}, nil).Once()
		// ListNodes is only called for non-current node sets; with a single (current) set it is not called
		updatedSet := currentNodeSet
		updatedSet.DesiredCount = 5
		mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
			return ns.ID == currentNodeSetID && ns.DesiredCount == 5
		})).Return(updatedSet, nil)

		profilesDir := setupProfilesDir(t, configProfile)
		cfg := config.Config{ProfilesDir: profilesDir}
		npc := nodepool.NewController(cfg, slog.Default(), dbwrapper.New(mockDB, slog.Default()))

		_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
		require.NoError(t, err)
		mockDB.AssertExpectations(t)
		mockTx.AssertExpectations(t)
	})
}

func TestUnit_NodePoolControllerReconcileCAPIInfraTemplateChange(t *testing.T) {
	ctx := context.Background()
	poolID := mustParse("550e8400-e29b-41d4-a716-446655440001")
	oldNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440002")
	newNodeSetID := mustParse("550e8400-e29b-41d4-a716-446655440003")
	oldTemplate := json.RawMessage(`{"kind":"OldMachineTemplate"}`)
	newTemplate := json.RawMessage(`{"kind":"NewMachineTemplate"}`)
	pool := db.NodePool{
		ID:               poolID,
		ClusterID:        mustParse("550e8400-e29b-41d4-a716-446655440004"),
		Name:             "worker",
		DesiredCount:     2,
		CurrentNodeSetID: &oldNodeSetID,
		Conditions:       db.NodePoolConditions{},
	}
	pool.SetCapi(db.CAPINodePoolProvider{
		InfraMachineTemplate:   newTemplate,
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
		PreKubeadmCommands:     []string{},
	})
	capiNodePoolProvider, err := pool.CAPIProvider()
	require.NoError(t, err)

	oldNodeSet := db.NodeSet{ID: oldNodeSetID, NodePoolID: poolID}
	oldNodeSet.SetCapi(db.CAPINodePoolProvider{
		InfraMachineTemplate:   oldTemplate,
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
		PreKubeadmCommands:     []string{},
	})
	newNodeSet := db.NodeSet{ID: newNodeSetID, NodePoolID: poolID}
	newNodeSet.SetCapi(capiNodePoolProvider)
	poolWithNewCurrent := pool
	poolWithNewCurrent.CurrentNodeSetID = &newNodeSetID

	mockDB := &testutil.MockDB{}
	mockTx := &testutil.MockTx{}
	mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
	mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Maybe()
	mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil)
	mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID, ProviderType: db.ProviderTypeCAPI}, nil)
	mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
	mockTx.On("CreateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
		capi, err := ns.CAPIProvider()
		return err == nil && ns.NodePoolID == poolID && string(capi.InfraMachineTemplate) == string(newTemplate)
	})).Return(newNodeSet, nil)
	mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil)
	mockTx.On("UpdateNodePool", mock.Anything, mock.MatchedBy(func(np *db.NodePool) bool {
		return np.CurrentNodeSetID != nil && *np.CurrentNodeSetID == newNodeSetID
	})).Return(poolWithNewCurrent, nil)
	mockTx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{oldNodeSet, newNodeSet}, nil).Once()
	mockTx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{}, nil)
	mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
	mockTx.On("DeleteNodeSet", mock.Anything, oldNodeSetID).Return(nil)
	updatedNewSet := newNodeSet
	updatedNewSet.DesiredCount = 2
	mockTx.On("GetNodeSet", mock.Anything, newNodeSetID).Return(newNodeSet, nil)
	mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
		return ns.ID == newNodeSetID && ns.DesiredCount == 2
	})).Return(updatedNewSet, nil)

	profilesDir := setupProfilesDir(t, "test-config-profile")
	npc := nodepool.NewController(config.Config{ProfilesDir: profilesDir}, slog.Default(), dbwrapper.New(mockDB, slog.Default()))
	mockDB.GetTx = func() db.Tx { return mockTx }

	_, err = npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
	require.NoError(t, err)
	mockDB.AssertExpectations(t)
	mockTx.AssertExpectations(t)
}

func TestUnit_NodePoolControllerControlPlaneSurgeRequiresVIP(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name            string
		controlPlaneVIP string
		loadBalancer    *db.LoadBalancer
		wantDesired     int
		allowWithoutVIP bool
	}{
		{name: "without VIP", wantDesired: 0},
		{name: "dev override without VIP", allowWithoutVIP: true, wantDesired: 1},
		{name: "with VIP", controlPlaneVIP: "172.31.0.10", wantDesired: 1},
		{name: "with a kubeVIP load balancer", loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.10"}}, wantDesired: 1},
		{name: "with an external endpoint", loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "172.31.0.11"}}, wantDesired: 1},
		{name: "with firstMachineIP", loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}}, wantDesired: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := uuid.New()
			poolID := uuid.New()
			currentNodeSetID := uuid.New()
			oldNodeSetID := uuid.New()
			pool := db.NodePool{
				ID:                poolID,
				ClusterID:         clusterID,
				ControlPlane:      true,
				DesiredCount:      1,
				MaxSurge:          1,
				CurrentNodeSetID:  &currentNodeSetID,
				KubernetesVersion: "1.31.0",
				Nico:              &db.NicoNodePoolProvider{},
			}
			currentNodeSet := db.NodeSet{
				ID:                currentNodeSetID,
				NodePoolID:        poolID,
				KubernetesVersion: pool.KubernetesVersion,
				Nico:              &db.NicoNodePoolProvider{},
			}
			oldNodeSet := db.NodeSet{
				ID:           oldNodeSetID,
				NodePoolID:   poolID,
				DesiredCount: 0,
				Nico:         &db.NicoNodePoolProvider{},
			}
			oldNode := db.Node{ID: uuid.New(), NodePoolID: poolID, NodeSetID: oldNodeSetID, ControlPlane: true}

			mockDB := &testutil.MockDB{}
			mockTx := &testutil.MockTx{}
			mockDB.MockTx = mockTx
			mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
			mockTx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil)
			clusterLock := mockTx.On("GetClusterForUpdate", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID}, nil).Once()
			mockTx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil).NotBefore(clusterLock)
			mockTx.On("GetNodeSet", mock.Anything, currentNodeSetID).Return(currentNodeSet, nil)
			mockTx.On("ListNodeSets", mock.Anything, db.NodeSetFilters{NodePoolID: &poolID}).Return([]db.NodeSet{currentNodeSet, oldNodeSet}, nil)
			mockTx.On("ListNodes", mock.Anything, db.NodeFilters{NodeSetID: &oldNodeSetID}).Return([]db.Node{oldNode}, nil)
			mockTx.On("GetNodeSet", mock.Anything, oldNodeSetID).Return(oldNodeSet, nil)
			mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(nodeSet *db.NodeSet) bool {
				return nodeSet.ID == oldNodeSetID && nodeSet.DesiredCount == 0
			})).Return(oldNodeSet, nil)
			controlPlaneConfig := testutil.KubeVIPControlPlaneConfig(tc.controlPlaneVIP)
			if tc.loadBalancer != nil {
				controlPlaneConfig.LoadBalancer = tc.loadBalancer
			}
			mockTx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{
				ID:                 clusterID,
				ControlPlaneConfig: controlPlaneConfig,
			}, nil)
			updatedCurrentNodeSet := currentNodeSet
			updatedCurrentNodeSet.DesiredCount = 1
			mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(nodeSet *db.NodeSet) bool {
				return nodeSet.ID == currentNodeSetID && nodeSet.DesiredCount == 1
			})).Return(updatedCurrentNodeSet, nil).Maybe()

			npc := nodepool.NewController(config.Config{AllowControlPlaneWithoutVIP: tc.allowWithoutVIP}, slog.Default(), dbwrapper.New(mockDB, slog.Default()))
			_, err := npc.Reconcile(ctx, dbreconcile.NodePoolKey(poolID))
			require.NoError(t, err)
			mockTx.AssertNumberOfCalls(t, "UpdateNodeSet", 1+tc.wantDesired)
			mockDB.AssertExpectations(t)
			mockTx.AssertExpectations(t)
		})
	}
}

func TestUnit_NodePoolControllerReplacementRequiresVIP(t *testing.T) {
	for _, provider := range []string{"nico", "capi"} {
		for _, tc := range []struct {
			name            string
			controlPlane    bool
			vip             string
			loadBalancer    *db.LoadBalancer
			bootstrap       bool
			unchanged       bool
			wantCreate      bool
			clusterError    error
			allowWithoutVIP bool
		}{
			{name: "control plane without VIP", controlPlane: true},
			{name: "dev override without VIP", controlPlane: true, allowWithoutVIP: true, wantCreate: true},
			{name: "control plane with whitespace VIP", controlPlane: true, vip: " \t\n"},
			{name: "control plane with VIP", controlPlane: true, vip: "172.31.0.10", wantCreate: true},
			{name: "control plane with a kubeVIP load balancer", controlPlane: true, loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.10"}}, wantCreate: true},
			{name: "control plane with an external endpoint", controlPlane: true, loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "172.31.0.11"}}, wantCreate: true},
			{name: "control plane with an infrastructure endpoint", controlPlane: true, loadBalancer: &db.LoadBalancer{Infrastructure: &db.InfrastructureLoadBalancer{}}, wantCreate: true},
			{name: "control plane with firstMachineIP", controlPlane: true, loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}}},
			{name: "first control plane without VIP", controlPlane: true, bootstrap: true, wantCreate: true},
			{name: "unchanged control plane without VIP", controlPlane: true, unchanged: true},
			{name: "worker without VIP", wantCreate: true},
			{name: "cluster lookup fails", controlPlane: true, clusterError: db.ErrNotFound},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				pool := db.NodePool{
					ID: uuid.New(), ClusterID: uuid.New(), ControlPlane: tc.controlPlane,
					DesiredCount: 1, MaxSurge: 1, KubernetesVersion: "1.31.0",
				}
				current := db.NodeSet{
					ID: uuid.New(), NodePoolID: pool.ID, DesiredCount: 2, KubernetesVersion: "1.30.0",
				}
				if tc.unchanged {
					current.KubernetesVersion = pool.KubernetesVersion
				}
				if provider == "nico" {
					pool.SetNico(db.NicoNodePoolProvider{Release: "test-os"})
					current.SetNico(db.NicoNodePoolProvider{Release: "test-os"})
				} else {
					pool.SetCapi(db.CAPINodePoolProvider{})
					current.SetCapi(db.CAPINodePoolProvider{})
				}
				if !tc.bootstrap {
					pool.CurrentNodeSetID = &current.ID
				}

				mockTx := &testutil.MockTx{}
				mockDB := &testutil.MockDB{MockTx: mockTx}
				mockDB.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
				mockTx.On("GetNodePool", mock.Anything, pool.ID).Return(pool, nil)
				if tc.controlPlane {
					mockTx.On("GetClusterForUpdate", mock.Anything, pool.ClusterID).Return(db.Cluster{ID: pool.ClusterID}, nil).Once()
				}
				mockTx.On("GetNodePoolForUpdate", mock.Anything, pool.ID).Return(pool, nil)
				clusterProviderType := db.ProviderTypeNico
				if provider == "capi" {
					clusterProviderType = db.ProviderTypeCAPI
				}
				controlPlaneConfig := testutil.KubeVIPControlPlaneConfig(tc.vip)
				if tc.loadBalancer != nil {
					controlPlaneConfig.LoadBalancer = tc.loadBalancer
				}
				mockTx.On("GetCluster", mock.Anything, pool.ClusterID).Return(db.Cluster{
					ID: pool.ClusterID, ProviderType: clusterProviderType, ControlPlaneConfig: controlPlaneConfig,
				}, tc.clusterError).Once()
				if !tc.bootstrap && tc.clusterError == nil {
					mockTx.On("GetNodeSet", mock.Anything, current.ID).Return(current, nil)
				}

				active := current
				if tc.wantCreate {
					active.ID = uuid.New()
					active.KubernetesVersion = pool.KubernetesVersion
					active.DesiredCount = 0
					mockTx.On("CreateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
						return ns.NodePoolID == pool.ID && ns.KubernetesVersion == pool.KubernetesVersion &&
							(ns.Nico != nil) == (provider == "nico") && (ns.Capi != nil) == (provider == "capi")
					})).Return(active, nil).Once()
					updatedPool := pool
					updatedPool.CurrentNodeSetID = &active.ID
					mockTx.On("UpdateNodePool", mock.Anything, mock.MatchedBy(func(np *db.NodePool) bool {
						return np.CurrentNodeSetID != nil && *np.CurrentNodeSetID == active.ID
					})).Return(updatedPool, nil).Once()
					mockTx.On("GetNodeSet", mock.Anything, active.ID).Return(active, nil)
				}
				if tc.clusterError == nil {
					mockTx.On("ListNodeSets", mock.Anything, db.NodeSetFilters{NodePoolID: &pool.ID}).
						Return([]db.NodeSet{active}, nil)
					updated := active
					updated.DesiredCount = pool.DesiredCount
					mockTx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(ns *db.NodeSet) bool {
						return ns.ID == active.ID && ns.DesiredCount == pool.DesiredCount &&
							ns.KubernetesVersion == active.KubernetesVersion
					})).Return(updated, nil).Once()
				}

				npc := nodepool.NewController(config.Config{AllowControlPlaneWithoutVIP: tc.allowWithoutVIP}, slog.Default(), dbwrapper.New(mockDB, slog.Default()))
				_, err := npc.Reconcile(context.Background(), dbreconcile.NodePoolKey(pool.ID))
				if tc.clusterError != nil {
					require.ErrorIs(t, err, tc.clusterError)
					mockTx.AssertNotCalled(t, "UpdateNodeSet", mock.Anything, mock.Anything)
				} else {
					require.NoError(t, err)
				}
				if !tc.wantCreate {
					mockTx.AssertNotCalled(t, "CreateNodeSet", mock.Anything, mock.Anything)
					mockTx.AssertNotCalled(t, "UpdateNodePool", mock.Anything, mock.Anything)
				}
				mockDB.AssertExpectations(t)
				mockTx.AssertExpectations(t)
			})
		}
	}
}

func TestControlPlaneNodePoolResumesDeferredDesiredCountAfterCredentialOperation(t *testing.T) {
	for _, owner := range []db.OperationType{db.OperationTypeEtcdKeyRotation, db.OperationTypeCertRenewal} {
		t.Run(string(owner), func(t *testing.T) {
			clusterID, poolID, setID := uuid.New(), uuid.New(), uuid.New()
			pool := db.NodePool{ID: poolID, ClusterID: clusterID, ControlPlane: true, DesiredCount: 1, CurrentNodeSetID: &setID}
			pool.SetNico(db.NicoNodePoolProvider{Release: "ubuntu", ConfigProfile: "default"})
			set := db.NodeSet{ID: setID, NodePoolID: poolID}
			set.SetNico(*pool.Nico)
			tx := &testutil.MockTx{}
			store := &testutil.MockDB{MockTx: tx}
			store.On("RunInTx", mock.Anything, mock.Anything).Return(nil)
			tx.On("GetNodePool", mock.Anything, poolID).Return(pool, nil).Twice()
			locked := db.Cluster{ID: clusterID, Conditions: db.ClusterConditions{UpdateInProgress: &db.UpdateInProgress{Type: owner}}}
			first := tx.On("GetClusterForUpdate", mock.Anything, clusterID).Return(locked, nil).Once()
			second := tx.On("GetClusterForUpdate", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID}, nil).NotBefore(first).Once()
			tx.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID, ProviderType: db.ProviderTypeNico}, nil).Once()
			tx.On("GetNodePoolForUpdate", mock.Anything, poolID).Return(pool, nil).NotBefore(second).Once()
			tx.On("GetNodeSet", mock.Anything, setID).Return(set, nil)
			tx.On("ListNodeSets", mock.Anything, mock.Anything).Return([]db.NodeSet{set}, nil).Once()
			tx.On("UpdateNodeSet", mock.Anything, mock.MatchedBy(func(updated *db.NodeSet) bool { return updated.DesiredCount == 1 })).Return(set, nil).Once()
			controller := nodepool.NewController(config.Config{}, slog.Default(), dbwrapper.New(store, slog.Default()))
			result, err := controller.Reconcile(t.Context(), dbreconcile.NodePoolKey(poolID))
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			tx.AssertNotCalled(t, "UpdateNodeSet", mock.Anything, mock.Anything)
			result, err = controller.Reconcile(t.Context(), dbreconcile.NodePoolKey(poolID))
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			tx.AssertExpectations(t)
		})
	}
}
