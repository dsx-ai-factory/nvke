// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnit_PodVMNodeImage(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "a version as the API has it", version: "1.37.0", want: "docker.io/library/podvm-node:v1.37.0"},
		{name: "a version with the letter v", version: "v1.37.0", want: "docker.io/library/podvm-node:v1.37.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, PodVMNodeImage(tt.version))
		})
	}
}

// TestUnit_PodVMUpgradeRequestChangesOnlyTheImage holds the upgrade request
// and the create request together. The NVKE controller replaces the whole
// machine template with the one of the request, so each other value must be
// the value that the cluster was made with.
func TestUnit_PodVMUpgradeRequestChangesOnlyTheImage(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	created, err := BuildCreateRequest(podvmExampleSpec())
	require.NoError(t, err)
	require.NotNil(t, created.ControlPlaneConfig)
	require.NotNil(t, created.ControlPlaneConfig.Infra)
	want := created.ControlPlaneConfig.Infra.MachineTemplate
	require.NoError(t, setMapPath(want, "docker.io/library/podvm-node:v1.37.0", capiSpecKey, "template", capiSpecKey, "image"))

	req, err := podVMUpgradeRequest("1.37.0")
	require.NoError(t, err)

	require.NotNil(t, req.ControlPlaneKubernetesVersion)
	require.Equal(t, "1.37.0", *req.ControlPlaneKubernetesVersion)
	require.NotNil(t, req.EnableCPNodeRecycling)
	require.True(t, *req.EnableCPNodeRecycling)
	require.NotNil(t, req.ControlPlaneConfig)
	require.NotNil(t, req.ControlPlaneConfig.Infra)
	require.Equal(t, want, req.ControlPlaneConfig.Infra.MachineTemplate)
	require.Equal(t, "PodVMMachineTemplate", req.ControlPlaneConfig.Infra.MachineTemplate["kind"])

	// The body names these three things and nothing else, so the update
	// changes no other value of the cluster.
	encoded, err := json.Marshal(req)
	require.NoError(t, err)
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &body))
	require.ElementsMatch(t, []string{"controlPlaneKubernetesVersion", "enableCPNodeRecycling", "controlPlaneConfig"}, keysOf(body))
	var controlPlane map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body["controlPlaneConfig"], &controlPlane))
	require.Equal(t, []string{"infra"}, keysOf(controlPlane))
}

// TestUnit_PodVMUpgradeRequestsShareNoTemplate checks that two requests do not
// write into one map: each call reads the skeleton again.
func TestUnit_PodVMUpgradeRequestsShareNoTemplate(t *testing.T) {
	first, err := podVMUpgradeRequest("1.37.0")
	require.NoError(t, err)
	second, err := podVMUpgradeRequest("1.38.0")
	require.NoError(t, err)

	require.Equal(t, "docker.io/library/podvm-node:v1.37.0", podvmTemplateImage(t, first.ControlPlaneConfig.Infra.MachineTemplate))
	require.Equal(t, "docker.io/library/podvm-node:v1.38.0", podvmTemplateImage(t, second.ControlPlaneConfig.Infra.MachineTemplate))
}

func keysOf(object map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	return keys
}

// podvmTemplateImage returns the node image that a PodVMMachineTemplate names.
func podvmTemplateImage(t *testing.T, template map[string]any) string {
	t.Helper()
	node := template
	for _, key := range []string{"spec", "template", "spec"} {
		next, ok := node[key].(map[string]any)
		require.True(t, ok, "the machine template has no object %q", key)
		node = next
	}
	image, ok := node["image"].(string)
	require.True(t, ok, "the machine template names no image")
	return image
}
