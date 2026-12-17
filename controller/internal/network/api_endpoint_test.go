// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package network_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/network"
)

func TestValidateAPIEndpoint(t *testing.T) {
	t.Parallel()
	podCIDRs := []netip.Prefix{netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("10.245.0.0/16")}
	serviceCIDR := netip.MustParsePrefix("10.96.0.0/12")

	tests := []struct {
		name     string
		endpoint string
		wantErr  string
	}{
		{name: "valid", endpoint: "10.0.0.5"},
		{name: "not an IP address", endpoint: "vip.example.com", wantErr: `invalid control-plane endpoint "vip.example.com": ParseAddr("vip.example.com"): unexpected character (at "vip.example.com")`},
		{name: "IPv6", endpoint: "fd00::5", wantErr: `invalid control-plane endpoint "fd00::5": must be an IPv4 address`},
		{name: "loopback", endpoint: "127.0.0.1", wantErr: `invalid control-plane endpoint "127.0.0.1": must be a routable unicast address`},
		{name: "unspecified", endpoint: "0.0.0.0", wantErr: `invalid control-plane endpoint "0.0.0.0": must be a routable unicast address`},
		{name: "link-local", endpoint: "169.254.0.5", wantErr: `invalid control-plane endpoint "169.254.0.5": must be a routable unicast address`},
		{name: "multicast", endpoint: "224.0.0.5", wantErr: `invalid control-plane endpoint "224.0.0.5": must be a routable unicast address`},
		{name: "broadcast", endpoint: "255.255.255.255", wantErr: `invalid control-plane endpoint "255.255.255.255": must be a routable unicast address`},
		{name: "in the first pod CIDR", endpoint: "10.244.0.5", wantErr: `control-plane endpoint "10.244.0.5" overlaps network.podCIDR "10.244.0.0/16"`},
		{name: "in the second pod CIDR", endpoint: "10.245.0.5", wantErr: `control-plane endpoint "10.245.0.5" overlaps network.podCIDR "10.245.0.0/16"`},
		{name: "in the service CIDR", endpoint: "10.96.0.10", wantErr: `control-plane endpoint "10.96.0.10" overlaps network.serviceCIDR "10.96.0.0/12"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := network.ValidateAPIEndpoint(tt.endpoint, podCIDRs, serviceCIDR)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestValidateAPIEndpointForCluster(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		cluster  db.Cluster
		endpoint string
		wantErr  string
	}{
		{name: "valid", cluster: db.Cluster{PodCIDR: "10.244.0.0/16,10.245.0.0/16", ServiceCIDR: "10.96.0.0/12"}, endpoint: "10.0.0.5"},
		{
			name:     "in the second pod CIDR",
			cluster:  db.Cluster{PodCIDR: "10.244.0.0/16, 10.245.0.0/16", ServiceCIDR: "10.96.0.0/12"},
			endpoint: "10.245.0.5",
			wantErr:  `control-plane endpoint "10.245.0.5" overlaps network.podCIDR "10.245.0.0/16"`,
		},
		{
			name:     "in the service CIDR",
			cluster:  db.Cluster{PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
			endpoint: "10.96.0.10",
			wantErr:  `control-plane endpoint "10.96.0.10" overlaps network.serviceCIDR "10.96.0.0/12"`,
		},
		{
			name:     "invalid pod CIDR",
			cluster:  db.Cluster{PodCIDR: "not-a-cidr", ServiceCIDR: "10.96.0.0/12"},
			endpoint: "10.0.0.5",
			wantErr:  `parsing the cluster's pod CIDR "not-a-cidr": netip.ParsePrefix("not-a-cidr"): no '/'`,
		},
		{
			name:     "invalid service CIDR",
			cluster:  db.Cluster{PodCIDR: "10.244.0.0/16", ServiceCIDR: ""},
			endpoint: "10.0.0.5",
			wantErr:  `parsing the cluster's service CIDR "": netip.ParsePrefix(""): no '/'`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := network.ValidateAPIEndpointForCluster(tt.cluster, tt.endpoint)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}
