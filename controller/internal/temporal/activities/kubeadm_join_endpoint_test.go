// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
)

func TestKubeadmJoinTerminationGraceFollowsOperatorShutdownDelay(t *testing.T) {
	tests := []struct {
		name          string
		operatorDelay string
		snapshotDelay string
		wantGrace     string
	}{
		{name: "NVKE's delay behind a load balancer", wantGrace: "terminationGracePeriodSeconds: 75\n"},
		{name: "a longer operator delay", operatorDelay: "60s", wantGrace: "terminationGracePeriodSeconds: 105\n"},
		{
			name:          "a longer delay in another of the cluster's configurations",
			operatorDelay: "60s",
			snapshotDelay: "90s",
			wantGrace:     "terminationGracePeriodSeconds: 135\n",
		},
		{
			name:          "a shorter delay in another of the cluster's configurations",
			operatorDelay: "60s",
			snapshotDelay: "45s",
			wantGrace:     "terminationGracePeriodSeconds: 105\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, joiningNode, joinedNode, nodeSet, nodePool := snapshotJoinRecords()
			cluster.OIDCAuthEnabled = false
			cluster.ControlPlaneConfig.LoadBalancer = &db.LoadBalancer{Infrastructure: &db.InfrastructureLoadBalancer{}}
			if tt.operatorDelay != "" {
				cluster.ControlPlaneConfig.APIServerExtraArgs = map[string]string{"shutdown-delay-duration": tt.operatorDelay}
			}
			var snapshots []db.ControlPlaneConfiguration
			if tt.snapshotDelay != "" {
				snapshots = append(snapshots, db.ControlPlaneConfiguration{
					ClusterID: cluster.ID,
					Config: db.ControlPlaneConfigSpec{
						LoadBalancer:       cluster.ControlPlaneConfig.LoadBalancer,
						APIServerExtraArgs: map[string]string{"shutdown-delay-duration": tt.snapshotDelay},
					},
				})
			}
			database := snapshotJoinDatabase(cluster, joiningNode, joinedNode, nodeSet, nodePool, snapshots...)
			tenantClient := newKubeadmConfigTenantClient(t, snapshotKubeadmClusterConfiguration())
			require.NoError(t, tenantClient.Create(context.Background(), etcdMirrorPod(joinedNode.Name,
				"--quota-backend-bytes="+kubeadmconfig.EtcdQuotaBackendBytes)))
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, joinStatus: true}
			a := snapshotActivities(database, agent, config.Config{})
			a.tenantClientProvider = &fakeTenantClientProvider{tenantClient: tenantClient}

			require.NoError(t, executeSnapshotJoin(t, a, joiningNode))

			assert.Contains(t, terminationGracePatch(t, requireSingleJoinRequest(t, agent).GetFiles()), tt.wantGrace)
			database.AssertExpectations(t)
		})
	}
}

func terminationGracePatch(t *testing.T, files []*nvkeproto.File) string {
	t.Helper()
	for _, file := range files {
		if content := string(file.GetContent()); strings.Contains(content, "terminationGracePeriodSeconds:") {
			return content
		}
	}
	require.FailNow(t, "kubeadm request did not carry the kube-apiserver termination grace patch")
	return ""
}
