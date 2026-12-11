// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func validAPIKarpenter() *api.KarpenterNodePoolProvider {
	return &api.KarpenterNodePoolProvider{
		VpcID:          "vpc-1",
		SubnetID:       "subnet-1",
		InstanceTypeID: "it-1",
		Release:        "release-1",
		SSHKeyGroupIDs: []string{"ssh-1"},
		NodeClassName:  "default",
	}
}

func TestValidateCreateNodePoolRequest_Karpenter(t *testing.T) {
	cases := []struct {
		name    string
		cluster db.Cluster
		req     func() *api.CreateNodePoolRequest
		wantErr string
	}{
		{
			name:    "worker pool on a nico cluster",
			cluster: forgeCluster(),
			req:     func() *api.CreateNodePoolRequest { return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter()} },
		},
		{
			name:    "capi cluster",
			cluster: capiCluster(),
			req:     func() *api.CreateNodePoolRequest { return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter()} },
		},
		{
			name:    "launchlayer cluster",
			cluster: launchLayerCluster(),
			req:     func() *api.CreateNodePoolRequest { return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter()} },
			wantErr: "karpenter is only supported on a nico or infra cluster",
		},
		{
			name:    "control plane pool",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				return &api.CreateNodePoolRequest{ControlPlane: true, Karpenter: validAPIKarpenter()}
			},
			wantErr: "karpenter is not supported on a control plane node pool",
		},
		{
			name:    "with nico payload",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter(), Nico: &api.NicoNodePoolProvider{InstanceTypeID: uuid.New()}}
			},
			wantErr: "karpenter cannot be combined with nico, infra or launchLayer",
		},
		{
			name:    "with infra payload",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter(), Infra: &api.InfraNodePoolProvider{}}
			},
			wantErr: "karpenter cannot be combined with nico, infra or launchLayer",
		},
		{
			name:    "with launchLayer payload",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				return &api.CreateNodePoolRequest{Karpenter: validAPIKarpenter(), LaunchLayer: &api.LaunchLayerNodePoolProvider{InstanceType: "vm200"}}
			},
			wantErr: "karpenter cannot be combined with nico, infra or launchLayer",
		},
		{
			name:    "missing vpc",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				karpenter := validAPIKarpenter()
				karpenter.VpcID = ""
				return &api.CreateNodePoolRequest{Karpenter: karpenter}
			},
			wantErr: "karpenter.vpcID is required",
		},
		{
			name:    "ipxe and operating system",
			cluster: forgeCluster(),
			req: func() *api.CreateNodePoolRequest {
				karpenter := validAPIKarpenter()
				karpenter.IpxeScript = "#!ipxe"
				karpenter.OperatingSystemID = "os-1"
				return &api.CreateNodePoolRequest{Karpenter: karpenter}
			},
			wantErr: "mutually exclusive",
		},
	}
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req()
			req.Name = "worker"
			req.NodeNamePrefix = "worker"
			req.DesiredNodeCount = 1
			err := service.validateCreateNodePoolRequest(tc.cluster, req)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestKarpenterNodePoolMapping(t *testing.T) {
	nodePool, err := dbNodePoolFromAPI(&api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Karpenter:        validAPIKarpenter(),
	}, "1.31.0")
	require.NoError(t, err)
	require.Nil(t, nodePool.Nico)
	require.Nil(t, nodePool.Capi)
	require.Nil(t, nodePool.LaunchLayer)
	require.Equal(t, &db.KarpenterNodePoolProvider{
		VpcID:          "vpc-1",
		SubnetID:       "subnet-1",
		InstanceTypeID: "it-1",
		Release:        "release-1",
		SSHKeyGroupIDs: []string{"ssh-1"},
		NodeClassName:  "default",
	}, nodePool.Karpenter)

	response := apiNodePoolFromDB(&nodePool, db.NodePoolCounts{})
	require.Equal(t, validAPIKarpenter(), response.Karpenter)
	require.Nil(t, response.Nico)
}

func TestValidateUpdateNodePoolPayloadShape(t *testing.T) {
	karpenterPool := db.NodePool{}
	karpenterPool.SetKarpenter(db.KarpenterNodePoolProvider{})
	nicoPool := db.NodePool{}
	nicoPool.SetNico(db.NicoNodePoolProvider{})

	cases := []struct {
		name    string
		pool    db.NodePool
		req     *api.UpdateNodePoolRequest
		wantErr string
	}{
		{name: "nil request", pool: karpenterPool},
		{name: "karpenter pool empty update", pool: karpenterPool, req: &api.UpdateNodePoolRequest{}},
		{name: "karpenter pool karpenter update", pool: karpenterPool, req: &api.UpdateNodePoolRequest{Karpenter: &api.KarpenterNodePoolProviderUpdate{}}},
		{
			name:    "karpenter pool nico update",
			pool:    karpenterPool,
			req:     &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{}},
			wantErr: "not supported on a karpenter node pool",
		},
		{
			name:    "karpenter pool infra update",
			pool:    karpenterPool,
			req:     &api.UpdateNodePoolRequest{Infra: &api.InfraNodePoolProviderUpdate{}},
			wantErr: "not supported on a karpenter node pool",
		},
		{name: "nico pool nico update", pool: nicoPool, req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{}}},
		{
			name:    "nico pool karpenter update",
			pool:    nicoPool,
			req:     &api.UpdateNodePoolRequest{Karpenter: &api.KarpenterNodePoolProviderUpdate{}},
			wantErr: "karpenter is not supported on this node pool",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUpdateNodePoolPayloadShape(tc.pool, tc.req)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidateUpdatedNodePool_Karpenter(t *testing.T) {
	valid := func() *db.NodePool {
		nodePool := &db.NodePool{}
		nodePool.SetKarpenter(dbKarpenterNodePoolProviderFromAPI(*validAPIKarpenter()))
		return nodePool
	}
	invalid := func() *db.NodePool {
		nodePool := valid()
		nodePool.Karpenter.Release = ""
		return nodePool
	}

	tests := []struct {
		name     string
		cluster  db.Cluster
		nodePool *db.NodePool
		wantErr  string
	}{
		{name: "a karpenter pool on an infra cluster needs no infra payload", cluster: capiCluster(), nodePool: valid()},
		{name: "a karpenter pool on a nico cluster needs no nico payload", cluster: forgeCluster(), nodePool: valid()},
		{name: "an invalid karpenter payload is rejected", cluster: capiCluster(), nodePool: invalid(), wantErr: "karpenter.release is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUpdatedNodePool(tt.cluster, tt.nodePool)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
