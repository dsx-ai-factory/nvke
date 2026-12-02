// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

func TestUnit_KubeletAPIServerURL(t *testing.T) {
	tests := []struct {
		name    string
		cluster api.Cluster
		want    string
		wantErr string
	}{
		{
			name:    "a cluster with a VIP",
			cluster: api.Cluster{Name: "c", ControlPlaneVIP: ptr.To("172.18.255.10")},
			want:    "https://172.18.255.10:6443",
		},
		{
			name:    "a VIP with spaces around it",
			cluster: api.Cluster{Name: "c", ControlPlaneVIP: ptr.To(" 172.18.255.10\n")},
			want:    "https://172.18.255.10:6443",
		},
		{
			name:    "an IPv6 VIP",
			cluster: api.Cluster{Name: "c", ControlPlaneVIP: ptr.To("fd00::10")},
			want:    "https://[fd00::10]:6443",
		},
		{
			name: "a cluster with an endpoint and no VIP",
			cluster: api.Cluster{Name: "c", ControlPlaneEndpoint: &api.ControlPlaneEndpoint{
				Type: api.ControlPlaneEndpointTypeExternal, Host: "172.28.255.220", Port: 6443,
			}},
			want: "https://172.28.255.220:6443",
		},
		{
			name: "an endpoint with a name and another port",
			cluster: api.Cluster{Name: "c", ControlPlaneEndpoint: &api.ControlPlaneEndpoint{
				Type: api.ControlPlaneEndpointTypeExternal, Host: "api.example.com", Port: 443,
			}},
			want: "https://api.example.com:443",
		},
		{
			name: "an empty VIP and an endpoint",
			cluster: api.Cluster{Name: "c", ControlPlaneVIP: ptr.To(""), ControlPlaneEndpoint: &api.ControlPlaneEndpoint{
				Type: api.ControlPlaneEndpointTypeExternal, Host: "172.28.255.220", Port: 6443,
			}},
			want: "https://172.28.255.220:6443",
		},
		{
			name:    "neither a VIP nor an endpoint",
			cluster: api.Cluster{Name: "c"},
			wantErr: "cluster c reports no control-plane VIP and no control-plane endpoint",
		},
		{
			name:    "an empty VIP",
			cluster: api.Cluster{Name: "c", ControlPlaneVIP: ptr.To(" ")},
			wantErr: "cluster c reports no control-plane VIP and no control-plane endpoint",
		},
		{
			name: "an endpoint with no port",
			cluster: api.Cluster{Name: "c", ControlPlaneEndpoint: &api.ControlPlaneEndpoint{
				Type: api.ControlPlaneEndpointTypeExternal, Host: "172.28.255.220",
			}},
			wantErr: "cluster c reports no control-plane VIP and no control-plane endpoint",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := kubeletAPIServerURL(&tt.cluster)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
