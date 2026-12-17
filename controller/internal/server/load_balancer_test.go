// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestGetAPIEndpointFromCreateRequest(t *testing.T) {
	tests := []struct {
		name    string
		req     *api.CreateClusterRequest
		want    string
		wantErr string
	}{
		{
			name: "legacy controlPlaneVIP is trimmed",
			req:  lbRequest(nil, " 172.31.0.10 "),
			want: "172.31.0.10",
		},
		{
			name: "no endpoint",
			req:  lbRequest(nil, ""),
		},
		{
			name: "no controlPlaneConfig uses the legacy field",
			req:  &api.CreateClusterRequest{ControlPlaneVIP: "172.31.0.10"},
			want: "172.31.0.10",
		},
		{
			name: "external",
			req:  lbRequest(&api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "172.31.0.11"}}, ""),
			want: "172.31.0.11",
		},
		{
			name: "kubeVIP",
			req:  lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"}}, ""),
			want: "172.31.0.12",
		},
		{
			name: "firstMachineIP has no address",
			req:  lbRequest(&api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}}, ""),
		},
		{
			name: "external host is trimmed",
			req:  lbRequest(&api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: " 172.31.0.11 "}}, ""),
			want: "172.31.0.11",
		},
		{
			name: "kubeVIP vip is trimmed",
			req:  lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: " 172.31.0.12 "}}, ""),
			want: "172.31.0.12",
		},
		{
			name: "kubeVIP with a matching controlPlaneVIP",
			req:  lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.10"}}, "172.31.0.10"),
			want: "172.31.0.10",
		},
		{
			name: "external with a matching controlPlaneVIP",
			req:  lbRequest(&api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "172.31.0.11"}}, " 172.31.0.11 "),
			want: "172.31.0.11",
		},
		{
			name:    "empty loadBalancer",
			req:     lbRequest(&api.LoadBalancer{}, ""),
			wantErr: "exactly one of external, kubeVIP or firstMachineIP",
		},
		{
			name: "external and kubeVIP",
			req: lbRequest(&api.LoadBalancer{
				External: &api.ExternalLoadBalancer{Host: "172.31.0.11"},
				KubeVIP:  &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"},
			}, ""),
			wantErr: "exactly one",
		},
		{
			name: "all three options",
			req: lbRequest(&api.LoadBalancer{
				External:       &api.ExternalLoadBalancer{Host: "172.31.0.11"},
				KubeVIP:        &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"},
				FirstMachineIP: &api.FirstMachineIPLoadBalancer{},
			}, ""),
			wantErr: "exactly one",
		},
		{
			name:    "loadBalancer with a different controlPlaneVIP",
			req:     lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"}}, "172.31.0.10"),
			wantErr: `controlPlaneVIP "172.31.0.10" must equal the address in controlPlaneConfig.loadBalancer ("172.31.0.12")`,
		},
		{
			name:    "firstMachineIP with controlPlaneVIP",
			req:     lbRequest(&api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}}, "172.31.0.10"),
			wantErr: "controlPlaneVIP cannot be combined with controlPlaneConfig.loadBalancer.firstMachineIP",
		},
		{
			name:    "empty external host",
			req:     lbRequest(&api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: ""}}, ""),
			wantErr: "controlPlaneConfig.loadBalancer.external.host must not be empty",
		},
		{
			name: "kubeVIP vipFrom has no address yet",
			req:  lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}}}}, ""),
		},
		{
			name: "kubeVIP with both vip and vipFrom",
			req: lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{
				Vip:     "172.31.0.12",
				VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}},
			}}, ""),
			wantErr: "controlPlaneConfig.loadBalancer.kubeVIP must set exactly one of vip or vipFrom",
		},
		{
			name:    "kubeVIP vipFrom without a source",
			req:     lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{VipFrom: &api.KubeVIPSource{}}}, ""),
			wantErr: "controlPlaneConfig.loadBalancer.kubeVIP.vipFrom must set infraCluster",
		},
		{
			name:    "kubeVIP vipFrom with controlPlaneVIP",
			req:     lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}}}}, "172.31.0.10"),
			wantErr: "controlPlaneVIP cannot be combined with controlPlaneConfig.loadBalancer.kubeVIP.vipFrom",
		},
		{
			name:    "whitespace-only kubeVIP vip",
			req:     lbRequest(&api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "  "}}, ""),
			wantErr: "controlPlaneConfig.loadBalancer.kubeVIP.vip must not be empty",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getAPIEndpointFromCreateRequest(tt.req)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDBLoadBalancerFromAPI(t *testing.T) {
	tests := []struct {
		name string
		in   *api.LoadBalancer
		want *db.LoadBalancer
	}{
		{
			name: "nil",
			in:   nil,
			want: nil,
		},
		{
			name: "external, trimmed",
			in:   &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: " 172.31.0.11 "}},
			want: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "172.31.0.11"}},
		},
		{
			name: "kubeVIP",
			in:   &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"}},
			want: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.12"}},
		},
		{
			name: "kubeVIP vipFrom",
			in:   &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}}}},
			want: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}}}},
		},
		{
			name: "firstMachineIP",
			in:   &api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}},
			want: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dbLoadBalancerFromAPI(tt.in))
		})
	}
}

func TestAPILoadBalancerFromDB(t *testing.T) {
	tests := []struct {
		name string
		in   *db.LoadBalancer
		want *api.LoadBalancer
	}{
		{
			name: "nil",
			in:   nil,
			want: nil,
		},
		{
			name: "external",
			in:   &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "172.31.0.11"}},
			want: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "172.31.0.11"}},
		},
		{
			name: "kubeVIP",
			in:   &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.12"}},
			want: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.12"}},
		},
		{
			name: "kubeVIP vipFrom before the address is read",
			in:   &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}}}},
			want: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}}}},
		},
		{
			name: "kubeVIP vipFrom after the address is read",
			in: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{
				VIP:     "172.31.0.12",
				VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}},
			}},
			want: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{
				Vip:     "172.31.0.12",
				VipFrom: &api.KubeVIPSource{InfraCluster: api.InfraClusterVIPSource{}},
			}},
		},
		{
			name: "firstMachineIP",
			in:   &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}},
			want: &api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, apiLoadBalancerFromDB(tt.in))
		})
	}
}

func lbRequest(lb *api.LoadBalancer, legacyVIP string) *api.CreateClusterRequest {
	return &api.CreateClusterRequest{
		ControlPlaneVIP:    legacyVIP,
		ControlPlaneConfig: &api.CreateClusterControlPlaneConfig{DesiredCount: 1, LoadBalancer: lb},
	}
}
