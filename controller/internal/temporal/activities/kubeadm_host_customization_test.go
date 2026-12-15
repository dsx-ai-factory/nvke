// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
)

func TestHostCustomization(t *testing.T) {
	step := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files:    []db.HostCustomizationFile{{Path: "/etc/motd", Content: "hi\n", Owner: "root:root", Permissions: "0644"}},
		Commands: []string{"echo ready"},
	}}
	badMode := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files: []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root:root", Permissions: "rw-r--r--"}},
	}}

	tests := map[string]struct {
		config       *db.HostCustomization
		worker       bool
		fake         agenttest.FakeClient
		wantFiles    []*nvkeproto.File
		wantCommands []string
		wantErr      string
		wantAgentAsk bool
	}{
		"nothing configured sends nothing and skips the capability check": {},
		"empty step sends nothing and skips the capability check": {
			config: &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{}},
		},
		"worker sends nothing and skips the capability check": {
			config: step,
			worker: true,
		},
		"files and commands are mapped, permissions to mode": {
			config:       step,
			wantFiles:    []*nvkeproto.File{{Path: "/etc/motd", Content: []byte("hi\n"), Mode: 0o644, Owner: "root:root"}},
			wantCommands: []string{"echo ready"},
			wantAgentAsk: true,
		},
		"an agent without the field is refused": {
			config:       step,
			fake:         agenttest.FakeClient{HostCustomizationUnsupported: true},
			wantErr:      "does not support host customization",
			wantAgentAsk: true,
		},
		"a failing capability check is returned": {
			config:       step,
			fake:         agenttest.FakeClient{HostCustomizationSupportErr: errors.New("connection lost")},
			wantErr:      "connection lost",
			wantAgentAsk: true,
		},
		"unparseable permissions are returned": {
			config:       badMode,
			wantErr:      "permissions must be octal",
			wantAgentAsk: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), Name: "node-1", ControlPlane: !tt.worker}
			cluster := db.Cluster{ControlPlaneConfig: db.ControlPlaneConfig{
				ControlPlaneConfigSpec: db.ControlPlaneConfigSpec{HostCustomization: tt.config},
			}}
			a := &Activities{nodeAgentClient: &tt.fake}

			files, commands, err := a.hostCustomization(context.Background(), cluster, node)

			if tt.wantAgentAsk {
				require.Equal(t, []uuid.UUID{node.ID}, tt.fake.HostCustomizationSupportCalls)
			} else {
				require.Empty(t, tt.fake.HostCustomizationSupportCalls)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantFiles, files)
			require.Equal(t, tt.wantCommands, commands)
		})
	}
}

func TestKubeadmInitSendsHostCustomization(t *testing.T) {
	configured := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files:    []db.HostCustomizationFile{{Path: "/etc/motd", Content: "hi", Owner: "root:root", Permissions: "0640"}},
		Commands: []string{"echo ready"},
	}}

	tests := []struct {
		name         string
		config       *db.HostCustomization
		oldAgent     bool
		wantSent     bool
		wantErr      string
		wantRequests int
	}{
		{name: "sends the configured files and commands", config: configured, wantSent: true, wantRequests: 1},
		{name: "sends nothing when none is configured", wantRequests: 1},
		{name: "refuses an old agent before starting kubeadm", config: configured, oldAgent: true, wantErr: "does not support host customization"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.ControlPlaneConfig.HostCustomization = tt.config
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{HostCustomizationUnsupported: tt.oldAgent}, initStatus: true}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			err := executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID})

			require.Len(t, agent.initRequests, tt.wantRequests)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			req := agent.initRequests[0]
			if !tt.wantSent {
				assert.Empty(t, req.GetPreKubeadmCommands())
				assert.NotContains(t, filePaths(req.GetFiles()), "/etc/motd")
				return
			}
			assert.Equal(t, []string{"echo ready"}, req.GetPreKubeadmCommands())
			files := req.GetFiles()
			require.NotEmpty(t, files)
			motd := files[len(files)-1]
			assert.Equal(t, "/etc/motd", motd.GetPath(), "the operator's files follow the controller's")
			assert.Equal(t, []byte("hi"), motd.GetContent())
			assert.Equal(t, uint32(0o640), motd.GetMode())
			assert.Equal(t, "root:root", motd.GetOwner())
		})
	}
}

func TestKubeadmInitSendsPinnedHostCustomization(t *testing.T) {
	hostCustomization := func(command string) *db.HostCustomization {
		return &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{Commands: []string{command}}}
	}
	pinned := db.ControlPlaneConfigSpec{HostCustomization: hostCustomization("echo pinned")}
	current := db.ControlPlaneConfigSpec{HostCustomization: hostCustomization("echo current")}

	tests := []struct {
		name     string
		pinnedID uuid.UUID
		want     string
	}{
		{name: "from the snapshot the node is pinned to", pinnedID: uuid.New(), want: "echo pinned"},
		{name: "from the cluster's current snapshot when the node isn't pinned", want: "echo current"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.ControlPlaneConfig.ControlPlaneConfigSpec = current
			initialNode.ControlPlaneConfigurationID = tt.pinnedID
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			if tt.pinnedID != uuid.Nil {
				row := db.ControlPlaneConfiguration{ID: tt.pinnedID, ClusterID: cluster.ID, Config: pinned}
				database.On("GetControlPlaneConfiguration", mock.Anything, tt.pinnedID).Return(row, nil)
			}
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			require.NoError(t, executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}))

			assert.Equal(t, []string{tt.want}, requireSingleInitRequest(t, agent).GetPreKubeadmCommands())
			database.AssertExpectations(t)
		})
	}
}

func TestKubeadmJoinSendsHostCustomization(t *testing.T) {
	configured := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Commands: []string{"echo ready"},
	}}

	tests := []struct {
		name         string
		config       *db.HostCustomization
		oldAgent     bool
		worker       bool
		wantSent     bool
		wantErr      string
		wantRequests int
	}{
		{name: "sends the configured commands to a control-plane node", config: configured, wantSent: true, wantRequests: 1},
		{name: "sends nothing when none is configured", wantRequests: 1},
		{name: "sends nothing to a worker even when configured", config: configured, worker: true, wantRequests: 1},
		{name: "refuses an old agent before starting kubeadm", config: configured, oldAgent: true, wantErr: "does not support host customization"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, joiningNode, joinedNode, nodeSet, nodePool := snapshotJoinRecords()
			joiningNode.ControlPlane = !tt.worker
			cluster.OIDCAuthEnabled = false
			cluster.ControlPlaneConfig.HostCustomization = tt.config
			database := snapshotJoinDatabase(cluster, joiningNode, joinedNode, nodeSet, nodePool)
			tenantClient := newKubeadmConfigTenantClient(t, snapshotKubeadmClusterConfiguration())
			require.NoError(t, tenantClient.Create(context.Background(), etcdMirrorPod(joinedNode.Name,
				"--quota-backend-bytes="+kubeadmconfig.EtcdQuotaBackendBytes)))
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{HostCustomizationUnsupported: tt.oldAgent}, joinStatus: true}
			a := snapshotActivities(database, agent, config.Config{})
			a.tenantClientProvider = &fakeTenantClientProvider{tenantClient: tenantClient}

			err := executeSnapshotJoin(t, a, joiningNode)

			require.Len(t, agent.joinRequests, tt.wantRequests)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			got := agent.joinRequests[0].GetPreKubeadmCommands()
			if !tt.wantSent {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, []string{"echo ready"}, got)
		})
	}
}

func filePaths(files []*nvkeproto.File) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.GetPath())
	}
	return paths
}
