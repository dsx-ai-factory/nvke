// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKubeletExtraArgs(t *testing.T) {
	tests := []struct {
		name       string
		providerID string
		want       map[string]string
	}{
		{
			name: "no provider ID keeps only node-ip",
			want: map[string]string{"node-ip": "192.168.1.10"},
		},
		{
			name:       "provider ID is passed to the kubelet",
			providerID: "docker:////worker-0",
			want:       map[string]string{"node-ip": "192.168.1.10", "provider-id": "docker:////worker-0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, kubeletExtraArgs("192.168.1.10", tt.providerID))
		})
	}
}

func TestRenderProviderID(t *testing.T) {
	const providerID = "docker:////worker-0"

	tests := []struct {
		name              string
		kubernetesVersion string
		providerID        string
		wantContains      string
	}{
		{
			name:              "v1beta3 renders provider-id",
			kubernetesVersion: "v1.30.14",
			providerID:        providerID,
			wantContains:      "provider-id: " + providerID,
		},
		{
			name:              "v1beta4 renders provider-id",
			kubernetesVersion: "v1.37.0",
			providerID:        providerID,
			wantContains:      "- name: provider-id\n    value: " + providerID,
		},
		{
			name:              "v1beta3 without provider ID renders no provider-id",
			kubernetesVersion: "v1.30.14",
		},
		{
			name:              "v1beta4 without provider ID renders no provider-id",
			kubernetesVersion: "v1.37.0",
		},
	}
	for _, tt := range tests {
		t.Run("init "+tt.name, func(t *testing.T) {
			cfg := validInitConfig()
			cfg.KubernetesVersion = tt.kubernetesVersion
			cfg.ProviderID = tt.providerID

			artifacts, err := cfg.Render()
			require.NoError(t, err)
			assertProviderIDRendered(t, string(artifacts.ConfigYAML), tt.wantContains)
		})
		for _, join := range []struct {
			name   string
			config func() *JoinConfig
		}{
			{name: "worker", config: validWorkerJoinConfig},
			{name: "control plane", config: validControlPlaneJoinConfig},
		} {
			t.Run(join.name+" join "+tt.name, func(t *testing.T) {
				cfg := join.config()
				cfg.KubernetesVersion = tt.kubernetesVersion
				cfg.ProviderID = tt.providerID

				artifacts, err := cfg.Render()
				require.NoError(t, err)
				assertProviderIDRendered(t, string(artifacts.ConfigYAML), tt.wantContains)
			})
		}
	}
}

func assertProviderIDRendered(t *testing.T, rendered, wantContains string) {
	t.Helper()
	if wantContains == "" {
		assert.NotContains(t, rendered, "provider-id")
		return
	}
	assert.Contains(t, rendered, wantContains)
}
