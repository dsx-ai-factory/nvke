// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func karpenterNodePool(clusterID uuid.UUID, nodeClassName string) db.NodePool {
	return db.NodePool{
		ID:        uuid.New(),
		ClusterID: clusterID,
		Karpenter: &db.KarpenterNodePoolProvider{NodeClassName: nodeClassName},
	}
}

func nodeClassObject(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "karpenter.nico.nvidia.com", Version: "v1", Kind: "NicoNodeClass"})
	obj.SetName(name)
	return obj
}

func nodeClassExists(t *testing.T, tenant client.Client, name string) bool {
	t.Helper()
	err := tenant.Get(context.Background(), client.ObjectKey{Name: name}, nodeClassObject(name))
	if err == nil {
		return true
	}
	require.True(t, apierrors.IsNotFound(err))
	return false
}

func TestDeleteNodePoolRemovesTheKarpenterNodeClass(t *testing.T) {
	cluster := db.Cluster{ID: uuid.New(), Name: "cluster-a"}
	pool := karpenterNodePool(cluster.ID, "gpu")

	tests := []struct {
		name      string
		others    []db.NodePool
		wantExist bool
	}{
		{name: "the class goes with its pool", wantExist: false},
		{name: "a class another pool names stays", others: []db.NodePool{karpenterNodePool(cluster.ID, "gpu")}, wantExist: true},
		{name: "a class another pool does not name goes", others: []db.NodePool{karpenterNodePool(cluster.ID, "cpu")}, wantExist: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := &testutil.MockDB{}
			database.On("GetNodePool", mock.Anything, pool.ID).Return(pool, nil)
			database.On("ListNodePools", mock.Anything, mock.Anything).Return(append([]db.NodePool{pool}, tt.others...), nil)
			database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil)
			database.On("DeleteNodePool", mock.Anything, pool.ID).Return(nil)
			tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(nodeClassObject("gpu")).Build()
			a := &Activities{db: database, tenantClientProvider: &fakeTenantClientProvider{tenantClient: tenant}}

			require.NoError(t, a.DeleteNodePool(context.Background(), pool.ID))

			require.Equal(t, tt.wantExist, nodeClassExists(t, tenant, "gpu"))
			database.AssertCalled(t, "DeleteNodePool", mock.Anything, pool.ID)
		})
	}
}

func TestDeleteNodePoolWithoutKarpenterLeavesTheTenantAlone(t *testing.T) {
	poolID := uuid.New()
	database := &testutil.MockDB{}
	database.On("GetNodePool", mock.Anything, poolID).Return(db.NodePool{ID: poolID}, nil)
	database.On("DeleteNodePool", mock.Anything, poolID).Return(nil)
	provider := &fakeTenantClientProvider{}
	a := &Activities{db: database, tenantClientProvider: provider}

	require.NoError(t, a.DeleteNodePool(context.Background(), poolID))

	require.Zero(t, provider.calls)
}

func TestDeleteNodePoolStillDeletesTheRowWhenTheTenantIsUnreachable(t *testing.T) {
	cluster := db.Cluster{ID: uuid.New(), Name: "cluster-a"}
	pool := karpenterNodePool(cluster.ID, "gpu")
	database := &testutil.MockDB{}
	database.On("GetNodePool", mock.Anything, pool.ID).Return(pool, nil)
	database.On("ListNodePools", mock.Anything, mock.Anything).Return([]db.NodePool{pool}, nil)
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil)
	database.On("DeleteNodePool", mock.Anything, pool.ID).Return(nil)
	a := &Activities{db: database, tenantClientProvider: &fakeTenantClientProvider{err: errors.New("tenant unreachable")}}

	require.NoError(t, a.DeleteNodePool(context.Background(), pool.ID))

	database.AssertCalled(t, "DeleteNodePool", mock.Anything, pool.ID)
}
