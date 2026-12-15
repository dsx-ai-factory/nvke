// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// validForgeControlPlaneConfig returns a minimal valid cluster-level control
// plane config for a Forge-backed cluster.
func validForgeControlPlaneConfig() *api.CreateClusterControlPlaneConfig {
	return &api.CreateClusterControlPlaneConfig{
		DesiredCount: 3,
		Nico: &api.NicoControlPlaneProviderCreate{
			InstanceTypePreference: []uuid.UUID{uuid.New()},
			Release:                "ubuntu",
			ConfigProfile:          "default",
		},
	}
}

func validForgeCreateClusterRequest() *api.CreateClusterRequest {
	return &api.CreateClusterRequest{
		Name: "runtime-dgxc-k8s-forge-cp",
		Nico: &api.NicoClusterProvider{
			OrgID:  "test-org",
			SiteID: uuid.New(),
			VpcID:  uuid.New(),
		},
		CniPlugin:                     "ovn-kubernetes",
		ControlPlaneKubernetesVersion: "1.29.0",
	}
}

// validForgeNodePoolCreateConfig returns a minimal valid embedded worker node
// pool for a Forge-backed cluster.
func validForgeNodePoolCreateConfig(name string) api.NodePoolCreateConfig {
	return api.NodePoolCreateConfig{
		Name:           name,
		NodeNamePrefix: name,
		Nico: &api.NicoNodePoolProvider{
			SubnetIDs:      []uuid.UUID{uuid.New()},
			InstanceTypeID: uuid.New(),
			Release:        "ubuntu",
			ConfigProfile:  "default",
		},
		DesiredNodeCount: 1,
	}
}

func TestValidateCreateClusterRequestFields_ControlPlaneConfig(t *testing.T) {
	t.Run("rejects control-plane node pools", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()
		cpPool := validForgeNodePoolCreateConfig("control-plane")
		cpPool.ControlPlane = true
		req.NodePools = &[]api.NodePoolCreateConfig{cpPool}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.ErrorIs(t, err, errControlPlaneNodePoolNotAllowed)
	})

	t.Run("requires controlPlaneConfig", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "controlPlaneConfig is required")
	})

	t.Run("rejects desiredCount below 1", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 0
		req.ControlPlaneConfig = cp

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "desiredCount must be at least 1")
	})

	t.Run("rejects a control plane naming two node-agent token sources", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 1
		cp.NodeAgentConfig = &api.NodeAgentConfig{Authentication: &api.NodeAgentAuthentication{
			TLSJWT: &api.NodeAgentTLSJWTAuth{
				TokenExchange:   &api.NodeAgentTokenExchangeAuth{},
				MetadataService: &api.NodeAgentMetadataServiceAuth{},
			},
		}}
		req.ControlPlaneConfig = cp

		err := svc.ValidateCreateClusterRequestFields(req)
		require.ErrorIs(t, err, ErrNodeAgentAuthenticationNotExclusive)
	})

	t.Run("rejects a reserved control-plane label", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 1
		cp.NodeLabels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
		req.ControlPlaneConfig = cp

		err := svc.ValidateCreateClusterRequestFields(req)
		require.EqualError(t, err, `controlPlaneConfig: nodeLabels: key "node-role.kubernetes.io/control-plane" is managed by core bootstrap components and cannot be set`)
	})

	t.Run("uses the label allowlist for control-plane labels", func(t *testing.T) {
		svc := clusterService{allowlistedLabelKeys: []string{"node.kubernetes.io/custom"}}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 1
		cp.NodeLabels = map[string]string{"node.kubernetes.io/custom": "true"}
		req.ControlPlaneConfig = cp
		require.NoError(t, svc.ValidateCreateClusterRequestFields(req))

		cp.NodeLabels = map[string]string{"node.kubernetes.io/instance-type": "h100"}
		require.EqualError(t, svc.ValidateCreateClusterRequestFields(req),
			`controlPlaneConfig: nodeLabels: key "node.kubernetes.io/instance-type" is under reserved domain "kubernetes.io"; labels in this domain cannot be set`)
	})

	t.Run("uses the label allowlist for node pool labels", func(t *testing.T) {
		svc := clusterService{allowlistedLabelKeys: []string{"node.kubernetes.io/custom"}}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 1
		req.ControlPlaneConfig = cp
		pool := validForgeNodePoolCreateConfig("cp")
		pool.NodeLabels = map[string]string{"node.kubernetes.io/custom": "true"}
		req.NodePools = &[]api.NodePoolCreateConfig{pool}
		require.NoError(t, svc.ValidateCreateClusterRequestFields(req))

		(*req.NodePools)[0].NodeLabels = map[string]string{"node.kubernetes.io/instance-type": "h100"}
		require.EqualError(t, svc.ValidateCreateClusterRequestFields(req),
			`invalid node pool "cp": nodeLabels: key "node.kubernetes.io/instance-type" is under reserved domain "kubernetes.io"; labels in this domain cannot be set`)
	})

	t.Run("accepts a valid Forge cluster-level control plane with no node pools", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		cp.DesiredCount = 1
		req.ControlPlaneConfig = cp

		err := svc.ValidateCreateClusterRequestFields(req)
		require.NoError(t, err)
	})

	t.Run("rejects multiple control-plane nodes without a VIP", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "an API endpoint is required")
	})

	t.Run("accepts multiple control-plane nodes with a VIP", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneVIP = "172.31.0.10"
		req.ControlPlaneConfig = validForgeControlPlaneConfig()

		err := svc.ValidateCreateClusterRequestFields(req)
		require.NoError(t, err)
	})

	t.Run("accepts multiple control-plane nodes with a kubeVIP load balancer", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()
		req.ControlPlaneConfig.LoadBalancer = &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: "172.31.0.10"}}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.NoError(t, err)
	})

	t.Run("accepts multiple control-plane nodes with an external load balancer", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()
		req.ControlPlaneConfig.LoadBalancer = &api.LoadBalancer{External: &api.ExternalLoadBalancer{Host: "172.31.0.10"}}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.NoError(t, err)
	})

	t.Run("rejects multiple control-plane nodes with a firstMachineIP load balancer", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()
		req.ControlPlaneConfig.LoadBalancer = &api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "an API endpoint is required")
	})

	t.Run("accepts multiple control-plane nodes with a firstMachineIP load balancer and the development override", func(t *testing.T) {
		svc := clusterService{allowControlPlaneWithoutVIP: true}
		req := validForgeCreateClusterRequest()
		req.ControlPlaneConfig = validForgeControlPlaneConfig()
		req.ControlPlaneConfig.LoadBalancer = &api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.NoError(t, err)
	})

	t.Run("rejects a nil instance type ID in instanceTypePreference", func(t *testing.T) {
		svc := clusterService{}
		req := validForgeCreateClusterRequest()
		cp := validForgeControlPlaneConfig()
		// A nil UUID passes the length check but would be silently dropped by
		// dedupeUUIDsPreserveOrder, so it must be rejected up front.
		cp.Nico.InstanceTypePreference = []uuid.UUID{uuid.New(), uuid.Nil}
		req.ControlPlaneConfig = cp

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid nil instance type ID")
	})

	t.Run("rejects a Forge control plane payload on a CAPI cluster", func(t *testing.T) {
		svc := clusterService{}
		req := &api.CreateClusterRequest{
			Name:                          "capi-cluster",
			CniPlugin:                     "ovn-kubernetes",
			ControlPlaneKubernetesVersion: "1.29.0",
			Infra: &api.InfraClusterProvider{
				Cluster: map[string]interface{}{
					"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1",
					"kind":       "DockerCluster",
				},
			},
			ControlPlaneConfig: &api.CreateClusterControlPlaneConfig{
				DesiredCount: 3,
				Nico:         &api.NicoControlPlaneProviderCreate{Release: "ubuntu"},
			},
		}

		err := svc.ValidateCreateClusterRequestFields(req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "controlPlaneConfig.nico is not supported, please provide controlPlaneConfig.infra")
	})
}

// validLaunchLayerCreateClusterRequest returns a minimal valid LaunchLayer
// cluster create request with one managed security group per type.
func validLaunchLayerCreateClusterRequest() *api.CreateClusterRequest {
	primary := api.LaunchLayerSecurityGroupNetworkTypePrimary
	return &api.CreateClusterRequest{
		Name: "launchlayer-cluster",
		LaunchLayer: &api.LaunchLayerClusterProvider{
			VpcID:  "vpc-1",
			SiteID: "site-1",
			SecurityGroups: &[]api.LaunchLayerSecurityGroup{
				{Name: "bm", Type: api.LaunchLayerSecurityGroupTypeBAREMETAL},
				{Name: "vm", Type: api.LaunchLayerSecurityGroupTypeVIRTUALIZED, NetworkType: &primary},
			},
		},
		CniPlugin:                     "ovn-kubernetes",
		ControlPlaneKubernetesVersion: "1.33.1",
		ControlPlaneConfig: &api.CreateClusterControlPlaneConfig{
			DesiredCount: 1,
			LaunchLayer: &api.LaunchLayerControlPlaneProvider{
				InstanceType:      "dgx200",
				SecurityGroupRefs: &api.LaunchLayerSecurityGroupRefs{PrimaryNetworkInterface: []string{"bm"}},
			},
		},
	}
}

func TestValidateCreateClusterRequestFields_LaunchLayer(t *testing.T) {
	svc := clusterService{providers: newProviderSupport([]string{config.InfraProviderLaunchLayer})}
	primary := api.LaunchLayerSecurityGroupNetworkTypePrimary
	bareMetalVPC := api.LaunchLayerClusterProviderVpcTypeBAREMETAL

	tests := map[string]struct {
		nodeAgentProfile db.Node
		mutate           func(*api.CreateClusterRequest)
		wantErr          string
	}{
		"accepts a valid request, VIRTUALIZED group with vpcType unset": {
			mutate: func(*api.CreateClusterRequest) {},
		},
		"rejects cloudProviderEnabled": {
			mutate:  func(r *api.CreateClusterRequest) { r.LaunchLayer.CloudProviderEnabled = true },
			wantErr: "launchLayer.cloudProviderEnabled must not be true: NVKE runs no cloud controller manager",
		},
		"rejects a VIRTUALIZED group without networkType": {
			mutate:  func(r *api.CreateClusterRequest) { (*r.LaunchLayer.SecurityGroups)[1].NetworkType = nil },
			wantErr: `launchLayer.securityGroups "vm": networkType is required for a VIRTUALIZED group and forbidden for a BARE_METAL group`,
		},
		"rejects a BARE_METAL group with networkType": {
			mutate:  func(r *api.CreateClusterRequest) { (*r.LaunchLayer.SecurityGroups)[0].NetworkType = &primary },
			wantErr: `launchLayer.securityGroups "bm": networkType is required for a VIRTUALIZED group and forbidden for a BARE_METAL group`,
		},
		"rejects duplicate group names": {
			mutate:  func(r *api.CreateClusterRequest) { (*r.LaunchLayer.SecurityGroups)[1].Name = "bm" },
			wantErr: `duplicate launchLayer.securityGroups name "bm"`,
		},
		"rejects a VIRTUALIZED group in a BARE_METAL VPC": {
			mutate:  func(r *api.CreateClusterRequest) { r.LaunchLayer.VpcType = &bareMetalVPC },
			wantErr: `launchLayer.securityGroups "vm": a VIRTUALIZED group requires a VIRTUALIZED vpcType`,
		},
		"rejects a control-plane securityGroupRefs name the cluster does not define": {
			mutate: func(r *api.CreateClusterRequest) {
				r.ControlPlaneConfig.LaunchLayer.SecurityGroupRefs.GpuNetworkInterface = []string{"missing"}
			},
			wantErr: `controlPlaneConfig.launchLayer.securityGroupRefs: "missing" is not one of the cluster's launchLayer.securityGroups`,
		},
		"rejects a vmProfile control plane without external mTLS": {
			nodeAgentProfile: db.Node{SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodDSXIMDS},
			mutate:           func(r *api.CreateClusterRequest) { r.ControlPlaneConfig.LaunchLayer.VMProfile = "ubuntu" },
			wantErr: "this deployment's node-agent settings do not support the launchlayer provider: " +
				`SPIFFE-enabled LaunchLayer vmProfile "ubuntu" requires external mTLS for the NVKE node-agent connection`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			req := validLaunchLayerCreateClusterRequest()
			tt.mutate(req)

			svc := svc
			svc.nodeAgentProfile = tt.nodeAgentProfile
			err := svc.ValidateCreateClusterRequestFields(req)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestApplyClusterLevelControlPlaneSpecUpdate_DesiredCount(t *testing.T) {
	svc := clusterService{}
	ctx := context.Background()

	newCAPICluster := func(current int, vip string) *db.Cluster {
		return &db.Cluster{
			ID:           uuid.New(),
			ProviderType: db.ProviderTypeCAPI,
			ControlPlaneConfig: db.ControlPlaneConfig{
				DesiredCount:           current,
				ControlPlaneConfigSpec: testutil.WithKubeVIP(db.ControlPlaneConfigSpec{}, vip),
			},
			Nico: &db.NicoClusterProvider{
				SiteID: uuid.Nil, // CAPI cluster avoids Forge networking lookups.
			},
		}
	}

	t.Run("allows scale-down below current", func(t *testing.T) {
		cluster := newCAPICluster(3, "")
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 2
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		require.NoError(t, err)
		require.Equal(t, 2, cluster.ControlPlaneConfig.DesiredCount, "scale-down must be accepted and persisted")
	})

	t.Run("allows equal desiredCount", func(t *testing.T) {
		cluster := newCAPICluster(3, "")
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 3
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		require.NoError(t, err)
		require.Equal(t, 3, cluster.ControlPlaneConfig.DesiredCount)
	})

	t.Run("rejects scale-up without a VIP", func(t *testing.T) {
		cluster := newCAPICluster(3, "")
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 5
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "an API endpoint is required")
		require.Equal(t, 3, cluster.ControlPlaneConfig.DesiredCount)
	})

	t.Run("allows scale-up with a VIP", func(t *testing.T) {
		cluster := newCAPICluster(3, "172.31.0.10")
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 5
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		require.NoError(t, err)
		require.Equal(t, 5, cluster.ControlPlaneConfig.DesiredCount)
	})

	t.Run("rejects desiredCount below 1", func(t *testing.T) {
		cluster := newCAPICluster(3, "")
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 0
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "desiredCount must be at least 1")
	})

	t.Run("rejects scale-up whose new nodes could never join", func(t *testing.T) {
		svc := clusterService{nodeAgentProfile: db.Node{SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodTPM}}
		cluster := &db.Cluster{
			ID:                 uuid.New(),
			ProviderType:       db.ProviderTypeLaunchLayer,
			ControlPlaneConfig: db.ControlPlaneConfig{DesiredCount: 1, ControlPlaneConfigSpec: testutil.WithKubeVIP(db.ControlPlaneConfigSpec{}, "172.31.0.10")},
		}
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		desired := 3
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		var badRequest *badRequestError
		require.ErrorAs(t, err, &badRequest)
		require.EqualError(t, err, "this deployment's node-agent settings do not support the launchlayer provider: "+
			"SPIFFE-enabled LaunchLayer nodes require dsxImds SPIRE attestation, got tpm")
		require.Equal(t, 1, cluster.ControlPlaneConfig.DesiredCount)
	})

	t.Run("rejects scale-up of a vmProfile control plane without external mTLS", func(t *testing.T) {
		svc := clusterService{nodeAgentProfile: db.Node{SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodDSXIMDS}}
		cluster := &db.Cluster{
			ID:                 uuid.New(),
			ProviderType:       db.ProviderTypeLaunchLayer,
			ControlPlaneConfig: db.ControlPlaneConfig{DesiredCount: 1, ControlPlaneConfigSpec: testutil.WithKubeVIP(db.ControlPlaneConfigSpec{}, "172.31.0.10")},
		}
		spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
		spec.SetLaunchLayer(db.LaunchLayerControlPlaneProvider{InstanceType: "vm200", VMProfile: "ubuntu"})
		desired := 3
		err := svc.applyClusterLevelControlPlaneSpecUpdate(ctx, cluster, &api.UpdateClusterControlPlaneConfig{
			DesiredCount: &desired,
		}, &spec)
		var badRequest *badRequestError
		require.ErrorAs(t, err, &badRequest)
		require.ErrorContains(t, err, `SPIFFE-enabled LaunchLayer vmProfile "ubuntu" requires external mTLS for the NVKE node-agent connection`)
		require.Equal(t, 1, cluster.ControlPlaneConfig.DesiredCount)
	})
}

func TestApplyClusterControlPlaneConfigUpdate_MaxSurgeWithoutVIP(t *testing.T) {
	svc := clusterService{}
	cluster := &db.Cluster{
		ID: uuid.New(),
		ControlPlaneConfig: db.ControlPlaneConfig{
			DesiredCount: 1,
		},
	}
	maxSurge := 1

	err := svc.applyClusterControlPlaneConfigUpdate(context.Background(), nil, cluster, &api.UpdateClusterControlPlaneConfig{
		MaxSurge: &maxSurge,
	})
	require.NoError(t, err)
	require.Equal(t, maxSurge, cluster.ControlPlaneConfig.MaxSurge)
}

func TestApplyClusterControlPlaneConfigUpdate_RolloutRequiresVIP(t *testing.T) {
	for _, tc := range []struct {
		name             string
		controlPlaneVIP  string
		wantBadRequest   bool
		allowWithoutVIP  bool
		wantLoadBalancer *db.LoadBalancer
	}{
		{name: "without VIP", wantBadRequest: true},
		{name: "with VIP", controlPlaneVIP: "172.31.0.10", wantLoadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.10"}}},
		{name: "dev override without VIP", allowWithoutVIP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldConfigID := uuid.New()
			newConfigID := uuid.New()
			instanceTypeID := uuid.New()
			currentSpec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2"}
			currentSpec.SetNico(db.NicoControlPlaneProvider{
				InstanceTypePreference: []uuid.UUID{instanceTypeID},
				Release:                "os-v1",
				ConfigProfile:          "cfg-v1",
			})
			cluster := &db.Cluster{
				ID:                uuid.New(),
				ProviderType:      db.ProviderTypeNico,
				Nico:              &db.NicoClusterProvider{},
				KubernetesVersion: "1.34.2",
				ControlPlaneConfig: db.ControlPlaneConfig{
					ConfigurationID:        oldConfigID,
					DesiredCount:           1,
					ControlPlaneConfigSpec: testutil.WithKubeVIP(currentSpec, tc.controlPlaneVIP),
				},
			}
			newProfile := "cfg-v2"
			tx := &testutil.MockTx{}
			currentConfigCall := tx.On("GetControlPlaneConfiguration", mock.Anything, oldConfigID).Return(db.ControlPlaneConfiguration{
				ID: oldConfigID, ClusterID: cluster.ID, Config: currentSpec,
			}, nil)
			var created *db.ControlPlaneConfiguration
			createConfigCall := tx.On("CreateControlPlaneConfiguration", mock.Anything, mock.MatchedBy(func(row *db.ControlPlaneConfiguration) bool {
				provider, err := row.Config.NicoProvider()
				created = row
				return err == nil && provider.ConfigProfile == newProfile
			})).Return(db.ControlPlaneConfiguration{
				ID: newConfigID, ClusterID: cluster.ID,
			}, nil)
			tx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{}, nil).Maybe()
			if tc.wantBadRequest {
				currentConfigCall.Maybe()
				createConfigCall.Maybe()
			} else {
				currentConfigCall.Once()
				createConfigCall.Once()
			}

			svc := clusterService{allowControlPlaneWithoutVIP: tc.allowWithoutVIP}
			err := svc.applyClusterControlPlaneConfigUpdate(context.Background(), tx, cluster, &api.UpdateClusterControlPlaneConfig{
				Nico: &api.NicoControlPlaneProviderUpdate{ConfigProfile: &newProfile},
			})
			if tc.wantBadRequest {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "an API endpoint is required")
				tx.AssertNotCalled(t, "CreateControlPlaneConfiguration", mock.Anything, mock.Anything)
				return
			}
			require.NoError(t, err)
			tx.AssertExpectations(t)
			require.NotNil(t, created, "the changed config profile should create a new config row")
			assert.Equal(t, tc.wantLoadBalancer, created.Config.LoadBalancer, "the new row carries the stored load balancer unchanged")
		})
	}
}

func TestApplyClusterControlPlaneConfigUpdate_ExtraArgs(t *testing.T) {
	const version = "1.36.3"
	args := func(kv ...string) map[string]string {
		out := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	component := func(m map[string]string) *api.ControlPlaneComponentConfig {
		return &api.ControlPlaneComponentConfig{ExtraArgs: m}
	}
	maxSurge := 1

	tests := []struct {
		name    string
		current db.ControlPlaneConfigSpec
		target  string // the cluster's Kubernetes version after this PATCH
		req     api.UpdateClusterControlPlaneConfig
		want    *db.ControlPlaneConfigSpec // the snapshot written; nil writes none
		wantErr string
	}{
		{
			name:    "replaces a component and keeps the ones left out",
			current: db.ControlPlaneConfigSpec{APIServerExtraArgs: args("v", "2"), SchedulerExtraArgs: args("v", "4")},
			req:     api.UpdateClusterControlPlaneConfig{APIServer: component(args("max-requests-inflight", "800"))},
			want:    &db.ControlPlaneConfigSpec{APIServerExtraArgs: args("max-requests-inflight", "800"), SchedulerExtraArgs: args("v", "4")},
		},
		{
			name:    "an empty component clears it",
			current: db.ControlPlaneConfigSpec{SchedulerExtraArgs: args("v", "4")},
			req:     api.UpdateClusterControlPlaneConfig{Scheduler: component(nil)},
			want:    &db.ControlPlaneConfigSpec{},
		},
		{
			name:    "the same arguments again write nothing",
			current: db.ControlPlaneConfigSpec{SchedulerExtraArgs: args("v", "4")},
			req:     api.UpdateClusterControlPlaneConfig{Scheduler: component(args("v", "4"))},
		},
		{
			name:    "a flag NVKE sets",
			req:     api.UpdateClusterControlPlaneConfig{ControllerManager: component(args("profiling", "true"))},
			wantErr: `controllerManager.extraArgs: flag "profiling" is set by NVKE`,
		},
		{
			name:    "a gate that sets a whole stage",
			req:     api.UpdateClusterControlPlaneConfig{APIServer: component(args("feature-gates", "AllAlpha=true"))},
			wantErr: `apiServer.extraArgs: feature gate "AllAlpha"`,
		},
		{
			// Stored before NVKE started setting the flag.
			name:    "an upgrade re-checks carried arguments",
			current: db.ControlPlaneConfigSpec{ControllerManagerExtraArgs: args("terminated-pod-gc-threshold", "100")},
			target:  "1.36.4",
			wantErr: `controllerManager.extraArgs: flag "terminated-pod-gc-threshold" is set by NVKE`,
		},
		{
			name:    "the same upgrade dropping the flag",
			current: db.ControlPlaneConfigSpec{ControllerManagerExtraArgs: args("terminated-pod-gc-threshold", "100")},
			target:  "1.36.4",
			req:     api.UpdateClusterControlPlaneConfig{ControllerManager: component(nil)},
			want:    &db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.4"},
		},
		{
			name:    "an unrelated update doesn't re-check them",
			current: db.ControlPlaneConfigSpec{ControllerManagerExtraArgs: args("terminated-pod-gc-threshold", "100")},
			req:     api.UpdateClusterControlPlaneConfig{MaxSurge: &maxSurge},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentID := uuid.New()
			tt.current.KubernetesVersion = version
			target := tt.target
			if target == "" {
				target = version
			}
			current := testutil.WithKubeVIP(tt.current, "172.31.0.10")
			cluster := &db.Cluster{
				ID:                    uuid.New(),
				KubernetesVersion:     target,
				LegacyControlPlaneVIP: "172.31.0.10",
				ControlPlaneConfig: db.ControlPlaneConfig{
					ConfigurationID:        currentID,
					DesiredCount:           3,
					ControlPlaneConfigSpec: current,
				},
			}
			tx := &testutil.MockTx{}
			tx.On("GetControlPlaneConfiguration", mock.Anything, currentID).
				Return(db.ControlPlaneConfiguration{ID: currentID, ClusterID: cluster.ID, Config: current}, nil).Maybe()
			var written *db.ControlPlaneConfigSpec
			tx.On("CreateControlPlaneConfiguration", mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
				written = &a.Get(1).(*db.ControlPlaneConfiguration).Config
			}).Return(db.ControlPlaneConfiguration{ID: uuid.New(), ClusterID: cluster.ID}, nil).Maybe()

			svc := clusterService{}
			err := svc.applyClusterControlPlaneConfigUpdate(t.Context(), tx, cluster, &tt.req)
			if tt.wantErr != "" {
				var badRequest *badRequestError
				require.ErrorAs(t, err, &badRequest)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, written, "a rejected update writes no snapshot")
				return
			}
			require.NoError(t, err)
			if tt.want == nil {
				assert.Nil(t, written)
				return
			}
			require.NotNil(t, written)
			if tt.want.KubernetesVersion == "" {
				tt.want.KubernetesVersion = version
			}
			assert.True(t, written.KubeadmConfigEqual(*tt.want), "wrote %+v", *written)
		})
	}
}

// TestApplyClusterControlPlaneConfigUpdate_AdoptedControlPlane pins that an
// adopted control plane refuses every rollout change, the Kubernetes version
// included, and any desiredCount change.
func TestApplyClusterControlPlaneConfigUpdate_AdoptedControlPlane(t *testing.T) {
	newProfile, newRelease := "cfg-v2", "os-v2"
	for _, tc := range []struct {
		name       string
		req        api.UpdateClusterControlPlaneConfig
		version    string
		notAdopted bool
		asAdopted  bool
		wantBad    string
	}{
		{name: "kubernetesVersion change", version: "1.37.0", wantBad: "kubernetesVersion"},
		{name: "configProfile change", req: api.UpdateClusterControlPlaneConfig{Nico: &api.NicoControlPlaneProviderUpdate{ConfigProfile: &newProfile}}, wantBad: "configProfile"},
		{name: "release change", req: api.UpdateClusterControlPlaneConfig{Nico: &api.NicoControlPlaneProviderUpdate{Release: &newRelease}}, wantBad: "release"},
		{
			name:    "extraArgs change",
			req:     api.UpdateClusterControlPlaneConfig{Scheduler: &api.ControlPlaneComponentConfig{ExtraArgs: map[string]string{"v": "4"}}},
			wantBad: "scheduler.extraArgs",
		},
		{name: "desiredCount increase", req: api.UpdateClusterControlPlaneConfig{DesiredCount: ptr.To(5)}, wantBad: "desiredCount"},
		{name: "desiredCount decrease", req: api.UpdateClusterControlPlaneConfig{DesiredCount: ptr.To(1)}, wantBad: "desiredCount"},
		{name: "configProfile change on a cluster that was not adopted", req: api.UpdateClusterControlPlaneConfig{Nico: &api.NicoControlPlaneProviderUpdate{ConfigProfile: &newProfile}}, notAdopted: true},
		// The record POST /clusters/self-adopt writes: no machine settings and no VIP.
		{name: "as adopted: teleportEnabled", req: api.UpdateClusterControlPlaneConfig{TeleportEnabled: ptr.To(true)}, asAdopted: true},
		{name: "as adopted: desiredCount increase", req: api.UpdateClusterControlPlaneConfig{DesiredCount: ptr.To(5)}, asAdopted: true, wantBad: "desiredCount"},
		{name: "as adopted: desiredCount unchanged", req: api.UpdateClusterControlPlaneConfig{DesiredCount: ptr.To(3)}, asAdopted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configID := uuid.New()
			spec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.4"}
			spec.SetNico(db.NicoControlPlaneProvider{InstanceTypePreference: []uuid.UUID{uuid.New()}, Release: "os-v1", ConfigProfile: "cfg-v1", SubnetIDs: []uuid.UUID{uuid.New()}})
			version := tc.version
			if version == "" {
				version = "1.36.4"
			}
			vip := "172.31.0.10"
			if tc.asAdopted {
				spec = db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.4"}
				spec.SetNico(db.NicoControlPlaneProvider{DiskSelectionStrategy: db.DiskSelectionStrategy(api.DiskSelectionStrategyCreateSmallest)})
				vip = ""
			}
			if vip != "" {
				spec = testutil.WithKubeVIP(spec, vip)
			}
			cluster := &db.Cluster{
				ID: uuid.New(), ProviderType: db.ProviderTypeNico, Nico: &db.NicoClusterProvider{}, KubernetesVersion: version, LegacyControlPlaneVIP: vip,
				ControlPlaneConfig: db.ControlPlaneConfig{ConfigurationID: configID, DesiredCount: 3, ControlPlaneConfigSpec: spec},
			}
			if !tc.notAdopted {
				cluster.Conditions.Adopted = db.NewCondition(true, "Adopted")
			}
			tx := &testutil.MockTx{}
			tx.On("ListNodes", mock.Anything, mock.Anything).Return([]db.Node{{ControlPlane: true}}, nil).Maybe()
			tx.On("GetControlPlaneConfiguration", mock.Anything, configID).Return(db.ControlPlaneConfiguration{ID: configID, ClusterID: cluster.ID, Config: spec}, nil).Maybe()
			tx.On("CreateControlPlaneConfiguration", mock.Anything, mock.Anything).Return(db.ControlPlaneConfiguration{ID: uuid.New(), ClusterID: cluster.ID}, nil).Maybe()

			err := (&clusterService{}).applyClusterControlPlaneConfigUpdate(context.Background(), tx, cluster, &tc.req)

			if tc.wantBad == "" {
				require.NoError(t, err)
				return
			}
			var bad *badRequestError
			require.ErrorAs(t, err, &bad)
			assert.Contains(t, err.Error(), tc.wantBad)
			assert.Contains(t, err.Error(), "adopted control plane")
			tx.AssertNotCalled(t, "CreateControlPlaneConfiguration", mock.Anything, mock.Anything)
		})
	}
}

func TestCreateNodePool_RejectsControlPlanePoolWhenControllerEnabled(t *testing.T) {
	clusterID := uuid.New()
	mockDB := &testutil.MockDB{}
	mockDB.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{
		ID: clusterID,
		Nico: &db.NicoClusterProvider{
			OrgID:  "test-org",
			SiteID: uuid.New(),
		},
	}, nil)

	service := NewNodePoolService(slog.Default(), mockDB, config.TeleportConfig{}, nil)

	resp, err := service.CreateNodePool(context.Background(), api.CreateNodePoolRequestObject{
		Body: &api.CreateNodePoolRequest{
			ClusterID:      clusterID,
			Name:           "cp",
			NodeNamePrefix: "cp",
			Nico: &api.NicoNodePoolProvider{
				Release:       "ubuntu",
				ConfigProfile: "default",
			},
			ControlPlane:     true,
			DesiredNodeCount: 1,
		},
	})
	require.NoError(t, err)
	badReq, ok := resp.(api.CreateNodePool400JSONResponse)
	require.True(t, ok, "expected a 400 response, got %T", resp)
	require.Contains(t, badReq.Message, "control-plane node pools are not allowed")
}

// TestGetClusterControlPlane covers the read-only control-plane resource:
// it returns the persisted config plus an aggregate status for both
// node-pool-managed and controller-managed control planes, and 404s when the
// cluster does not exist.
func TestGetClusterControlPlane(t *testing.T) {
	ctx := context.Background()
	clusterID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")
	nodePoolID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440002")
	instanceType := uuid.MustParse("550e8400-e29b-41d4-a716-446655440003")

	newCluster := func() db.Cluster {
		cluster := db.Cluster{
			ID:                clusterID,
			KubernetesVersion: "1.29.0",
			ControlPlaneConfig: db.ControlPlaneConfig{
				DesiredCount: 3,
				ControlPlaneConfigSpec: db.ControlPlaneConfigSpec{
					NodeLabels: map[string]string{"role": "cp"},
				},
			},
			Conditions: db.ClusterConditions{
				ControlPlaneUpgrading: db.NewCondition(true, "upgrading to 1.29.0"),
				CPNodesRecycling:      db.NewCondition(false, "not recycling"),
			},
		}
		cluster.ControlPlaneConfig.SetNico(db.NicoControlPlaneProvider{
			InstanceTypePreference: []uuid.UUID{instanceType},
			Release:                "ubuntu",
			ConfigProfile:          "default",
		})
		return cluster
	}

	cpFilter := func(f db.NodeFilters) bool {
		return f.ClusterID != nil && *f.ClusterID == clusterID &&
			f.ControlPlane != nil && *f.ControlPlane
	}

	t.Run("node-pool-managed control plane", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(newCluster(), nil)
		mockDB.On("ListNodes", mock.Anything, mock.MatchedBy(cpFilter)).Return([]db.Node{
			{
				ID:           uuid.New(),
				ClusterID:    clusterID,
				NodePoolID:   nodePoolID,
				ControlPlane: true,
				Conditions:   db.NodeConditions{KubernetesReady: db.NewCondition(true, "ready")},
			},
			{
				ID:           uuid.New(),
				ClusterID:    clusterID,
				NodePoolID:   nodePoolID,
				ControlPlane: true,
				Conditions:   db.NodeConditions{KubernetesReady: db.NewCondition(false, "not ready")},
			},
		}, nil)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlane(ctx, api.GetClusterControlPlaneRequestObject{ClusterID: clusterID})
		require.NoError(t, err)

		out, ok := resp.(api.GetClusterControlPlane200JSONResponse)
		require.True(t, ok, "expected 200 response, got %T", resp)
		require.Equal(t, 3, out.Config.DesiredCount)
		require.Equal(t, map[string]string{"role": "cp"}, out.Config.NodeLabels)
		require.NotNil(t, out.Config.Nico)
		require.Equal(t, "ubuntu", out.Config.Nico.Release)
		require.Equal(t, 2, out.Status.NodeCount)
		require.Equal(t, 1, out.Status.ReadyNodeCount)
		require.Equal(t, "1.29.0", out.Status.KubernetesVersion)
		require.Equal(t, api.ConditionStatusTrue, out.Status.ControlPlaneUpgrading.Status)
		require.Equal(t, api.ConditionStatusFalse, out.Status.CpNodesRecycling.Status)
		mockDB.AssertExpectations(t)
	})

	t.Run("controller-managed control plane", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(newCluster(), nil)
		// Controller-managed CP nodes have a nil node pool ID; the read model
		// still surfaces them because ControlPlane is set on the node row.
		mockDB.On("ListNodes", mock.Anything, mock.MatchedBy(cpFilter)).Return([]db.Node{
			{
				ID:           uuid.New(),
				ClusterID:    clusterID,
				NodePoolID:   uuid.Nil,
				ControlPlane: true,
				Conditions:   db.NodeConditions{KubernetesReady: db.NewCondition(true, "ready")},
			},
		}, nil)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlane(ctx, api.GetClusterControlPlaneRequestObject{ClusterID: clusterID})
		require.NoError(t, err)

		out, ok := resp.(api.GetClusterControlPlane200JSONResponse)
		require.True(t, ok, "expected 200 response, got %T", resp)
		require.Equal(t, 1, out.Status.NodeCount)
		require.Equal(t, 1, out.Status.ReadyNodeCount)
		require.Equal(t, 3, out.Config.DesiredCount)
		require.Equal(t, map[string]string{"role": "cp"}, out.Config.NodeLabels)
		mockDB.AssertExpectations(t)
	})

	t.Run("controller-managed control plane surfaces a rollout summary", func(t *testing.T) {
		desiredCfgID := uuid.MustParse("aaaaaaaa-0000-0000-0000-0000000000d1")
		driftedCfgID := uuid.MustParse("aaaaaaaa-0000-0000-0000-0000000000d2")
		desiredSpec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2"}
		desiredSpec.SetNico(db.NicoControlPlaneProvider{Release: "os-v2", ConfigProfile: "cfg-v2"})
		driftedSpec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2"}
		driftedSpec.SetNico(db.NicoControlPlaneProvider{Release: "os-v1", ConfigProfile: "cfg-v2"})

		cluster := newCluster()
		cluster.EnableCPNodeRecycling = true
		cluster.ControlPlaneConfig.ConfigurationID = desiredCfgID
		cluster.ControlPlaneConfig.ControlPlaneConfigSpec = desiredSpec

		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(cluster, nil)
		mockDB.On("ListNodes", mock.Anything, mock.MatchedBy(cpFilter)).Return([]db.Node{
			// Pinned to the desired snapshot and Ready -> up to date.
			{
				ID:                          uuid.New(),
				ClusterID:                   clusterID,
				NodePoolID:                  uuid.Nil,
				ControlPlane:                true,
				ControlPlaneConfigurationID: desiredCfgID,
				Conditions:                  db.NodeConditions{KubernetesReady: db.NewCondition(true, "ready")},
			},
			// Pinned to an older snapshot -> pending.
			{
				ID:                          uuid.New(),
				ClusterID:                   clusterID,
				NodePoolID:                  uuid.Nil,
				ControlPlane:                true,
				ControlPlaneConfigurationID: driftedCfgID,
				Conditions:                  db.NodeConditions{KubernetesReady: db.NewCondition(true, "ready")},
			},
			// Pinned to the desired snapshot but not yet Ready -> in flight, so
			// neither up to date nor pending.
			{
				ID:                          uuid.New(),
				ClusterID:                   clusterID,
				NodePoolID:                  uuid.Nil,
				ControlPlane:                true,
				ControlPlaneConfigurationID: desiredCfgID,
				Conditions:                  db.NodeConditions{KubernetesReady: db.NewCondition(false, "coming up")},
			},
		}, nil)
		mockDB.On("ListControlPlaneConfigurationsByIDs", mock.Anything, mock.Anything).Return(
			[]db.ControlPlaneConfiguration{
				{ID: desiredCfgID, Config: desiredSpec},
				{ID: driftedCfgID, Config: driftedSpec},
			}, nil,
		)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlane(ctx, api.GetClusterControlPlaneRequestObject{ClusterID: clusterID})
		require.NoError(t, err)

		out := resp.(api.GetClusterControlPlane200JSONResponse)
		require.NotNil(t, out.Status.Rollout)
		assert.Equal(t, 3, out.Status.Rollout.ManagedNodeCount)
		assert.Equal(t, 1, out.Status.Rollout.UpToDateNodeCount)   // converged and Ready
		assert.Equal(t, 1, out.Status.Rollout.PendingNodeCount)    // drifted
		assert.Equal(t, 1, out.Status.Rollout.InProgressNodeCount) // converged but not yet Ready
		// The three buckets partition the managed nodes.
		assert.Equal(t, out.Status.Rollout.ManagedNodeCount,
			out.Status.Rollout.UpToDateNodeCount+out.Status.Rollout.PendingNodeCount+out.Status.Rollout.InProgressNodeCount)
		assert.False(t, out.Status.Rollout.InProgress)      // CPNodesRecycling condition is false.
		assert.True(t, out.Status.Rollout.RecyclingEnabled) // recycling enabled -> drift reconciled automatically.
		mockDB.AssertExpectations(t)
	})

	t.Run("node-pool-managed control plane has no rollout summary", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(newCluster(), nil)
		mockDB.On("ListNodes", mock.Anything, mock.MatchedBy(cpFilter)).Return([]db.Node{
			{
				ID:           uuid.New(),
				ClusterID:    clusterID,
				NodePoolID:   nodePoolID,
				ControlPlane: true,
				Conditions:   db.NodeConditions{KubernetesReady: db.NewCondition(true, "ready")},
			},
		}, nil)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlane(ctx, api.GetClusterControlPlaneRequestObject{ClusterID: clusterID})
		require.NoError(t, err)

		out := resp.(api.GetClusterControlPlane200JSONResponse)
		assert.Nil(t, out.Status.Rollout)
		mockDB.AssertExpectations(t)
	})

	t.Run("404 when cluster not found", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{}, db.ErrNotFound)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlane(ctx, api.GetClusterControlPlaneRequestObject{ClusterID: clusterID})
		require.NoError(t, err)
		require.IsType(t, api.GetClusterControlPlane404Response{}, resp)
		mockDB.AssertExpectations(t)
	})
}

// TestApplyClusterControlPlaneConfigUpdate_RejectsClearingRequiredField proves a
// PATCH that clears a create-time-required control-plane field is rejected before
// the merged spec is persisted (mirroring create-time validation on update).
func TestApplyClusterControlPlaneConfigUpdate_RejectsClearingRequiredField(t *testing.T) {
	ctx := context.Background()

	newForgeCluster := func() *db.Cluster {
		cluster := &db.Cluster{
			ID: uuid.New(),
			ControlPlaneConfig: db.ControlPlaneConfig{
				DesiredCount: 3,
			},
		}
		cluster.SetNicoProvider(db.NicoClusterProvider{OrgID: "test-org", SiteID: uuid.New()})
		cluster.ControlPlaneConfig.SetNico(db.NicoControlPlaneProvider{
			InstanceTypePreference: []uuid.UUID{uuid.New()},
			Release:                "ubuntu",
			ConfigProfile:          "default",
		})
		return cluster
	}

	applyUpdate := func(t *testing.T, cluster *db.Cluster, req *api.UpdateClusterControlPlaneConfig) error {
		t.Helper()
		svc := clusterService{}
		return svc.applyClusterControlPlaneConfigUpdate(ctx, nil, cluster, req)
	}

	// tx is never reached: validation fails before the config row is persisted.
	t.Run("clearing release is rejected", func(t *testing.T) {
		empty := ""
		err := applyUpdate(t, newForgeCluster(), &api.UpdateClusterControlPlaneConfig{
			Nico: &api.NicoControlPlaneProviderUpdate{Release: &empty},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "controlPlaneConfig.nico: requires either release or bootstrap inputs")
	})

	// instanceTypePreference is merged in the parent (not applyClusterLevelControlPlaneSpecUpdate),
	// so this exercises the parent-level merged-spec validation.
	t.Run("clearing instanceTypePreference is rejected", func(t *testing.T) {
		err := applyUpdate(t, newForgeCluster(), &api.UpdateClusterControlPlaneConfig{
			Nico: &api.NicoControlPlaneProviderUpdate{InstanceTypePreference: []uuid.UUID{}},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "instanceTypePreference must contain at least one")
	})

	t.Run("nil instance type ID in instanceTypePreference is rejected", func(t *testing.T) {
		err := applyUpdate(t, newForgeCluster(), &api.UpdateClusterControlPlaneConfig{
			Nico: &api.NicoControlPlaneProviderUpdate{
				InstanceTypePreference: []uuid.UUID{uuid.New(), uuid.Nil},
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid nil instance type ID")
	})
}

func TestControlPlaneConfigSpecFromCreateAPI_NestedProviders(t *testing.T) {
	prefs := []uuid.UUID{uuid.New()}
	subnet := uuid.New()
	tmpl := map[string]interface{}{"kind": "DockerMachineTemplate"}

	t.Run("nested nico lands on the stored nico payload", func(t *testing.T) {
		cfg := &api.CreateClusterControlPlaneConfig{
			DesiredCount: 3,
			NodeLabels:   map[string]string{"role": "cp"},
			Nico: &api.NicoControlPlaneProviderCreate{
				InstanceTypePreference: prefs,
				SubnetIDs:              []uuid.UUID{subnet},
				Release:                "os",
				ConfigProfile:          "cfg",
				SSHKeyGroupIDs:         []uuid.UUID{uuid.New()},
			},
		}

		spec := controlPlaneConfigSpecFromCreateAPI(cfg, "1.31.0", true, db.ProviderTypeNico)
		assert.Equal(t, map[string]string{"role": "cp"}, spec.NodeLabels)
		require.NotNil(t, spec.Nico)
		assert.Nil(t, spec.Capi)
		assert.Equal(t, prefs, spec.Nico.InstanceTypePreference)
		assert.Equal(t, []uuid.UUID{subnet}, spec.Nico.SubnetIDs)
		assert.Equal(t, "os", spec.Nico.Release)
		assert.Equal(t, "cfg", spec.Nico.ConfigProfile)
		// The control plane always installs to the smallest disk; it is not
		// configurable through the API.
		assert.Equal(t, db.DiskSelectionStrategy(api.DiskSelectionStrategyCreateSmallest), spec.Nico.DiskSelectionStrategy)
	})

	t.Run("nested infra lands on the stored provider payload", func(t *testing.T) {
		metadataService := nodeAgentMetadataServiceAPI(nil)
		dialAddress := &api.NodeAgentDialAddress{MachineAnnotation: &api.NodeAgentMachineAnnotationDial{}}
		cfg := &api.CreateClusterControlPlaneConfig{
			DesiredCount: 3,
			NodeLabels:   map[string]string{"role": "cp"},
			NodeAgentConfig: &api.NodeAgentConfig{
				Authentication: metadataService,
				DialAddress:    dialAddress,
			},
			Infra: &api.InfraControlPlaneProvider{
				MachineTemplate:    tmpl,
				PreKubeadmCommands: []string{"prep"},
			},
		}

		spec := controlPlaneConfigSpecFromCreateAPI(cfg, "1.31.0", true, db.ProviderTypeCAPI)
		assert.Equal(t, map[string]string{"role": "cp"}, spec.NodeLabels)
		assert.Nil(t, spec.Nico)
		require.NotNil(t, spec.Capi)
		require.Len(t, spec.Capi.InfraMachineTemplatePreferences, 1)
		assert.JSONEq(t, `{"kind":"DockerMachineTemplate"}`, string(spec.Capi.InfraMachineTemplatePreferences[0]))
		assert.Empty(t, spec.Capi.SpireAttestationMethod)
		assert.Equal(t, []string{"prep"}, spec.Capi.PreKubeadmCommands)
		assert.Equal(t, db.NodeAgentTokenSourceMetadataService, spec.NodeAgentConfig.NodeAgentSettings().TokenSource())
		assert.Equal(t, keys.MachineAgentDialAddress.String(), spec.NodeAgentConfig.NodeAgentSettings().MachineAnnotationDialKey())
		apiCfg := apiNodeAgentConfigFromDB(spec.NodeAgentConfig)
		assert.Equal(t, nodeAgentMetadataServiceAPI(ptr.To(constants.DSXMetadataServiceURL)), apiCfg.Authentication)
		assert.Equal(t, &api.NodeAgentDialAddress{
			MachineAnnotation: &api.NodeAgentMachineAnnotationDial{Key: ptr.To(keys.MachineAgentDialAddress.String())},
		}, apiCfg.DialAddress)
	})
}

func TestApiCapiControlPlaneProviderFromDB_ExposesOnlyFirstPreference(t *testing.T) {
	cfg := db.ControlPlaneConfig{}
	cfg.SetCapi(db.CAPIControlPlaneProvider{
		InfraMachineTemplatePreferences: []json.RawMessage{
			json.RawMessage(`{"kind":"DockerMachineTemplate","metadata":{"name":"current"}}`),
			json.RawMessage(`{"kind":"DockerMachineTemplate","metadata":{"name":"history"}}`),
		},
		SpireAttestationMethod: db.SpireAttestationMethodTPM,
	})

	got := apiInfraControlPlaneProviderFromDB(cfg.Capi)
	require.NotNil(t, got)
	require.Equal(t, map[string]interface{}{
		"kind":     "DockerMachineTemplate",
		"metadata": map[string]interface{}{"name": "current"},
	}, got.MachineTemplate)
}

// TestNicoControlPlaneConfigProfileIsOptional proves a nico control plane may
// omit the config profile on create and may clear it on update. A node with no
// config profile runs no config-profile hooks.
func TestNicoControlPlaneConfigProfileIsOptional(t *testing.T) {
	t.Run("create without configProfile is accepted", func(t *testing.T) {
		err := validateCreateForgeControlPlaneConfigFields(&api.CreateClusterControlPlaneConfig{
			Nico: &api.NicoControlPlaneProviderCreate{
				InstanceTypePreference: []uuid.UUID{uuid.New()},
				Release:                "ubuntu",
			},
		})
		require.NoError(t, err)
	})

	t.Run("merged spec without configProfile is accepted", func(t *testing.T) {
		var spec db.ControlPlaneConfigSpec
		spec.SetNico(db.NicoControlPlaneProvider{
			InstanceTypePreference: []uuid.UUID{uuid.New()},
			Release:                "ubuntu",
		})
		require.NoError(t, validateMergedForgeControlPlaneSpec(spec))
	})
}

func TestControlPlaneConfig_MachineMetadata(t *testing.T) {
	for _, provider := range []db.ProviderType{db.ProviderTypeNico, db.ProviderTypeCAPI} {
		t.Run(string(provider), func(t *testing.T) {
			input := &api.CreateClusterControlPlaneConfig{
				MachineAnnotations: map[string]string{"example.com/setup": "gpu,network"},
				MachineLabels:      map[string]string{"example.com/pool": "control-plane"},
			}
			spec := controlPlaneConfigSpecFromCreateAPI(input, "1.32.1", false, provider)
			response := apiControlPlaneConfigFromDB(db.ControlPlaneConfig{ControlPlaneConfigSpec: spec})
			require.Equal(t, input.MachineAnnotations, response.MachineAnnotations)
			require.Equal(t, input.MachineLabels, response.MachineLabels)
			input.MachineAnnotations["example.com/setup"] = "changed"
			response.MachineLabels["example.com/pool"] = "changed"
			require.Equal(t, "gpu,network", spec.MachineAnnotations["example.com/setup"])
			require.Equal(t, "control-plane", spec.MachineLabels["example.com/pool"])
		})
	}
}

func TestControlPlaneConfig_ExtraArgs(t *testing.T) {
	input := &api.CreateClusterControlPlaneConfig{
		APIServer: &api.ControlPlaneComponentConfig{ExtraArgs: map[string]string{"feature-gates": "MaxUnavailableStatefulSet=true"}},
		Scheduler: &api.ControlPlaneComponentConfig{ExtraArgs: map[string]string{"feature-gates": "SchedulerAsyncAPICalls=true"}},
	}
	spec := controlPlaneConfigSpecFromCreateAPI(input, "1.36.0", false, db.ProviderTypeCAPI)

	// The snapshot is stored as JSONB.
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	var stored db.ControlPlaneConfigSpec
	require.NoError(t, json.Unmarshal(raw, &stored))

	response := apiControlPlaneConfigFromDB(db.ControlPlaneConfig{ControlPlaneConfigSpec: stored})
	require.Equal(t, input.APIServer, response.APIServer)
	require.Equal(t, input.Scheduler, response.Scheduler)
	require.Nil(t, response.ControllerManager, "a component without arguments is left out")

	input.APIServer.ExtraArgs["feature-gates"] = "changed"
	require.Equal(t, "MaxUnavailableStatefulSet=true", spec.APIServerExtraArgs["feature-gates"])
}

func TestValidateCreateClusterRequestFields_MachineMetadata(t *testing.T) {
	type parameters struct {
		annotations, labels               map[string]string
		allowedAnnotations, allowedLabels []string
		wantErr                           string
	}
	tests := map[string]parameters{
		"omitted":             {},
		"custom":              {annotations: map[string]string{"example.com/setup": "gpu,network"}, labels: map[string]string{"example.com/pool": "cp"}},
		"reserved annotation": {annotations: map[string]string{"nvke.nvidia.com/setup": "gpu"}, wantErr: "controlPlaneConfig: machineAnnotations"},
		"reserved label":      {labels: map[string]string{"cluster.x-k8s.io/pool": "cp"}, wantErr: "controlPlaneConfig: machineLabels"},
		"allowed annotation":  {annotations: map[string]string{"nvke.nvidia.com/setup": "gpu"}, allowedAnnotations: []string{"nvke.nvidia.com/setup"}},
		"allowed label":       {labels: map[string]string{"cluster.x-k8s.io/pool": "cp"}, allowedLabels: []string{"cluster.x-k8s.io/pool"}},
		"wrong allowlist":     {annotations: map[string]string{"nvke.nvidia.com/setup": "gpu"}, allowedLabels: []string{"nvke.nvidia.com/setup"}, wantErr: "controlPlaneConfig: machineAnnotations"},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			svc := clusterService{machineAllowlistedLabelKeys: params.allowedLabels, machineAllowlistedAnnotationKeys: params.allowedAnnotations}
			req := validForgeCreateClusterRequest()
			req.ControlPlaneConfig = validForgeControlPlaneConfig()
			req.ControlPlaneConfig.DesiredCount = 1
			req.ControlPlaneConfig.MachineAnnotations = params.annotations
			req.ControlPlaneConfig.MachineLabels = params.labels
			err := svc.ValidateCreateClusterRequestFields(req)
			if params.wantErr != "" {
				require.ErrorContains(t, err, params.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateUpdateControlPlaneConfigProviderMatch_UnknownProvider(t *testing.T) {
	err := validateUpdateControlPlaneConfigProviderMatch("bogus", &api.UpdateClusterControlPlaneConfig{})

	var badRequest *badRequestError
	require.ErrorAs(t, err, &badRequest)
	require.EqualError(t, err, `unsupported cluster provider "bogus"`)
}

func TestControlPlaneVIPOverrideCreateAndScale(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%t", allow), func(t *testing.T) {
			svc := clusterService{allowControlPlaneWithoutVIP: allow}
			req := validForgeCreateClusterRequest()
			req.ControlPlaneConfig = validForgeControlPlaneConfig()
			err := svc.ValidateCreateClusterRequestFields(req)
			if allow {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "an API endpoint is required")
			}
			cluster := &db.Cluster{
				ProviderType:       db.ProviderTypeCAPI,
				ControlPlaneConfig: db.ControlPlaneConfig{DesiredCount: 1},
			}
			spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
			desired := 3
			err = svc.applyClusterLevelControlPlaneSpecUpdate(context.Background(), cluster, &api.UpdateClusterControlPlaneConfig{
				DesiredCount: &desired,
			}, &spec)
			if allow {
				require.NoError(t, err)
				require.Equal(t, desired, cluster.ControlPlaneConfig.DesiredCount)
			} else {
				require.ErrorContains(t, err, "an API endpoint is required")
				require.Equal(t, 1, cluster.ControlPlaneConfig.DesiredCount)
			}
		})
	}
}

func TestAPIControlPlaneConfigIncludesHostCustomization(t *testing.T) {
	hc := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{Commands: []string{"echo hi"}}}

	response := apiControlPlaneConfigFromDB(db.ControlPlaneConfig{ControlPlaneConfigSpec: db.ControlPlaneConfigSpec{HostCustomization: hc}})

	require.Equal(t, apiHostCustomizationFromDB(hc), response.HostCustomization)
}

func TestControlPlaneConfigSpecFromCreateAPI_HostCustomization(t *testing.T) {
	c := &api.CreateClusterControlPlaneConfig{
		DesiredCount: 1,
		HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
			Files:    []api.HostCustomizationFile{{Path: "/etc/motd", Content: "hi", Owner: "root:root", Permissions: "0644"}},
			Commands: []string{"echo hi"},
		}},
	}

	spec := controlPlaneConfigSpecFromCreateAPI(c, "1.36.3", false, db.ProviderTypeCAPI)

	require.NotNil(t, spec.HostCustomization)
	require.Equal(t, dbHostCustomizationFromAPI(c.HostCustomization), spec.HostCustomization)
}

func TestApplyClusterControlPlaneConfigUpdate_HostCustomization(t *testing.T) {
	stored := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files:    []db.HostCustomizationFile{{Path: "/etc/old", Content: "old", Owner: "root:root", Permissions: "0644"}},
		Commands: []string{"echo old"},
	}}
	maxSurge := 1

	tests := []struct {
		name      string
		current   *db.HostCustomization
		noVIP     bool
		adopted   bool
		req       api.UpdateClusterControlPlaneConfig
		wantWrite bool
		want      *db.HostCustomization
		wantErr   string
	}{
		{
			name:    "a value replaces the stored files and commands",
			current: stored,
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files:    []api.HostCustomizationFile{{Path: "/etc/new", Content: "new", Owner: "root:root", Permissions: "0600"}},
				Commands: []string{"echo new"},
			}}},
			wantWrite: true,
			want: &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
				Files:    []db.HostCustomizationFile{{Path: "/etc/new", Content: "new", Owner: "root:root", Permissions: "0600"}},
				Commands: []string{"echo new"},
			}},
		},
		{
			name:      "an empty value clears it",
			current:   stored,
			req:       api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{}}},
			wantWrite: true,
		},
		{
			name:      "an empty object clears it",
			current:   stored,
			req:       api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{}},
			wantWrite: true,
		},
		{
			name:    "leaving it out keeps it",
			current: stored,
			req:     api.UpdateClusterControlPlaneConfig{MaxSurge: &maxSurge},
		},
		{
			name:    "the same value again writes nothing",
			current: stored,
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files:    []api.HostCustomizationFile{{Path: "/etc/old", Content: "old", Owner: "root:root", Permissions: "0644"}},
				Commands: []string{"echo old"},
			}}},
		},
		{
			name: "a path NVKE manages is rejected",
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files: []api.HostCustomizationFile{{Path: "/etc/spire-agent/agent.conf", Content: "x", Owner: "root:root", Permissions: "0644"}},
			}}},
			wantErr: "managed by NVKE",
		},
		{
			name: "the kube-vip manifest is rejected while NVKE runs kube-vip",
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files: []api.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/kube-vip.yaml", Content: "x", Owner: "root:root", Permissions: "0644"}},
			}}},
			wantErr: "managed by NVKE",
		},
		{
			name:  "the kube-vip manifest is allowed without a VIP, and needs no rollout",
			noVIP: true,
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files: []api.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/kube-vip.yaml", Content: "x", Owner: "root:root", Permissions: "0644"}},
			}}},
			wantWrite: true,
			want: &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
				Files: []db.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/kube-vip.yaml", Content: "x", Owner: "root:root", Permissions: "0644"}},
			}},
		},
		{
			name:    "an adopted control plane is rejected, even for an empty value",
			adopted: true,
			req:     api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{}}},
			wantErr: "adopted control plane",
		},
		{
			name: "a blank command is rejected",
			req: api.UpdateClusterControlPlaneConfig{HostCustomization: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Commands: []string{"  "},
			}}},
			wantErr: "commands[0] must not be blank",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentID := uuid.New()
			spec := db.ControlPlaneConfigSpec{
				KubernetesVersion: "1.36.3",
				HostCustomization: tt.current,
				LoadBalancer:      &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "172.31.0.10"}},
			}
			cluster := &db.Cluster{
				ID:                uuid.New(),
				KubernetesVersion: "1.36.3",
				ControlPlaneConfig: db.ControlPlaneConfig{
					ConfigurationID:        currentID,
					DesiredCount:           3,
					ControlPlaneConfigSpec: spec,
				},
			}
			if tt.adopted {
				cluster.Conditions.Adopted = db.NewCondition(true, "Adopted")
			}
			if tt.noVIP {
				spec.LoadBalancer = nil
				cluster.ControlPlaneConfig.ControlPlaneConfigSpec = spec
				cluster.ControlPlaneConfig.DesiredCount = 1
			}
			var before []byte
			if tt.current != nil {
				before, _ = json.Marshal(tt.current)
			}
			tx := &testutil.MockTx{}
			tx.On("GetControlPlaneConfiguration", mock.Anything, currentID).
				Return(db.ControlPlaneConfiguration{ID: currentID, ClusterID: cluster.ID, Config: spec}, nil).Maybe()
			var written *db.ControlPlaneConfigSpec
			tx.On("CreateControlPlaneConfiguration", mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
				written = &a.Get(1).(*db.ControlPlaneConfiguration).Config
			}).Return(db.ControlPlaneConfiguration{ID: uuid.New(), ClusterID: cluster.ID}, nil).Maybe()

			svc := clusterService{}
			err := svc.applyClusterControlPlaneConfigUpdate(t.Context(), tx, cluster, &tt.req)

			if tt.wantErr != "" {
				var badRequest *badRequestError
				require.ErrorAs(t, err, &badRequest)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, written, "a rejected update writes no snapshot")
				return
			}
			require.NoError(t, err)
			if !tt.wantWrite {
				assert.Nil(t, written)
				return
			}
			require.NotNil(t, written)
			assert.Equal(t, tt.want, written.HostCustomization)
			if tt.current != nil {
				after, _ := json.Marshal(tt.current)
				assert.JSONEq(t, string(before), string(after), "the snapshot existing nodes are pinned to is not modified")
			}
		})
	}
}
