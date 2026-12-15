// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestNicoNodePoolProviderUpdate_EmptyBootstrapListsRoundTrip(t *testing.T) {
	sent := api.NicoNodePoolProviderUpdate{
		BootstrapFiles:        testutil.PtrTo([]api.CloudInitFile{}),
		PreBootstrapCommands:  testutil.PtrTo([]string{}),
		PostBootstrapCommands: testutil.PtrTo([]string{}),
	}
	body, err := json.Marshal(sent)
	require.NoError(t, err)
	assert.JSONEq(t, `{"bootstrapFiles":[],"preBootstrapCommands":[],"postBootstrapCommands":[]}`, string(body))

	var received api.NicoNodePoolProviderUpdate
	require.NoError(t, json.Unmarshal(body, &received))
	assert.Equal(t, sent, received)

	var omitted api.NicoNodePoolProviderUpdate
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	assert.Nil(t, omitted.BootstrapFiles)
	assert.Nil(t, omitted.PreBootstrapCommands)
	assert.Nil(t, omitted.PostBootstrapCommands)
}

func TestValidateCreateNodePoolRequest_CAPICloudInitInputs(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)

	req := &api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Infra: &api.InfraNodePoolProvider{
			MachineTemplate: map[string]interface{}{"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1", "kind": "ExampleMachineTemplate"},
			BootstrapFiles: []api.CloudInitFile{
				{Path: "/etc/custom.conf", Content: "hello"},
			},
			PreKubeadmCommands: []string{"echo before kubeadm"},
		},
	}
	err := service.validateCreateNodePoolRequest(capiCluster(), req)
	require.NoError(t, err)
}

func TestValidateCreateNodePoolRequest_CAPIAllowsMissingConfigProfile(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)

	req := &api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Infra: &api.InfraNodePoolProvider{
			MachineTemplate: map[string]interface{}{"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1", "kind": "ExampleMachineTemplate"},
		},
	}
	err := service.validateCreateNodePoolRequest(capiCluster(), req)
	require.NoError(t, err)
}

func TestValidateCreateNodePoolRequest_CAPIRejectsNicoPayload(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)

	err := service.validateCreateNodePoolRequest(capiCluster(), &api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Nico:             &api.NicoNodePoolProvider{Release: "ubuntu"},
	})
	require.EqualError(t, err, "nico is not supported, please provide infra")
}

func TestValidateCreateNodePoolRequest_ForgeRejectsCAPICloudInitInputs(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)

	err := service.validateCreateNodePoolRequest(forgeCluster(), &api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Nico: &api.NicoNodePoolProvider{
			InstanceTypeID: uuid.New(),
			Release:        "ubuntu",
			ConfigProfile:  "default",
		},
		Infra: &api.InfraNodePoolProvider{
			BootstrapFiles:     []api.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}},
			PreKubeadmCommands: []string{"echo before kubeadm"},
		},
	})
	require.EqualError(t, err, "infra is not supported, please provide nico")
}

func TestValidateCreateNodePoolRequest_ForgeConfigProfileIsOptional(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)

	req := &api.CreateNodePoolRequest{
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Nico: &api.NicoNodePoolProvider{
			InstanceTypeID: uuid.New(),
			Release:        "ubuntu",
			SubnetIDs:      []uuid.UUID{uuid.New()},
		},
	}
	err := service.validateCreateNodePoolRequest(forgeCluster(), req)
	require.NoError(t, err)
}

func TestValidateCreateNodePoolRequest_NicoReleaseOrIpxeScript(t *testing.T) {
	service := NewNodePoolService(slog.Default(), nil, config.TeleportConfig{}, nil)
	ipxeScript := "#!ipxe\nset disk-strategy {{ .DiskSelectionStrategy }}\nboot\n"
	files := []api.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}}

	tests := []struct {
		name    string
		nico    api.NicoNodePoolProvider
		wantErr string
	}{
		{name: "release", nico: api.NicoNodePoolProvider{Release: "ubuntu"}},
		{name: "iPXE script alone", nico: api.NicoNodePoolProvider{IpxeScript: ipxeScript}},
		{
			name: "iPXE script with bootstrap inputs",
			nico: api.NicoNodePoolProvider{
				IpxeScript:            ipxeScript,
				BootstrapFiles:        files,
				PreBootstrapCommands:  []string{"echo pre"},
				PostBootstrapCommands: []string{"echo post"},
			},
		},
		{name: "neither", nico: api.NicoNodePoolProvider{}, wantErr: "nico: requires either release or bootstrap inputs (ipxeScript, with optional bootstrapFiles, preBootstrapCommands and postBootstrapCommands)"},
		{
			name:    "both",
			nico:    api.NicoNodePoolProvider{Release: "ubuntu", IpxeScript: ipxeScript},
			wantErr: "nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "bootstrap inputs with a release",
			nico:    api.NicoNodePoolProvider{Release: "ubuntu", PreBootstrapCommands: []string{"echo pre"}},
			wantErr: "nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "bootstrap inputs without an iPXE script",
			nico:    api.NicoNodePoolProvider{PreBootstrapCommands: []string{"echo pre"}},
			wantErr: "nico: cannot set bootstrapFiles, preBootstrapCommands or postBootstrapCommands without ipxeScript",
		},
		{name: "config profile with an iPXE script", nico: api.NicoNodePoolProvider{IpxeScript: ipxeScript, ConfigProfile: "default"}},
		{
			name:    "invalid iPXE script",
			nico:    api.NicoNodePoolProvider{IpxeScript: "boot\n"},
			wantErr: "nico: invalid ipxeScript: must begin with a #!ipxe line of its own",
		},
		{
			name: "controller-managed bootstrap file",
			nico: api.NicoNodePoolProvider{
				IpxeScript:     ipxeScript,
				BootstrapFiles: []api.CloudInitFile{{Path: "/etc/spire-agent/initial-trust-bundle.pem", Content: "x"}},
			},
			wantErr: `nico: file path "/etc/spire-agent/initial-trust-bundle.pem" is managed by the controller and must not be provided`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nico := tt.nico
			nico.InstanceTypeID = uuid.New()
			nico.SubnetIDs = []uuid.UUID{uuid.New()}
			err := service.validateCreateNodePoolRequest(forgeCluster(), &api.CreateNodePoolRequest{
				Name:             "worker",
				NodeNamePrefix:   "worker",
				DesiredNodeCount: 1,
				Nico:             &nico,
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestDbNodePoolFromAPI_NicoBootstrapInputsReachThePoolAndNodeSet(t *testing.T) {
	files := []api.CloudInitFile{{Path: "/etc/custom.conf", Owner: ptrString("root:root"), Permissions: ptrString("0644"), Content: "hello"}}
	req := &api.CreateNodePoolRequest{
		ClusterID:      uuid.New(),
		Name:           "worker",
		NodeNamePrefix: "w",
		Nico: &api.NicoNodePoolProvider{
			InstanceTypeID:        uuid.New(),
			SubnetIDs:             []uuid.UUID{uuid.New()},
			IpxeScript:            "#!ipxe\nboot\n",
			BootstrapFiles:        files,
			PreBootstrapCommands:  []string{"echo pre"},
			PostBootstrapCommands: []string{"echo post"},
		},
	}

	pool, err := dbNodePoolFromAPI(req, "1.31.0")
	require.NoError(t, err)
	require.NotNil(t, pool.Nico)
	assert.Equal(t, "#!ipxe\nboot\n", pool.Nico.IpxeScript)
	assert.Equal(t, []db.CloudInitFile{{Path: "/etc/custom.conf", Owner: "root:root", Permissions: "0644", Content: "hello"}}, pool.Nico.BootstrapFiles)
	assert.Equal(t, []string{"echo pre"}, pool.Nico.PreBootstrapCommands)
	assert.Equal(t, []string{"echo post"}, pool.Nico.PostBootstrapCommands)

	got := apiNodePoolFromDB(&pool, db.NodePoolCounts{})
	require.NotNil(t, got.Nico)
	assert.Equal(t, "#!ipxe\nboot\n", got.Nico.IpxeScript)
	assert.Equal(t, files, got.Nico.BootstrapFiles)
	assert.Equal(t, []string{"echo pre"}, got.Nico.PreBootstrapCommands)
	assert.Equal(t, []string{"echo post"}, got.Nico.PostBootstrapCommands)

	nodeSet := apiNicoNodeSetProviderFromDB(pool.Nico)
	require.NotNil(t, nodeSet)
	assert.Equal(t, "#!ipxe\nboot\n", nodeSet.IpxeScript)
	assert.Equal(t, files, nodeSet.BootstrapFiles)
	assert.Equal(t, []string{"echo pre"}, nodeSet.PreBootstrapCommands)
	assert.Equal(t, []string{"echo post"}, nodeSet.PostBootstrapCommands)
}

func TestApplyUpdateNodePoolRequest_NicoReleaseOrIpxeScript(t *testing.T) {
	ipxeScript := "#!ipxe\nboot\n"
	desiredNodeCount := 2
	releasePool := func() *db.NodePool {
		pool := &db.NodePool{ID: uuid.New()}
		pool.SetNico(db.NicoNodePoolProvider{SubnetIDs: []uuid.UUID{uuid.New()}, Release: "os"})
		return pool
	}
	explicitPool := func() *db.NodePool {
		pool := &db.NodePool{ID: uuid.New()}
		pool.SetNico(db.NicoNodePoolProvider{
			SubnetIDs:             []uuid.UUID{uuid.New()},
			IpxeScript:            ipxeScript,
			BootstrapFiles:        []db.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}},
			PreBootstrapCommands:  []string{"echo pre"},
			PostBootstrapCommands: []string{"echo post"},
		})
		return pool
	}
	legacyPool := func() *db.NodePool {
		pool := &db.NodePool{ID: uuid.New()}
		pool.SetNico(db.NicoNodePoolProvider{SubnetIDs: []uuid.UUID{uuid.New()}})
		return pool
	}

	tests := []struct {
		name    string
		pool    *db.NodePool
		req     *api.UpdateNodePoolRequest
		want    db.NicoNodePoolProvider
		wantErr string
	}{
		{
			name: "release to bootstrap inputs",
			pool: releasePool(),
			req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{
				Release:              ptrString(""),
				IpxeScript:           &ipxeScript,
				PreBootstrapCommands: testutil.PtrTo([]string{"echo pre"}),
			}},
			want: db.NicoNodePoolProvider{IpxeScript: ipxeScript, PreBootstrapCommands: []string{"echo pre"}},
		},
		{
			name: "bootstrap inputs to release",
			pool: explicitPool(),
			req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{
				Release:               ptrString("os"),
				IpxeScript:            ptrString(""),
				BootstrapFiles:        testutil.PtrTo([]api.CloudInitFile{}),
				PreBootstrapCommands:  testutil.PtrTo([]string{}),
				PostBootstrapCommands: testutil.PtrTo([]string{}),
			}},
			want: db.NicoNodePoolProvider{Release: "os"},
		},
		{
			name: "replacing bootstrap inputs",
			pool: explicitPool(),
			req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{
				PostBootstrapCommands: testutil.PtrTo([]string{"echo post-v2"}),
			}},
			want: db.NicoNodePoolProvider{
				IpxeScript:            ipxeScript,
				BootstrapFiles:        []db.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}},
				PreBootstrapCommands:  []string{"echo pre"},
				PostBootstrapCommands: []string{"echo post-v2"},
			},
		},
		{
			name: "switching to a release without clearing the inputs",
			pool: explicitPool(),
			req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{
				Release:    ptrString("os"),
				IpxeScript: ptrString(""),
			}},
			wantErr: "nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "adding an iPXE script without clearing the release",
			pool:    releasePool(),
			req:     &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{IpxeScript: &ipxeScript}},
			wantErr: "nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name: "a controller-managed bootstrap file",
			pool: explicitPool(),
			req: &api.UpdateNodePoolRequest{Nico: &api.NicoNodePoolProviderUpdate{
				BootstrapFiles: testutil.PtrTo([]api.CloudInitFile{{Path: "/etc/spire-agent/agent.conf", Content: "x"}}),
			}},
			wantErr: `nico: file path "/etc/spire-agent/agent.conf" is managed by the controller and must not be provided`,
		},
		{
			name: "a pool with neither stays patchable",
			pool: legacyPool(),
			req:  &api.UpdateNodePoolRequest{DesiredNodeCount: &desiredNodeCount},
			want: db.NicoNodePoolProvider{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, applyUpdateNodePoolRequest(forgeCluster(), tt.pool, tt.req))
			err := validateUpdatedNodePool(forgeCluster(), tt.pool)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, tt.pool.Nico)
			assert.Equal(t, tt.want.Release, tt.pool.Nico.Release)
			assert.Equal(t, tt.want.IpxeScript, tt.pool.Nico.IpxeScript)
			assert.Equal(t, tt.want.BootstrapFiles, tt.pool.Nico.BootstrapFiles)
			assert.Equal(t, tt.want.PreBootstrapCommands, tt.pool.Nico.PreBootstrapCommands)
			assert.Equal(t, tt.want.PostBootstrapCommands, tt.pool.Nico.PostBootstrapCommands)
		})
	}
}

func TestValidateUpdatedNodePool_RejectsManagedSpirePathsWhenSpireEnabled(t *testing.T) {
	req := &api.CreateNodePoolRequest{
		ClusterID:        uuid.New(),
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Infra: &api.InfraNodePoolProvider{
			MachineTemplate: map[string]interface{}{"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1", "kind": "ExampleMachineTemplate"},
			BootstrapFiles: []api.CloudInitFile{
				{Path: "/etc/spire-agent/agent.conf", Content: "override"},
			},
		},
	}
	dbNodePool, err := dbNodePoolFromAPI(req, "1.32.0")
	require.NoError(t, err)

	err = validateUpdatedNodePool(capiCluster(), &dbNodePool)
	require.EqualError(t, err, `file path "/etc/spire-agent/agent.conf" is managed by the controller and must not be provided`)
}

func TestDBNodePoolFromAPI_CopiesCAPICloudInitInputs(t *testing.T) {
	req := &api.CreateNodePoolRequest{
		ClusterID:        uuid.New(),
		Name:             "worker",
		NodeNamePrefix:   "worker",
		DesiredNodeCount: 1,
		Infra: &api.InfraNodePoolProvider{
			MachineTemplate:    map[string]interface{}{"apiVersion": "infra.example.com/v1", "kind": "ExampleMachineTemplate"},
			BootstrapFiles:     []api.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}},
			PreKubeadmCommands: []string{"echo before kubeadm"},
		},
	}
	dbNodePool, err := dbNodePoolFromAPI(req, "1.32.0")
	require.NoError(t, err)
	capiProvider, err := dbNodePool.CAPIProvider()
	require.NoError(t, err)
	require.Equal(t, []db.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}}, capiProvider.BootstrapFiles)
	require.Equal(t, []string{"echo before kubeadm"}, capiProvider.PreKubeadmCommands)
}

// capiCluster and forgeCluster build the minimal stored cluster shape the node
// pool validators dispatch on: the provider discriminator, plus the Forge
// identity fields a nico cluster always carries.
func capiCluster() db.Cluster {
	return db.Cluster{ProviderType: db.ProviderTypeCAPI}
}

func launchLayerCluster() db.Cluster {
	return db.Cluster{
		ProviderType: db.ProviderTypeLaunchLayer,
		LaunchLayer: &db.LaunchLayerClusterProvider{
			OrgID:  "test-org",
			SiteID: "test-site",
		},
	}
}

func forgeCluster() db.Cluster {
	return db.Cluster{
		ProviderType: db.ProviderTypeNico,
		Nico: &db.NicoClusterProvider{
			OrgID:  "test-org",
			SiteID: uuid.New(),
		},
	}
}

func TestDbNodePoolFromAPI_EveryNestedNicoFieldReachesTheStoredPool(t *testing.T) {
	subnet := uuid.New()
	vpcPrefix := uuid.New()
	instanceType := uuid.New()
	ib := uuid.New()
	nv := uuid.New()
	ssh := uuid.New()

	req := &api.CreateNodePoolRequest{
		ClusterID:      uuid.New(),
		Name:           "worker",
		NodeNamePrefix: "w",
		Nico: &api.NicoNodePoolProvider{
			SubnetIDs:                []uuid.UUID{subnet},
			VpcPrefixIDs:             []uuid.UUID{vpcPrefix},
			InstanceTypeID:           instanceType,
			InfinibandPartitionID:    &ib,
			NvLinkLogicalPartitionID: &nv,
			SSHKeyGroupIDs:           &[]uuid.UUID{ssh},
			Release:                  "os",
			ConfigProfile:            "cfg",
			DiskSelectionStrategy:    api.DiskSelectionStrategyCreateLargest,
		},
	}

	pool, err := dbNodePoolFromAPI(req, "1.31.0")
	require.NoError(t, err)
	require.NotNil(t, pool.Nico)
	assert.Nil(t, pool.Capi)

	nico := pool.Nico
	assert.Equal(t, []uuid.UUID{subnet}, nico.SubnetIDs)
	assert.Equal(t, []uuid.UUID{vpcPrefix}, nico.VpcPrefixIDs)
	assert.Equal(t, instanceType, nico.InstanceTypeID)
	require.NotNil(t, nico.InfinibandPartitionID)
	assert.Equal(t, ib, *nico.InfinibandPartitionID)
	require.NotNil(t, nico.NvLinkLogicalPartitionID)
	assert.Equal(t, nv, *nico.NvLinkLogicalPartitionID)
	assert.Equal(t, []uuid.UUID{ssh}, nico.SSHKeyGroupIDs)
	assert.Equal(t, "os", nico.Release)
	assert.Equal(t, "cfg", nico.ConfigProfile)
	assert.Equal(t, db.DiskSelectionStrategy(api.DiskSelectionStrategyCreateLargest), nico.DiskSelectionStrategy)

	got := apiNodePoolFromDB(&pool, db.NodePoolCounts{})
	require.NotNil(t, got.Nico)
	assert.Equal(t, "os", got.Nico.Release)
	assert.Nil(t, got.Infra)
}

func TestDbNodePoolFromAPI_EveryNestedCapiFieldReachesTheStoredPool(t *testing.T) {
	tmpl := map[string]interface{}{"kind": "DockerMachineTemplate"}
	files := []api.CloudInitFile{{Path: "/tmp/a", Content: "x"}}
	metadataService := nodeAgentMetadataServiceAPI(nil)

	req := &api.CreateNodePoolRequest{
		ClusterID:       uuid.New(),
		Name:            "worker",
		NodeNamePrefix:  "w",
		NodeAgentConfig: &api.NodeAgentSettings{Authentication: metadataService},
		Infra: &api.InfraNodePoolProvider{
			MachineTemplate:    tmpl,
			BootstrapFiles:     files,
			PreKubeadmCommands: []string{"echo hi"},
		},
	}

	pool, err := dbNodePoolFromAPI(req, "1.31.0")
	require.NoError(t, err)
	require.NotNil(t, pool.Capi)
	assert.Nil(t, pool.Nico)
	assert.Empty(t, pool.Capi.SpireAttestationMethod)
	assert.Equal(t, []string{"echo hi"}, pool.Capi.PreKubeadmCommands)
	assert.Equal(t, []db.CloudInitFile{{Path: "/tmp/a", Content: "x"}}, pool.Capi.BootstrapFiles)
	assert.Equal(t, db.NodeAgentTokenSourceMetadataService, pool.NodeAgent.TokenSource())

	got := apiNodePoolFromDB(&pool, db.NodePoolCounts{})
	require.NotNil(t, got.Infra)
	assert.Equal(t, "DockerMachineTemplate", got.Infra.MachineTemplate["kind"])
	assert.Equal(t, files, got.Infra.BootstrapFiles)
	assert.Equal(t, nodeAgentMetadataServiceAPI(ptr.To(constants.DSXMetadataServiceURL)), got.NodeAgentConfig.Authentication)
	assert.Nil(t, got.Nico)
}

func TestApplyUpdateNodePoolRequest_NestedNicoPatch(t *testing.T) {
	subnetA := uuid.New()
	subnetB := uuid.New()
	newForgePool := func() *db.NodePool {
		pool := &db.NodePool{
			ID:                uuid.New(),
			ClusterID:         uuid.New(),
			Name:              "worker",
			NodeNamePrefix:    "w",
			KubernetesVersion: "1.31.0",
			NodeLabels:        map[string]string{},
			Conditions:        db.NodePoolConditions{},
		}
		pool.SetNico(db.NicoNodePoolProvider{
			SubnetIDs:             []uuid.UUID{subnetA},
			VpcPrefixIDs:          []uuid.UUID{},
			InstanceTypeID:        uuid.New(),
			SSHKeyGroupIDs:        []uuid.UUID{},
			Release:               "os",
			ConfigProfile:         "cfg",
			DiskSelectionStrategy: db.DiskSelectionStrategySmallest,
		})
		return pool
	}

	t.Run("a value replaces the stored one", func(t *testing.T) {
		pool := newForgePool()
		req := &api.UpdateNodePoolRequest{
			Nico: &api.NicoNodePoolProviderUpdate{
				SubnetIDs: []uuid.UUID{subnetB},
				Release:   ptrString("os-v2"),
			},
		}
		require.NoError(t, applyUpdateNodePoolRequest(forgeCluster(), pool, req))

		require.NotNil(t, pool.Nico)
		assert.Equal(t, []uuid.UUID{subnetB}, pool.Nico.SubnetIDs)
		assert.Equal(t, "os-v2", pool.Nico.Release)

		got := apiNodePoolFromDB(pool, db.NodePoolCounts{})
		require.NotNil(t, got.Nico)
		assert.Equal(t, []uuid.UUID{subnetB}, got.Nico.SubnetIDs)
		assert.Equal(t, "os-v2", got.Nico.Release)
	})

	t.Run("an empty list clears the stored one", func(t *testing.T) {
		pool := newForgePool()
		req := &api.UpdateNodePoolRequest{
			Nico: &api.NicoNodePoolProviderUpdate{SubnetIDs: []uuid.UUID{}},
		}
		require.NoError(t, applyUpdateNodePoolRequest(forgeCluster(), pool, req))

		require.NotNil(t, pool.Nico)
		assert.Empty(t, pool.Nico.SubnetIDs)
	})

	t.Run("an omitted field leaves the stored one alone", func(t *testing.T) {
		pool := newForgePool()
		req := &api.UpdateNodePoolRequest{
			Nico: &api.NicoNodePoolProviderUpdate{ConfigProfile: ptrString("cfg-v2")},
		}
		require.NoError(t, applyUpdateNodePoolRequest(forgeCluster(), pool, req))

		require.NotNil(t, pool.Nico)
		assert.Equal(t, "cfg-v2", pool.Nico.ConfigProfile)
		assert.Equal(t, "os", pool.Nico.Release)
		assert.Equal(t, []uuid.UUID{subnetA}, pool.Nico.SubnetIDs)
	})
}

func TestApplyUpdateNodePoolRequest_LaunchLayerFieldsAreFixedAtCreation(t *testing.T) {
	pool := &db.NodePool{
		ID:                uuid.New(),
		ClusterID:         uuid.New(),
		Name:              "worker",
		NodeNamePrefix:    "w",
		KubernetesVersion: "1.31.0",
		NodeLabels:        map[string]string{},
		Conditions:        db.NodePoolConditions{},
	}
	pool.SetLaunchLayer(db.LaunchLayerNodePoolProvider{
		InstanceType:  "vm200",
		HostOSProfile: "ubuntu-bm",
	})

	// LaunchLayerNodePoolProviderUpdate carries no properties (matches
	// LaunchLayerControlPlaneProviderUpdate and NicoNodePoolProviderUpdate's
	// fixed-at-creation fields): an empty launchLayer object is all a caller
	// can ever send, and applying it must change nothing.
	req := &api.UpdateNodePoolRequest{LaunchLayer: &api.LaunchLayerNodePoolProviderUpdate{}}
	require.NoError(t, applyUpdateNodePoolRequest(launchLayerCluster(), pool, req))

	require.NotNil(t, pool.LaunchLayer)
	assert.Equal(t, "vm200", pool.LaunchLayer.InstanceType)
	assert.Equal(t, "ubuntu-bm", pool.LaunchLayer.HostOSProfile)
}

func TestApiNodePoolFromDB_EmitsNestedWhenPayloadPresent(t *testing.T) {
	pool := &db.NodePool{
		ID:                uuid.New(),
		ClusterID:         uuid.New(),
		Name:              "worker",
		NodeNamePrefix:    "w",
		KubernetesVersion: "1.31.0",
		NodeLabels:        map[string]string{},
		Conditions:        db.NodePoolConditions{},
		Nico: &db.NicoNodePoolProvider{
			InstanceTypeID:        uuid.New(),
			SSHKeyGroupIDs:        []uuid.UUID{},
			Release:               "os",
			ConfigProfile:         "cfg",
			SubnetIDs:             []uuid.UUID{uuid.New()},
			VpcPrefixIDs:          []uuid.UUID{},
			DiskSelectionStrategy: db.DiskSelectionStrategySmallest,
		},
	}

	got := apiNodePoolFromDB(pool, db.NodePoolCounts{})
	require.NotNil(t, got.Nico)
	assert.Equal(t, "os", got.Nico.Release)
	assert.Nil(t, got.Infra)
}

func TestNodePoolGetThenPatchNestedMutableOnly(t *testing.T) {
	// A GET echoes the whole nico object, including the immutable fields; a PATCH
	// takes only the mutable subset. Pin that a stripped-down patch round-trips.
	// The rejection of an unstripped echo is covered by
	// TestOpenAPIValidator_UpdateNodePool, since the update schema is what rejects it.
	pool := &db.NodePool{
		ID:                uuid.New(),
		ClusterID:         uuid.New(),
		Name:              "worker",
		NodeNamePrefix:    "w",
		KubernetesVersion: "1.31.0",
		NodeLabels:        map[string]string{},
		Conditions:        db.NodePoolConditions{},
	}
	pool.SetNico(db.NicoNodePoolProvider{
		SubnetIDs:             []uuid.UUID{uuid.New()},
		VpcPrefixIDs:          []uuid.UUID{},
		InstanceTypeID:        uuid.New(),
		SSHKeyGroupIDs:        []uuid.UUID{uuid.New()},
		Release:               "os",
		ConfigProfile:         "cfg",
		DiskSelectionStrategy: db.DiskSelectionStrategySmallest,
	})
	got := apiNodePoolFromDB(pool, db.NodePoolCounts{})
	require.NotNil(t, got.Nico)

	assert.NotEqual(t, uuid.Nil, got.Nico.InstanceTypeID)

	t.Run("mutable-only nested patch is accepted", func(t *testing.T) {
		newSubnet := uuid.New()
		req := &api.UpdateNodePoolRequest{
			Nico: &api.NicoNodePoolProviderUpdate{
				SubnetIDs: []uuid.UUID{newSubnet},
				Release:   ptrString("os-v2"),
			},
		}
		require.NoError(t, applyUpdateNodePoolRequest(forgeCluster(), pool, req))
		assert.Equal(t, []uuid.UUID{newSubnet}, pool.Nico.SubnetIDs)
		assert.Equal(t, "os-v2", pool.Nico.Release)
	})
}

func TestNodePool_MachineMetadataRoundTrip(t *testing.T) {
	type parameters struct{ annotations, labels map[string]string }
	tests := map[string]parameters{
		"omitted":    {},
		"configured": {annotations: map[string]string{"example.com/profiles": "gpu,network"}, labels: map[string]string{"example.com/pool": "gpu"}},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			req := api.CreateNodePoolRequest{
				MachineAnnotations: params.annotations, MachineLabels: params.labels,
				Nico: &api.NicoNodePoolProvider{Release: "test-release", ConfigProfile: "legacy-profile"},
			}
			stored, err := dbNodePoolFromAPI(&req, "1.32.1")
			require.NoError(t, err)
			require.NotNil(t, stored.MachineAnnotations)
			require.NotNil(t, stored.MachineLabels)
			loaded := stored
			response := apiNodePoolFromDB(&loaded, db.NodePoolCounts{})
			require.Equal(t, db.CloneStringMap(params.annotations), response.MachineAnnotations)
			require.Equal(t, db.CloneStringMap(params.labels), response.MachineLabels)
			require.Equal(t, "legacy-profile", response.Nico.ConfigProfile)
			response.MachineAnnotations["example.com/response-only"] = "value"
			require.NotContains(t, loaded.MachineAnnotations, "example.com/response-only")
		})
	}
}
