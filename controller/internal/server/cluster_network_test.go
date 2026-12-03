// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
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

func TestResolvedClusterNetworkValidateControlPlaneVIP(t *testing.T) {
	network, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.232.64.0/18,10.233.64.0/18",
		ServiceCIDR: "10.233.0.0/18",
	})
	require.NoError(t, err)

	require.ErrorContains(t, network.validateControlPlaneVIP("2001:db8::1"), "IPv4")
	require.ErrorContains(t, network.validateControlPlaneVIP("10.233.64.10"), "controlPlaneVIP")
	require.ErrorContains(t, network.validateControlPlaneVIP("10.233.64.10"), "network.podCIDR")
	require.ErrorContains(t, network.validateControlPlaneVIP("10.233.0.10"), "controlPlaneVIP")
	require.ErrorContains(t, network.validateControlPlaneVIP("10.233.0.10"), "network.serviceCIDR")
	assert.NoError(t, network.validateControlPlaneVIP("172.31.0.10"))
}

// externalEndpoint builds a controlPlaneEndpoint of the type External. A port
// of 0 leaves the port out of the request.
func externalEndpoint(host string, port int) *api.ControlPlaneEndpointCreateConfig {
	external := &api.ExternalControlPlaneEndpoint{Host: host}
	if port != 0 {
		external.Port = &port
	}
	return &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeExternal, External: external}
}

func TestResolvedClusterNetworkValidateControlPlaneEndpoint(t *testing.T) {
	network, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.232.64.0/18,10.233.64.0/18",
		ServiceCIDR: "10.233.0.0/18",
	})
	require.NoError(t, err)

	// Four labels of 63, 63, 63 and 61 characters with three dots: 253 characters.
	longestName := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61)
	zero, negative, aboveRange := 0, -1, 65536

	tests := []struct {
		name     string
		endpoint *api.ControlPlaneEndpointCreateConfig
		// wantErr lists the parts the error must contain. Empty means valid.
		wantErr []string
	}{
		{name: "an IPv4 address without a port", endpoint: externalEndpoint("172.31.0.10", 0)},
		{name: "an IPv4 address with a port", endpoint: externalEndpoint("172.31.0.10", 6443)},
		{name: "a DNS name without a port", endpoint: externalEndpoint("api.tenant-a.example.internal", 0)},
		{name: "a DNS name with another port", endpoint: externalEndpoint("lb.example.com", 8443)},
		{name: "a single-label DNS name with the highest port", endpoint: externalEndpoint("api-1", 65535)},
		{name: "the lowest port", endpoint: externalEndpoint("lb.example.com", 1)},
		{name: "a DNS name of 253 characters", endpoint: externalEndpoint(longestName, 6443)},
		{name: "a DNS name with a label of 63 characters", endpoint: externalEndpoint(strings.Repeat("a", 63)+".example.com", 6443)},
		{name: "a DNS name is not checked against the CIDRs", endpoint: externalEndpoint("in-the-pod-cidr.example.com", 6443)},

		{name: "the type Infrastructure", endpoint: &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeInfrastructure}},
		{
			name: "the type Infrastructure with an external block",
			endpoint: &api.ControlPlaneEndpointCreateConfig{
				Type:     api.ControlPlaneEndpointTypeInfrastructure,
				External: &api.ExternalControlPlaneEndpoint{Host: "lb.example.com"},
			},
			wantErr: []string{"controlPlaneEndpoint.external is not allowed", `"Infrastructure"`},
		},
		{
			name:     "an unknown type",
			endpoint: &api.ControlPlaneEndpointCreateConfig{Type: "KubeVIP", External: &api.ExternalControlPlaneEndpoint{Host: "lb.example.com"}},
			wantErr:  []string{"controlPlaneEndpoint.type", `"KubeVIP"`, `must be "External" or "Infrastructure"`},
		},
		{
			name:     "no type",
			endpoint: &api.ControlPlaneEndpointCreateConfig{External: &api.ExternalControlPlaneEndpoint{Host: "lb.example.com"}},
			wantErr:  []string{"controlPlaneEndpoint.type", `must be "External" or "Infrastructure"`},
		},
		{
			name:     "the type External without the external block",
			endpoint: &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeExternal},
			wantErr:  []string{"controlPlaneEndpoint.external is required"},
		},

		{name: "port zero", endpoint: &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeExternal, External: &api.ExternalControlPlaneEndpoint{Host: "lb.example.com", Port: &zero}}, wantErr: []string{"controlPlaneEndpoint.external.port", "1 to 65535"}},
		{name: "a negative port", endpoint: externalEndpoint("lb.example.com", negative), wantErr: []string{"controlPlaneEndpoint.external.port", "1 to 65535"}},
		{name: "a port above the range", endpoint: externalEndpoint("lb.example.com", aboveRange), wantErr: []string{"controlPlaneEndpoint.external.port", "1 to 65535"}},

		{name: "an IPv4 host inside a pod CIDR", endpoint: externalEndpoint("10.233.64.10", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "network.podCIDR"}},
		{name: "an IPv4 host inside the second pod CIDR", endpoint: externalEndpoint("10.232.64.10", 0), wantErr: []string{"controlPlaneEndpoint.external.host", "network.podCIDR"}},
		{name: "an IPv4 host inside the service CIDR", endpoint: externalEndpoint("10.233.0.10", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "network.serviceCIDR"}},
		{name: "a loopback address", endpoint: externalEndpoint("127.0.0.1", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "loopback"}},
		{name: "a link-local address", endpoint: externalEndpoint("169.254.10.10", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "link-local"}},
		{name: "a multicast address", endpoint: externalEndpoint("224.0.0.1", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "unicast"}},
		{name: "the unspecified address", endpoint: externalEndpoint("0.0.0.0", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "unicast"}},
		{name: "the broadcast address", endpoint: externalEndpoint("255.255.255.255", 6443), wantErr: []string{"controlPlaneEndpoint.external.host", "unicast"}},

		{name: "an empty host", endpoint: externalEndpoint("", 6443), wantErr: []string{"the host is empty"}},
		{name: "a port in the host", endpoint: externalEndpoint("lb.example.com:6443", 0), wantErr: []string{"IPv4 address or a DNS name", "controlPlaneEndpoint.external.port"}},
		{name: "an IPv6 address", endpoint: externalEndpoint("2001:db8::1", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "an IPv6 address in brackets", endpoint: externalEndpoint("[2001:db8::1]", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a URL", endpoint: externalEndpoint("https://lb.example.com", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "an IPv4 address with an octet out of range", endpoint: externalEndpoint("10.233.0.300", 6443), wantErr: []string{"not a valid IPv4 address"}},
		{name: "an IPv4 address with too few octets", endpoint: externalEndpoint("10.233", 0), wantErr: []string{"not a valid IPv4 address"}},
		{name: "an upper-case DNS name", endpoint: externalEndpoint("LB.example.com", 0), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a DNS name with an underscore", endpoint: externalEndpoint("lb_1.example.com", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a DNS name with a trailing dot", endpoint: externalEndpoint("lb.example.com.", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a wildcard DNS name", endpoint: externalEndpoint("*.example.com", 6443), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a DNS name of 254 characters", endpoint: externalEndpoint("a"+longestName, 6443), wantErr: []string{"IPv4 address or a DNS name", "253"}},
		{name: "a DNS name with a label of 64 characters", endpoint: externalEndpoint(strings.Repeat("a", 64)+".example.com", 6443), wantErr: []string{"IPv4 address or a DNS name", "at most 63 characters"}},
		{name: "a single-label DNS name of 64 characters", endpoint: externalEndpoint(strings.Repeat("a", 64), 0), wantErr: []string{"IPv4 address or a DNS name", "at most 63 characters"}},
		{name: "a DNS name with a last label of 64 characters", endpoint: externalEndpoint("lb."+strings.Repeat("a", 64), 0), wantErr: []string{"IPv4 address or a DNS name", "at most 63 characters"}},
		{name: "a space before the host", endpoint: externalEndpoint(" lb.example.com", 0), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a blank host", endpoint: externalEndpoint(" ", 0), wantErr: []string{"IPv4 address or a DNS name"}},
		{name: "a path after the host", endpoint: externalEndpoint("lb.example.com/api", 0), wantErr: []string{"IPv4 address or a DNS name"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := network.validateControlPlaneEndpoint(tt.endpoint)
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, part := range tt.wantErr {
				assert.ErrorContains(t, err, part)
			}
		})
	}
}

func TestValidateControlPlaneEndpointProvider(t *testing.T) {
	infrastructure := &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeInfrastructure}
	tests := []struct {
		name    string
		req     *api.CreateClusterRequest
		wantErr bool
	}{
		{name: "no endpoint", req: &api.CreateClusterRequest{}},
		{name: "an external endpoint without infra", req: &api.CreateClusterRequest{ControlPlaneEndpoint: externalEndpoint("lb.example.com", 6443)}},
		{name: "an infrastructure endpoint with infra", req: &api.CreateClusterRequest{ControlPlaneEndpoint: infrastructure, Infra: &api.InfraClusterProvider{}}},
		{name: "an infrastructure endpoint without infra", req: &api.CreateClusterRequest{ControlPlaneEndpoint: infrastructure}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateControlPlaneEndpointProvider(tt.req)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "generic Cluster API provider (infra)")
		})
	}
}

func TestExternalControlPlaneEndpointPort(t *testing.T) {
	assert.Equal(t, 6443, externalControlPlaneEndpointPort(externalEndpoint("lb.example.com", 0).External), "the default port")
	assert.Equal(t, 8443, externalControlPlaneEndpointPort(externalEndpoint("lb.example.com", 8443).External), "the port of the request")
}

func TestResolvedClusterNetworkValidateAPIServerEndpointFields(t *testing.T) {
	network, err := resolveClusterNetwork(&api.ClusterNetworkCreateConfig{
		PodCIDR:     "10.232.64.0/18,10.233.64.0/18",
		ServiceCIDR: "10.233.0.0/18",
	})
	require.NoError(t, err)

	tests := []struct {
		name                 string
		controlPlaneVIP      string
		controlPlaneEndpoint *api.ControlPlaneEndpointCreateConfig
		wantErr              string
	}{
		{name: "neither field"},
		{name: "a valid VIP", controlPlaneVIP: "172.31.0.10"},
		{name: "a valid endpoint", controlPlaneEndpoint: externalEndpoint("lb.example.com", 6443)},
		{name: "both fields", controlPlaneVIP: "172.31.0.10", controlPlaneEndpoint: externalEndpoint("lb.example.com", 6443), wantErr: "mutually exclusive"},
		{name: "both fields with the same address", controlPlaneVIP: "172.31.0.10", controlPlaneEndpoint: externalEndpoint("172.31.0.10", 0), wantErr: "mutually exclusive"},
		{name: "a VIP and an endpoint object with no fields", controlPlaneVIP: "172.31.0.10", controlPlaneEndpoint: &api.ControlPlaneEndpointCreateConfig{}, wantErr: "mutually exclusive"},
		{name: "an invalid VIP", controlPlaneVIP: "10.233.0.10", wantErr: "controlPlaneVIP"},
		{name: "an invalid endpoint", controlPlaneEndpoint: externalEndpoint("10.233.0.10", 6443), wantErr: "controlPlaneEndpoint.external.host"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := network.validateAPIServerEndpointFields(tt.controlPlaneVIP, tt.controlPlaneEndpoint)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestInfrastructureControlPlaneEndpointRow(t *testing.T) {
	var cluster db.Cluster
	setControlPlaneEndpointFromAPI(&cluster, &api.ControlPlaneEndpointCreateConfig{Type: api.ControlPlaneEndpointTypeInfrastructure})
	assert.Equal(t, db.ControlPlaneEndpointTypeInfrastructure, cluster.ControlPlaneEndpointType)
	assert.Empty(t, cluster.ControlPlaneEndpointHost)
	assert.Zero(t, cluster.ControlPlaneEndpointPort)
	assert.True(t, cluster.HasStableControlPlaneEndpoint())
	assert.True(t, cluster.IsLoadBalancedEndpoint())

	assert.Equal(t, &api.ControlPlaneEndpoint{Type: api.ControlPlaneEndpointTypeInfrastructure}, apiControlPlaneEndpointFromDB(&cluster))

	cluster.ControlPlaneEndpointHost = "lb.example.com"
	cluster.ControlPlaneEndpointPort = 6443
	assert.Equal(t, &api.ControlPlaneEndpoint{Type: api.ControlPlaneEndpointTypeInfrastructure, Host: "lb.example.com", Port: 6443},
		apiControlPlaneEndpointFromDB(&cluster))
}
