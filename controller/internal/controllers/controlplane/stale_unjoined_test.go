// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestReconcileStaleUnjoinedControlPlaneNodes(t *testing.T) {
	badID, currentID := uuid.New(), uuid.New()
	current := db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.3", SchedulerExtraArgs: map[string]string{"v": "4"}}
	bad := db.ControlPlaneConfigSpec{KubernetesVersion: "1.36.3", SchedulerExtraArgs: map[string]string{"feature-gates": "NoSuchGate=true"}}
	// A snapshot that differs from the current one only in a field nodes aren't
	// rolled for.
	relabelledID := uuid.New()
	relabelled := current
	relabelled.NodeLabels = map[string]string{"team": "a"}

	joined := makeCPControllerNode
	stuck := func(name string, configID uuid.UUID) db.Node {
		node := makeCPControllerNode(name, configID)
		node.Conditions.Joined = db.NewCondition(false, "Not yet joined")
		node.Conditions.Provisioned = db.NewCondition(false, "Not yet provisioned")
		return node
	}
	deleteRequested := func(node db.Node) db.Node {
		node.Conditions.DeleteRequested = db.NewCondition(true, "requested")
		return node
	}

	tests := []struct {
		name        string
		nodes       []db.Node
		notApplied  bool
		unprovision bool
		wantDelete  string // the node whose delete is recorded, if any
	}{
		{
			name:       "a node that never joined, on a replaced snapshot",
			nodes:      []db.Node{joined("cp-1", badID), stuck("cp-stuck", badID), stuck("cp-stuck-2", badID)},
			wantDelete: "cp-stuck",
		},
		{
			name:  "a node that never joined, on the current snapshot",
			nodes: []db.Node{joined("cp-1", badID), stuck("cp-new", currentID)},
		},
		{
			name:  "a joined node on a replaced snapshot is left to the rollout",
			nodes: []db.Node{joined("cp-1", badID)},
		},
		{
			name:  "a replaced snapshot nodes aren't rolled for",
			nodes: []db.Node{joined("cp-1", relabelledID), stuck("cp-stuck", relabelledID)},
		},
		{
			name:  "another delete is in flight",
			nodes: []db.Node{deleteRequested(joined("cp-1", badID)), stuck("cp-stuck", badID)},
		},
		{
			name:       "the current snapshot isn't recorded as applied yet",
			nodes:      []db.Node{joined("cp-1", badID), stuck("cp-stuck", badID)},
			notApplied: true,
		},
		{
			// Before markInitialNodeAsJoined, the init node is not Joined either.
			name:        "the cluster isn't provisioned yet",
			nodes:       []db.Node{stuck("cp-init", badID)},
			unprovision: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{
				ID:         uuid.New(),
				Conditions: db.ClusterConditions{Provisioned: db.NewCondition(!tt.unprovision, "provisioned")},
				ControlPlaneConfig: db.ControlPlaneConfig{
					ConfigurationID: currentID, DesiredCount: 3, MaxSurge: 1, ControlPlaneConfigSpec: current,
				},
			}
			cp := &controlPlane{
				nodes: tt.nodes,
				nodePinnedControlPlaneConfigs: map[uuid.UUID]db.ControlPlaneConfigSpec{
					badID: bad, currentID: current, relabelledID: relabelled,
				},
				clusterControlPlaneConfig: cluster.ControlPlaneConfig,
			}

			tx := &testutil.MockTx{}
			tx.On("GetClusterForUpdate", mock.Anything, cluster.ID).Return(cluster, nil).Maybe()
			for _, node := range tt.nodes {
				node.ClusterID = cluster.ID
				tx.On("GetNode", mock.Anything, node.ID).Return(node, nil).Maybe()
				tx.On("GetNodeForUpdate", mock.Anything, node.ID).Return(node, nil).Maybe()
			}
			var deleted []db.Node
			tx.On("UpdateNode", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				if node := *args.Get(1).(*db.Node); nodes.IsDeleteRequested(node) {
					deleted = append(deleted, node)
				}
			}).Return(db.Node{}, nil).Maybe()

			r := &reconciler{logger: slog.New(slog.DiscardHandler), db: tx}
			recorded, err := r.reconcileStaleUnjoinedControlPlaneNodes(t.Context(), cluster, cp, !tt.notApplied)
			require.NoError(t, err)
			if tt.wantDelete == "" {
				assert.False(t, recorded)
				assert.Empty(t, deleted)
				return
			}
			assert.True(t, recorded)
			require.Len(t, deleted, 1, "one delete per pass")
			assert.Equal(t, tt.wantDelete, deleted[0].Name)
		})
	}
}
