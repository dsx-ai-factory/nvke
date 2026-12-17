// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestControlPlaneEndpointGates(t *testing.T) {
	tests := []struct {
		name         string
		loadBalancer *db.LoadBalancer
		legacyVIP    string
		allowNoVIP   bool
		wantRejected bool
	}{
		{name: "no endpoint", wantRejected: true},
		{name: "no endpoint with the development override", allowNoVIP: true},
		{name: "kubeVIP", loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "10.0.0.10"}}},
		{name: "kubeVIP whose address is not read from its source yet", loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}}}}},
		{name: "external", loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}}},
		{name: "firstMachineIP", loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}}, wantRejected: true},
		{name: "the deprecated column alone", legacyVIP: "10.0.0.10", wantRejected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{LegacyControlPlaneVIP: tt.legacyVIP}
			cluster.ControlPlaneConfig.LoadBalancer = tt.loadBalancer
			svc := clusterService{allowControlPlaneWithoutVIP: tt.allowNoVIP}
			endpoint := cluster.ControlPlaneConfig.LoadBalancer.HasStableEndpoint()

			capacity := svc.validateControlPlaneCapacityChange(endpoint, 1, 3)
			upgrade := svc.validateControlPlaneUpgrade(endpoint)
			rollout := svc.validateControlPlaneRollout(endpoint, true)

			if tt.wantRejected {
				require.ErrorContains(t, capacity, "an API endpoint is required to increase desired control-plane capacity")
				require.ErrorContains(t, upgrade, "an API endpoint is required to upgrade the control plane")
				require.ErrorContains(t, rollout, "an API endpoint is required to replace control-plane nodes")
			} else {
				require.NoError(t, capacity)
				require.NoError(t, upgrade)
				require.NoError(t, rollout)
			}
			assert.NoError(t, svc.validateControlPlaneRollout(endpoint, false), "no rollout is never rejected")
			assert.NoError(t, svc.validateControlPlaneCapacityChange(endpoint, 3, 1), "scaling down is never rejected")
		})
	}
}
