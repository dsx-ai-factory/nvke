// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package db_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func validKarpenterProvider() db.KarpenterNodePoolProvider {
	return db.KarpenterNodePoolProvider{
		VpcID:          "vpc-1",
		SubnetID:       "subnet-1",
		InstanceTypeID: "it-1",
		Release:        "release-1",
		SSHKeyGroupIDs: []string{"a", "b"},
	}
}

func TestKarpenterNodePoolProviderValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*db.KarpenterNodePoolProvider)
		wantErr string
	}{
		{name: "valid", mutate: func(*db.KarpenterNodePoolProvider) {}},
		{name: "valid with ipxe", mutate: func(p *db.KarpenterNodePoolProvider) { p.IpxeScript = "#!ipxe" }},
		{name: "valid with os", mutate: func(p *db.KarpenterNodePoolProvider) { p.OperatingSystemID = "os-1" }},
		{name: "missing vpc", mutate: func(p *db.KarpenterNodePoolProvider) { p.VpcID = "" }, wantErr: "karpenter.vpcID is required"},
		{name: "missing subnet", mutate: func(p *db.KarpenterNodePoolProvider) { p.SubnetID = "" }, wantErr: "karpenter.subnetID is required"},
		{name: "missing instance type", mutate: func(p *db.KarpenterNodePoolProvider) { p.InstanceTypeID = "" }, wantErr: "karpenter.instanceTypeID is required"},
		{
			name: "ipxe and os are exclusive",
			mutate: func(p *db.KarpenterNodePoolProvider) {
				p.IpxeScript = "#!ipxe"
				p.OperatingSystemID = "os-1"
			},
			wantErr: "mutually exclusive",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := validKarpenterProvider()
			tc.mutate(&provider)
			err := provider.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestKarpenterNodePoolProviderEqual(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*db.KarpenterNodePoolProvider)
		equal  bool
	}{
		{name: "identical", mutate: func(*db.KarpenterNodePoolProvider) {}, equal: true},
		{name: "ssh key group order ignored", mutate: func(p *db.KarpenterNodePoolProvider) { p.SSHKeyGroupIDs = []string{"b", "a"} }, equal: true},
		{name: "ssh key group changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.SSHKeyGroupIDs = []string{"a"} }},
		{name: "vpc changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.VpcID = "other" }},
		{name: "subnet changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.SubnetID = "other" }},
		{name: "instance type changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.InstanceTypeID = "other" }},
		{name: "ipxe changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.IpxeScript = "x" }},
		{name: "os changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.OperatingSystemID = "x" }},
		{name: "node class changed", mutate: func(p *db.KarpenterNodePoolProvider) { p.NodeClassName = "x" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := validKarpenterProvider()
			tc.mutate(&changed)
			require.Equal(t, tc.equal, validKarpenterProvider().Equal(changed))
		})
	}
}

func TestKarpenterSettersKeepExactlyOnePayload(t *testing.T) {
	pool := db.NodePool{ID: uuid.New()}
	pool.SetNico(db.NicoNodePoolProvider{})
	pool.SetKarpenter(validKarpenterProvider())
	require.Nil(t, pool.Nico)
	require.Nil(t, pool.Capi)
	require.Nil(t, pool.LaunchLayer)
	require.NotNil(t, pool.Karpenter)
	providerType, err := pool.ResolveProviderType()
	require.NoError(t, err)
	require.Equal(t, db.ProviderTypeKarpenter, providerType)

	pool.SetNico(db.NicoNodePoolProvider{})
	require.Nil(t, pool.Karpenter)
	pool.SetKarpenter(validKarpenterProvider())
	pool.SetCapi(db.CAPINodePoolProvider{})
	require.Nil(t, pool.Karpenter)
	pool.SetKarpenter(validKarpenterProvider())
	pool.SetLaunchLayer(db.LaunchLayerNodePoolProvider{})
	require.Nil(t, pool.Karpenter)

	nodeSet := db.NodeSet{ID: uuid.New()}
	nodeSet.SetLaunchLayer(db.LaunchLayerNodePoolProvider{})
	nodeSet.SetKarpenter(validKarpenterProvider())
	require.Nil(t, nodeSet.LaunchLayer)
	providerType, err = nodeSet.ResolveProviderType()
	require.NoError(t, err)
	require.Equal(t, db.ProviderTypeKarpenter, providerType)
	nodeSet.SetNico(db.NicoNodePoolProvider{})
	require.Nil(t, nodeSet.Karpenter)
	nodeSet.SetKarpenter(validKarpenterProvider())
	nodeSet.SetCapi(db.CAPINodePoolProvider{})
	require.Nil(t, nodeSet.Karpenter)
	nodeSet.SetKarpenter(validKarpenterProvider())
	nodeSet.SetLaunchLayer(db.LaunchLayerNodePoolProvider{})
	require.Nil(t, nodeSet.Karpenter)
}

func TestKarpenterSetterClonesSlice(t *testing.T) {
	provider := validKarpenterProvider()
	pool := db.NodePool{}
	pool.SetKarpenter(provider)
	provider.SSHKeyGroupIDs[0] = "mutated"
	require.Equal(t, []string{"a", "b"}, pool.Karpenter.SSHKeyGroupIDs)
}

func TestNodePoolNeedsNewNodeSetForKarpenter(t *testing.T) {
	currentID := uuid.New()
	pool := db.NodePool{CurrentNodeSetID: &currentID, KubernetesVersion: "1.31.0", SystemReservedMemory: "16Gi"}
	pool.SetKarpenter(validKarpenterProvider())
	nodeSet := db.NodeSet{ID: currentID, KubernetesVersion: "1.31.0", SystemReservedMemory: "16Gi"}
	nodeSet.SetKarpenter(validKarpenterProvider())
	require.False(t, db.NodePoolNeedsNewNodeSet(pool, nodeSet))

	pool.Karpenter.InstanceTypeID = "it-2"
	require.True(t, db.NodePoolNeedsNewNodeSet(pool, nodeSet))

	pool.SetKarpenter(validKarpenterProvider())
	nodeSet.SetNico(db.NicoNodePoolProvider{})
	require.True(t, db.NodePoolNeedsNewNodeSet(pool, nodeSet))
}

func TestClusterResolveProviderTypeRejectsKarpenter(t *testing.T) {
	cluster := db.Cluster{ID: uuid.New(), ProviderType: db.ProviderTypeKarpenter}
	_, err := cluster.ResolveProviderType()
	require.ErrorContains(t, err, "unsupported provider type")
	require.NotContains(t, db.ClusterProviderTypes(), db.ProviderTypeKarpenter)
	require.Contains(t, db.NodePoolProviderTypes(), db.ProviderTypeKarpenter)
}
