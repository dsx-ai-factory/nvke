// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package karpenter

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

const releaseUserData = `#cloud-config
write_files:
  - path: /etc/spire-agent/agent.conf
    owner: root:root
    permissions: '0644'
    content: |
      NodeAttestor "tpm" {}
  - path: /etc/other.conf
    content: keep
runcmd:
  - systemctl restart spire-agent.service
`

func parseFiles(t *testing.T, userData string) map[string]string {
	t.Helper()
	require.True(t, strings.HasPrefix(userData, "#cloud-config\n"))
	var parsed struct {
		WriteFiles []struct {
			Path    string `yaml:"path"`
			Content string `yaml:"content"`
		} `yaml:"write_files"`
		RunCmd []string `yaml:"runcmd"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(userData), &parsed))
	require.Equal(t, []string{"systemctl restart spire-agent.service"}, parsed.RunCmd)
	files := map[string]string{}
	for _, file := range parsed.WriteFiles {
		files[file.Path] = file.Content
	}
	return files
}

func TestSetCloudConfigFiles(t *testing.T) {
	out, err := setCloudConfigFiles(releaseUserData, map[string]string{
		constants.CAPISpireAgentConfigPath: "join-token-config",
		constants.CAPISpireTrustBundlePath: "bundle",
	})
	require.NoError(t, err)

	files := parseFiles(t, out)
	require.Equal(t, "join-token-config", files[constants.CAPISpireAgentConfigPath])
	require.Equal(t, "bundle", files[constants.CAPISpireTrustBundlePath])
	require.Equal(t, "keep", files["/etc/other.conf"])
	require.Len(t, files, 3)
}

func spireDeps(t *testing.T, kube client.Client) shared.MachineCreateDeps {
	t.Helper()
	cfg := config.Config{SpireServerAddress: "spire.example", SpireServerPort: "8081", SpireClassName: "nvke"}
	return shared.MachineCreateDeps{
		K8sClient: kube,
		Config:    cfg,
		CreateSpireJoinToken: func(context.Context, db.Node) (string, string, error) {
			return "example-token", "/join-token-spire-agent/host-id/node-1", nil
		},
		GetTrustDomainBundle: func(context.Context, config.Config) (string, string, error) {
			return "example.org", "bundle", nil
		},
	}
}

func TestApplySpire(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))
	nodeID := uuid.New()

	t.Run("joinToken node gets the agent config and a SPIRE entry", func(t *testing.T) {
		kube := fake.NewClientBuilder().WithScheme(scheme).Build()
		node := db.Node{ID: nodeID, Name: "worker-0", SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodJoinToken}

		out, err := New().applySpire(context.Background(), spireDeps(t, kube), node, releaseUserData)
		require.NoError(t, err)

		files := parseFiles(t, out)
		require.Contains(t, files[constants.CAPISpireAgentConfigPath], `join_token = "example-token"`)
		require.Contains(t, files[constants.CAPISpireAgentConfigPath], `NodeAttestor "join_token"`)
		require.NotContains(t, files[constants.CAPISpireAgentConfigPath], "tpm")

		entry := &spirev1alpha1.ClusterStaticEntry{}
		require.NoError(t, kube.Get(context.Background(), client.ObjectKey{Name: shared.NodeSpireEntryName(nodeID.String())}, entry))
		require.Equal(t, "spiffe://example.org/join-token-spire-agent/host-id/node-1", entry.Spec.ParentID)
		require.Equal(t, "spiffe://example.org/host/"+nodeID.String(), entry.Spec.SPIFFEID)
		require.Equal(t, "nvke", entry.Spec.ClassName)
	})

	t.Run("a node without SPIFFE is left alone", func(t *testing.T) {
		kube := fake.NewClientBuilder().WithScheme(scheme).Build()
		out, err := New().applySpire(context.Background(), spireDeps(t, kube), db.Node{ID: nodeID}, releaseUserData)
		require.NoError(t, err)
		require.Equal(t, releaseUserData, out)
	})

	t.Run("tpm attestation is rejected", func(t *testing.T) {
		kube := fake.NewClientBuilder().WithScheme(scheme).Build()
		node := db.Node{ID: nodeID, SpiffeEnabled: true, SpireAttestationMethod: db.SpireAttestationMethodTPM}
		_, err := New().applySpire(context.Background(), spireDeps(t, kube), node, releaseUserData)
		require.ErrorIs(t, err, shared.ErrUnsupportedMachineConfig)
	})
}
