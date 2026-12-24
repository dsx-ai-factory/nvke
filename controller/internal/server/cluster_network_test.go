// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestResolveClusterNetwork(t *testing.T) {
	tests := []struct {
		name        string
		config      *api.ClusterNetworkCreateConfig
		wantPod     string
		wantService string
		wantError   string
	}{
		{
			name:        "defaults",
			wantPod:     defaultClusterPodCIDR,
			wantService: defaultClusterServiceCIDR,
		},
		{
			name: "canonicalizes host bits",
			config: &api.ClusterNetworkCreateConfig{
				PodCIDR:     "10.233.65.7/18",
				ServiceCIDR: "10.233.1.5/18",
			},
			wantPod:     "10.233.64.0/18",
			wantService: "10.233.0.0/18",
		},
		{
			name: "canonicalizes multiple pod CIDRs",
			config: &api.ClusterNetworkCreateConfig{
				PodCIDR:     "10.240.1.1/16, 10.241.1.1/16",
				ServiceCIDR: "10.120.0.0/16",
			},
			wantPod:     "10.240.0.0/16,10.241.0.0/16",
			wantService: "10.120.0.0/16",
		},
		{
			name: "defaults an omitted field",
			config: &api.ClusterNetworkCreateConfig{
				ServiceCIDR: "172.20.0.0/16",
			},
			wantPod:     defaultClusterPodCIDR,
			wantService: "172.20.0.0/16",
		},
		{
			name:      "rejects malformed CIDR",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "not-a-cidr"},
			wantError: "not a valid CIDR",
		},
		{
			name:      "rejects empty pod CIDR list entries",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.240.0.0/16,"},
			wantError: "empty CIDR entry",
		},
		{
			name:      "rejects IPv6",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "fd00::/64"},
			wantError: "must be an IPv4 CIDR",
		},
		{
			name:      "rejects public address space",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "8.8.0.0/16"},
			wantError: "RFC 1918 private address space",
		},
		{
			name:      "rejects prefix not fully contained in private address space",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "192.168.0.0/15"},
			wantError: "RFC 1918 private address space",
		},
		{
			name:      "rejects range larger than supported",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.0.0.0/8"},
			wantError: "prefix length between /12 and /23",
		},
		{
			name:      "rejects node-sized pod CIDR",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.240.0.0/24"},
			wantError: "prefix length between /12 and /23",
		},
		{
			name:      "rejects range smaller than supported",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.0.0.0/25"},
			wantError: "prefix length between /12 and /23",
		},
		{
			name:      "rejects OVN host subnet suffix",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.240.0.0/16/24"},
			wantError: "not a valid CIDR",
		},
		{
			name:      "rejects overlapping pod CIDRs",
			config:    &api.ClusterNetworkCreateConfig{PodCIDR: "10.240.0.0/16,10.240.128.0/17"},
			wantError: "overlaps",
		},
		{
			name: "accepts a /24 service CIDR",
			config: &api.ClusterNetworkCreateConfig{
				PodCIDR:     "10.240.0.0/23",
				ServiceCIDR: "10.120.0.0/24",
			},
			wantPod:     "10.240.0.0/23",
			wantService: "10.120.0.0/24",
		},
		{
			name: "rejects overlapping pod and service ranges",
			config: &api.ClusterNetworkCreateConfig{
				PodCIDR:     "10.233.0.0/16",
				ServiceCIDR: "10.233.0.0/18",
			},
			wantError: "must not overlap",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			network, err := resolveClusterNetwork(tt.config)
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPod, network.podCIDR)
			assert.Equal(t, tt.wantService, network.serviceCIDR.String())
		})
	}
}

func TestResolvedClusterNetworkValidateCNI(t *testing.T) {
	defaultNetwork, err := resolveClusterNetwork(nil)
	require.NoError(t, err)
	assert.NoError(t, defaultNetwork.validateCNI(db.CNICalico))

	customNetwork, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.240.0.0/16,10.241.0.0/16",
		ServiceCIDR: "10.120.0.0/16",
	})
	require.NoError(t, err)
	assert.NoError(t, customNetwork.validateCNI(db.CNIOvnKubernetes))
	require.ErrorContains(t, customNetwork.validateCNI(db.CNICalico), "custom pod or service CIDRs require")
}

func TestValidatePodCIDRCapacity(t *testing.T) {
	tests := []struct {
		name            string
		podCIDR         string
		desiredNodes    int
		configuredSurge int
		wantError       string
	}{
		{
			name:         "/24 has no scaling headroom",
			podCIDR:      "10.240.0.0/24",
			desiredNodes: 1,
			wantError:    "provides 1 /24 node blocks, but 2 are required",
		},
		{
			name:         "/23 supports one node and one spare",
			podCIDR:      "10.240.0.0/23",
			desiredNodes: 1,
		},
		{
			name:         "/22 supports three nodes and one spare",
			podCIDR:      "10.240.0.0/22",
			desiredNodes: 3,
		},
		{
			name:         "/22 rejects four nodes without headroom",
			podCIDR:      "10.240.0.0/22",
			desiredNodes: 4,
			wantError:    "provides 4 /24 node blocks, but 5 are required",
		},
		{
			name:            "/21 supports configured surge greater than minimum headroom",
			podCIDR:         "10.240.0.0/21",
			desiredNodes:    4,
			configuredSurge: 2,
		},
		{
			name:         "multiple ranges contribute to capacity",
			podCIDR:      "10.240.0.0/23,10.242.0.0/23",
			desiredNodes: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := strings.Split(tt.podCIDR, ",")
			prefixes := make([]netip.Prefix, 0, len(parts))
			for _, part := range parts {
				prefixes = append(prefixes, netip.MustParsePrefix(part))
			}
			err := validatePodCIDRCapacity(
				prefixes,
				tt.desiredNodes,
				tt.configuredSurge,
			)
			if tt.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestRequiredPodCIDRNodeBlocks(t *testing.T) {
	nodePools := []db.NodePool{
		{DesiredCount: 3, MaxSurge: 1},
		{DesiredCount: 1, MaxSurge: 0},
	}

	assert.Equal(t, 6, requiredPodCIDRNodeBlocks(nodePools, 1))
}

func TestPodCIDRNodePoolsWithClusterCP(t *testing.T) {
	nodePools := []db.NodePool{{DesiredCount: 3, MaxSurge: 1}}
	cluster := db.Cluster{ControlPlaneConfig: db.ControlPlaneConfig{DesiredCount: 3, MaxSurge: 1}}

	// A synthetic control-plane pool carries the cluster-level desired count
	// (MaxSurge stays zero because CP surge is supplied via clusterMaxSurge).
	augmented := podCIDRNodePoolsWithClusterCP(cluster, nodePools)
	assert.Len(t, augmented, len(nodePools)+1)
	cp := augmented[len(augmented)-1]
	assert.True(t, cp.ControlPlane)
	assert.Equal(t, 3, cp.DesiredCount)
	assert.Equal(t, 0, cp.MaxSurge)

	// 3 worker + 3 CP desired = 6 nodes; headroom = max(1, clusterMaxSurge=1 +
	// worker surge=1 + CP surge=0) = 2, so 8 blocks.
	assert.Equal(t, 8, requiredPodCIDRNodeBlocks(augmented, cluster.ControlPlaneConfig.MaxSurge))
}

func TestResolvedClusterNetworkValidateAPIEndpoint(t *testing.T) {
	network, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.232.64.0/18,10.233.64.0/18",
		ServiceCIDR: "10.233.0.0/18",
	})
	require.NoError(t, err)

	require.ErrorContains(t, network.validateAPIEndpoint("2001:db8::1", false), "IPv4")
	require.ErrorContains(t, network.validateAPIEndpoint("10.233.64.10", false), "control-plane endpoint")
	require.ErrorContains(t, network.validateAPIEndpoint("10.233.64.10", false), "network.podCIDR")
	require.ErrorContains(t, network.validateAPIEndpoint("10.233.0.10", false), "control-plane endpoint")
	require.ErrorContains(t, network.validateAPIEndpoint("10.233.0.10", false), "network.serviceCIDR")
	assert.NoError(t, network.validateAPIEndpoint("172.31.0.10", false))
}

func TestResolvedClusterNetworkValidateAPIEndpointDNSName(t *testing.T) {
	network, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.232.64.0/18",
		ServiceCIDR: "10.233.0.0/18",
	})
	require.NoError(t, err)

	tests := []struct {
		name         string
		endpoint     string
		allowDNSName bool
		want         string
	}{
		{name: "name allowed", endpoint: "api.lb.example.internal", allowDNSName: true},
		{name: "single-label name allowed", endpoint: "apiserver", allowDNSName: true},
		{name: "name not allowed", endpoint: "api.lb.example.internal", want: "invalid control-plane endpoint"},
		{name: "uppercase name", endpoint: "API.example.internal", allowDNSName: true, want: "must be an IPv4 address or a DNS name"},
		{name: "name with a port", endpoint: "api.example.internal:6443", allowDNSName: true, want: "must be an IPv4 address or a DNS name"},
		{name: "name with a scheme", endpoint: "https://api.example.internal", allowDNSName: true, want: "must be an IPv4 address or a DNS name"},
		{name: "mistyped address", endpoint: "10.0.0.300", allowDNSName: true, want: "not a valid IPv4 address or DNS name"},
		{name: "63-character label", endpoint: strings.Repeat("a", 63) + ".example.internal", allowDNSName: true},
		{name: "64-character label", endpoint: strings.Repeat("a", 64) + ".example.internal", allowDNSName: true, want: "must be no more than 63 characters"},
		{name: "localhost", endpoint: "localhost", allowDNSName: true, want: "localhost"},
		{name: "localhost subdomain", endpoint: "api.localhost", allowDNSName: true, want: "localhost"},
		{name: "address rules still apply", endpoint: "10.233.0.10", allowDNSName: true, want: "network.serviceCIDR"},
		{name: "IPv6 still rejected", endpoint: "2001:db8::1", allowDNSName: true, want: "IPv4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := network.validateAPIEndpoint(tt.endpoint, tt.allowDNSName)
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestPreflightCheckCreateClusterRequest_LoadBalancerAddress(t *testing.T) {
	tests := []struct {
		name      string
		lb        *api.LoadBalancer
		legacyVIP string
		want      string
	}{
		{name: "external inside the pod CIDR", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "10.232.64.10"}}, want: "network.podCIDR"},
		{name: "kubeVIP inside the service CIDR", lb: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "10.233.0.10"}}, want: "network.serviceCIDR"},
		{name: "external invalid name", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "lb_1.example.internal"}}, want: "DNS name"},
		{name: "external localhost", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "localhost"}}, want: "localhost"},
		{name: "kubeVIP name is not an address", lb: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "vip.example.internal"}}, want: "invalid control-plane endpoint"},
		{name: "controlPlaneVIP name is not an address", legacyVIP: "vip.example.internal", want: "invalid control-plane endpoint"},
		{name: "external loopback", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "127.0.0.1"}}, want: "routable unicast"},
		{name: "external unspecified", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "0.0.0.0"}}, want: "routable unicast"},
		{name: "external link-local", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "169.254.1.1"}}, want: "routable unicast"},
		{name: "external multicast", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "224.0.0.1"}}, want: "routable unicast"},
		{name: "external broadcast", lb: &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "255.255.255.255"}}, want: "routable unicast"},
		{name: "kubeVIP loopback", lb: &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "127.0.0.1"}}, want: "routable unicast"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := lbForgeRequest(tt.lb, tt.legacyVIP)
			req.Network = &api.ClusterNetworkCreateConfig{PodCIDR: "10.232.64.0/18", ServiceCIDR: "10.233.0.0/18"}

			svc := clusterService{}
			_, err := svc.preflightCheckCreateClusterRequest(context.Background(), req)

			var badRequest *badRequestError
			require.ErrorAs(t, err, &badRequest, "expected a 400")
			assert.Contains(t, err.Error(), "control-plane endpoint")
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
