// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"testing"

	nicov1 "github.com/dsx-ai-factory/cluster-api-provider-nico/api/v1alpha1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// A control-plane node whose snapshot carries bootstrap inputs boots from
// them, with no ClusterRelease installed.
func TestClient_ApplyControlPlaneConfigPayloads_ExplicitBootstrapInputs(t *testing.T) {
	ctx := context.Background()
	var snapshot db.ControlPlaneConfigSpec
	snapshot.SetNico(db.NicoControlPlaneProvider{
		VpcPrefixIDs:          []uuid.UUID{uuid.MustParse("70000000-0000-0000-0000-000000000007")},
		IpxeScript:            "#!ipxe\nchain http://boot.example.com/{{ .DiskSelectionStrategy }}\n",
		BootstrapFiles:        []db.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello\n"}},
		PreBootstrapCommands:  []string{"echo pre"},
		PostBootstrapCommands: []string{"echo post"},
	})
	node := db.Node{Name: "cp-0", ControlPlane: true, SpireAttestationMethod: db.SpireAttestationMethodTPM, Nico: &db.NicoNodeProvider{}}

	nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
	nodePool := db.NodePool{ControlPlane: true}
	New().ApplyControlPlaneConfigPayloads(node, snapshot, &nodeSet, &nodePool)

	nicoNodeSet, err := nodeSet.NicoProvider()
	require.NoError(t, err)
	assert.Empty(t, nicoNodeSet.Release)
	assert.Equal(t, snapshot.Nico.IpxeScript, nicoNodeSet.IpxeScript)
	assert.Equal(t, snapshot.Nico.BootstrapFiles, nicoNodeSet.BootstrapFiles)
	assert.Equal(t, snapshot.Nico.PreBootstrapCommands, nicoNodeSet.PreBootstrapCommands)
	assert.Equal(t, snapshot.Nico.PostBootstrapCommands, nicoNodeSet.PostBootstrapCommands)

	cluster := db.Cluster{Name: "cluster-a", CniPlugin: db.CNICalico}
	cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("70000000-0000-0000-0000-000000000006")})
	k8sClient := newMachineCreateClient(t)
	require.NoError(t, New().CreateMachine(ctx, testMachineCreateDeps(k8sClient), node, nodeSet, nodePool, cluster))

	nicoMachine := &nicov1.NicoMachine{}
	require.NoError(t, k8sClient.Get(ctx, ctrlclient.ObjectKey{Namespace: constants.LegacyManagementNamespace, Name: "cp-0"}, nicoMachine))
	assert.Equal(t, "#!ipxe\nchain http://boot.example.com/smallest\n", nicoMachine.Spec.IpxeScript)

	secrets := &corev1.SecretList{}
	require.NoError(t, k8sClient.List(ctx, secrets, ctrlclient.InNamespace(constants.LegacyManagementNamespace)))
	require.Len(t, secrets.Items, 1)
	userData := string(secrets.Items[0].Data["value"])
	assert.Contains(t, userData, "path: /etc/custom.conf")
	assert.Contains(t, userData, "- echo pre\n")
	assert.Contains(t, userData, "- echo post\n")
}
