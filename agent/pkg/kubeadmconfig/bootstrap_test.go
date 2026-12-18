// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

func TestRenderControlPlaneBootstrapSeparatesHostAndWorkerKubeletConfig(t *testing.T) {
	request := validBootstrapRequest()
	request.Cluster.ComponentArguments = &pb.ControlPlaneComponentArguments{
		Scheduler: map[string]string{"v": "2"},
	}
	request.ApiEncryption = &pb.ControlPlaneAPIEncryption{Key: "example-encryption-key"}
	artifacts, err := RenderControlPlaneBootstrap(request)
	require.NoError(t, err)

	var init, worker map[string]any
	for _, document := range strings.Split(string(artifacts.ConfigYAML), "\n---\n") {
		var values map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(document), &values))
		switch values["kind"] {
		case "InitConfiguration":
			init = values
		case "KubeletConfiguration":
			worker = values
		}
	}
	require.NotNil(t, init)
	assert.Equal(t, map[string]any{"directory": isolatedControlPlanePatchesDirectory}, init["patches"])
	require.NotNil(t, worker)
	assert.Equal(t, true, worker["serverTLSBootstrap"])
	assert.NotContains(t, worker, "registerNode")
	assert.NotContains(t, worker, "address")
	assert.NotContains(t, string(artifacts.ConfigYAML), request.ApiEncryption.Key)
	assert.Contains(t, string(artifacts.ConfigYAML), request.Cluster.ImageRepository)
	assert.Contains(t, string(artifacts.ConfigYAML), "encryption-provider-config")

	files := make(map[string][]byte)
	for _, file := range artifacts.Files {
		files[file.Path] = file.Content
	}
	assert.Contains(t, files, defaultAuditPolicyFile)
	assert.Contains(t, files, filepath.Join(isolatedControlPlanePatchesDirectory, filepath.Base(defaultAPIServerPatchFile)))
	assert.Contains(t, files, filepath.Join(isolatedControlPlanePatchesDirectory, filepath.Base(defaultKubeletPatchFile)))
	assert.NotContains(t, files, defaultKubeletPatchFile)

	var patch map[string]any
	require.NoError(t, yaml.Unmarshal(files[isolatedKubeletPatch().Path], &patch))
	assert.Equal(t, false, patch["registerNode"])
	assert.Equal(t, false, patch["serverTLSBootstrap"])
	assert.Equal(t, "127.0.0.1", patch["address"])
	assert.Equal(t, float64(0), patch["readOnlyPort"])
}

func TestRenderControlPlaneBootstrapRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name   string
		change func(*pb.ControlPlaneBootstrap)
		want   string
	}{
		{
			name:   "cluster is required",
			change: func(b *pb.ControlPlaneBootstrap) { b.Cluster = nil },
			want:   "cluster and host settings are required",
		},
		{
			name: "mode is required",
			change: func(b *pb.ControlPlaneBootstrap) {
				b.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_UNSPECIFIED
			},
			want: "requires isolated or registered control-plane mode",
		},
		{
			name:   "nil cluster UUID",
			change: func(b *pb.ControlPlaneBootstrap) { b.Cluster.ClusterId = "00000000-0000-0000-0000-000000000000" },
			want:   "cluster_id must be a non-nil UUID",
		},
		{
			name:   "missing endpoint port",
			change: func(b *pb.ControlPlaneBootstrap) { b.Cluster.ApiEndpoint = "api.example.test" },
			want:   "api_endpoint must contain a host and port",
		},
		{
			name:   "invalid host IP",
			change: func(b *pb.ControlPlaneBootstrap) { b.Host.AdvertiseAddress = "0.0.0.0" },
			want:   "advertise_address must be a specific node IP address",
		},
		{
			name:   "reject arbitrary formats for the authentication config",
			change: func(b *pb.ControlPlaneBootstrap) { b.Cluster.AuthenticationConfigurationJson = []byte(`{"files":[]}`) },
			want:   "authentication_configuration_json must be a valid AuthenticationConfiguration object",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := validBootstrapRequest()
			tt.change(request)
			artifacts, err := RenderControlPlaneBootstrap(request)
			require.ErrorContains(t, err, tt.want)
			assert.Nil(t, artifacts)
		})
	}
}

func TestRenderRegisteredControlPlaneJoinKeepsNormalKubeletSettings(t *testing.T) {
	request := validBootstrapRequest()
	request.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
	artifacts, err := RenderControlPlaneJoin(request, "seed=https://192.0.2.2:2380")
	require.NoError(t, err)
	assert.Contains(t, string(artifacts.ConfigYAML), "directory: "+defaultPatchesDirectory)
	for _, file := range artifacts.Files {
		assert.NotContains(t, file.Path, isolatedControlPlanePatchesDirectory)
	}
}

func validBootstrapRequest() *pb.ControlPlaneBootstrap {
	return &pb.ControlPlaneBootstrap{
		Cluster: &pb.ControlPlaneCluster{
			ClusterId:         "08790630-0abc-4d53-ba22-380294c1ee9d",
			KubernetesVersion: "v1.36.3",
			Mode:              pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED,
			ApiEndpoint:       "api.example.test:6443",
			PodNetworkCidr:    "10.244.0.0/16",
			ServiceCidr:       "10.96.0.0/12",
			ImageRepository:   "registry.example.test",
		},
		Host: &pb.ControlPlaneHost{
			Name:                 "control-plane-1",
			AdvertiseAddress:     "192.0.2.10",
			SystemReservedMemory: "1Gi",
			KubeReservedMemory:   "512Mi",
		},
	}
}
