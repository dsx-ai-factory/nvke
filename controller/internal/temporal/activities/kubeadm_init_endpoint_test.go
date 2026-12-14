// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestKubeadmInitControlPlaneEndpoint(t *testing.T) {
	const nodeIP = "192.0.2.10" // the initial node's IP in snapshotInitRecords

	tests := []struct {
		name         string
		legacyVIP    string
		loadBalancer *db.LoadBalancer
		wantEndpoint string
	}{
		{
			name:         "kubeVIP uses its VIP",
			loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "10.0.0.10"}},
			wantEndpoint: "10.0.0.10",
		},
		{
			name:         "external uses its host",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}},
			wantEndpoint: "10.0.0.20",
		},
		{
			name:         "firstMachineIP uses the node IP",
			loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}},
			wantEndpoint: nodeIP,
		},
		{
			name:         "no load balancer uses the node IP",
			wantEndpoint: nodeIP,
		},
		{
			name:         "the deprecated column alone uses the node IP",
			legacyVIP:    "10.0.0.99",
			wantEndpoint: nodeIP,
		},
		{
			name:         "the stored load balancer wins over a different column",
			legacyVIP:    "10.0.0.99",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}},
			wantEndpoint: "10.0.0.20",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.LegacyControlPlaneVIP = tt.legacyVIP
			cluster.ControlPlaneConfig.LoadBalancer = tt.loadBalancer
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			input := KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}
			require.NoError(t, executeSnapshotInit(t, a, input))

			req := requireSingleInitRequest(t, agent)
			assert.Equal(t, tt.wantEndpoint, req.GetControlPlaneEndpoint())
		})
	}
}
