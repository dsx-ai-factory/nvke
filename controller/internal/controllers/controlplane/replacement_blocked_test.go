// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestControlPlaneReplacementBlocked(t *testing.T) {
	tests := []struct {
		name         string
		loadBalancer *db.LoadBalancer
		legacyVIP    string
		allowNoVIP   bool
		want         bool
	}{
		{name: "no endpoint", want: true},
		{name: "no endpoint with the development override", allowNoVIP: true},
		{name: "kubeVIP", loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "10.0.0.10"}}},
		{name: "kubeVIP whose address is not read from its source yet", loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}}}}},
		{name: "external", loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}}},
		{name: "firstMachineIP", loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}}, want: true},
		{name: "the deprecated column alone", legacyVIP: "10.0.0.10", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{LegacyControlPlaneVIP: tt.legacyVIP}
			cluster.ControlPlaneConfig.LoadBalancer = tt.loadBalancer
			r := &reconciler{cfg: config.Config{AllowControlPlaneWithoutVIP: tt.allowNoVIP}}

			assert.Equal(t, tt.want, r.controlPlaneReplacementBlocked(cluster))
		})
	}
}
