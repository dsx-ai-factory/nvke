// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package spiffe

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUnit_NodeAgentID(t *testing.T) {
	t.Parallel()
	const nodeID = "45f59791-87df-4e85-9430-e565166ad020"

	tests := map[string]struct {
		tlsJWT bool
		want   string
	}{
		"legacy SPIFFE identity": {
			want: "spiffe://example.org/host/" + nodeID,
		},
		"canonical DSX exchange identity": {
			tlsJWT: true,
			want:   "spiffe://example.org/tenant/tenant-a/service/dsx/bm/" + nodeID,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.want, NodeAgentID("example.org", "tenant-a", "dsx", uuid.MustParse(nodeID), test.tlsJWT))
		})
	}
}

func TestUnit_ClusterScopedNodeAgentID(t *testing.T) {
	t.Parallel()
	const clusterID = "4f6c1c1e-0000-4000-8000-000000000001"
	const nodeID = "45f59791-87df-4e85-9430-e565166ad020"

	tests := map[string]struct {
		tlsJWT bool
		want   string
	}{
		"SPIFFE mTLS: no tenant, as the host path has none": {
			want: "spiffe://example.org/cp-node-agent/cluster/" + clusterID + "/bm/" + nodeID,
		},
		"TLS-JWT: the DSX exchange path": {
			tlsJWT: true,
			want:   "spiffe://example.org/tenant/tenant-a/service/cp-node-agent/cluster/" + clusterID + "/bm/" + nodeID,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := ClusterScopedNodeAgentID("example.org", "tenant-a", uuid.MustParse(clusterID), uuid.MustParse(nodeID), test.tlsJWT)
			require.Equal(t, test.want, got)
		})
	}
	require.Equal(t, "/cluster/"+clusterID+"/bm/"+nodeID, ClusterScopedNodeAgentPath(uuid.MustParse(clusterID), uuid.MustParse(nodeID)))
}
