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

func TestUnit_ClusterScopedNodeAgentSubjectGlob(t *testing.T) {
	t.Parallel()
	clusterID := uuid.MustParse("4f6c1c1e-0000-4000-8000-000000000001")
	nodeID := uuid.MustParse("45f59791-87df-4e85-9430-e565166ad020")

	tests := map[string]struct {
		trustDomain, exchangedTrustDomain string
		clusterID                         uuid.UUID
		tlsJWT                            bool
		want                              string
		wantErr                           string
	}{
		"SPIFFE mTLS: the JWT-SVID's subject in the local trust domain": {
			trustDomain: "example.org", exchangedTrustDomain: "t1.r1.cp-node-agent.p1", clusterID: clusterID,
			want: "spiffe://example.org/cp-node-agent/cluster/" + clusterID.String() + "/bm/*",
		},
		"TLS-JWT: the exchanged subject in the cp-node-agent trust domain": {
			trustDomain: "example.org", exchangedTrustDomain: "t1.r1.cp-node-agent.p1", clusterID: clusterID, tlsJWT: true,
			want: "spiffe://t1.r1.cp-node-agent.p1/cluster/" + clusterID.String() + "/bm/*",
		},
		"TLS-JWT without the exchanged trust domain": {
			trustDomain: "example.org", clusterID: clusterID, tlsJWT: true,
			wantErr: "nodeAgent.tlsJWT.cpNodeAgentSubjectTrustDomain",
		},
		"SPIFFE mTLS without the trust domain": {
			exchangedTrustDomain: "t1.r1.cp-node-agent.p1", clusterID: clusterID,
			wantErr: "needs the SPIFFE trust domain",
		},
		"no cluster": {
			trustDomain: "example.org", wantErr: "needs a cluster ID",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := ClusterScopedNodeAgentSubjectGlob(test.trustDomain, test.exchangedTrustDomain, test.clusterID, test.tlsJWT)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}

	// The glob covers exactly the IDs the agents of the cluster run as.
	local, err := ClusterScopedNodeAgentSubjectGlob("example.org", "", clusterID, false)
	require.NoError(t, err)
	require.Equal(t, local[:len(local)-1]+nodeID.String(), ClusterScopedNodeAgentID("example.org", "tenant-a", clusterID, nodeID, false))
	exchanged, err := ClusterScopedNodeAgentSubjectGlob("", "t1.r1.cp-node-agent.p1", clusterID, true)
	require.NoError(t, err)
	require.Equal(t, exchanged[:len(exchanged)-1]+nodeID.String(), "spiffe://t1.r1.cp-node-agent.p1"+ClusterScopedNodeAgentPath(clusterID, nodeID))
}
