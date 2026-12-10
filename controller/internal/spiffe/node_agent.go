// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package spiffe

import (
	"fmt"

	"github.com/google/uuid"
)

// NodeAgentID returns the SPIFFE ID a node's agent runs as: the DSX exchange
// path when the node uses TLS-JWT, and the legacy host path otherwise.
func NodeAgentID(trustDomain, subjectTenant, subjectService string, nodeID uuid.UUID, tlsJWT bool) string {
	if tlsJWT {
		return fmt.Sprintf("spiffe://%s/tenant/%s/service/%s/bm/%s", trustDomain, subjectTenant, subjectService, nodeID.String())
	}
	return fmt.Sprintf("spiffe://%s/host/%s", trustDomain, nodeID.String())
}

const (
	// ClusterScopedNodeAgentService is the service of a cluster-scoped node agent: the agent on a control-plane node
	// of a cluster whose CAs the operator's Vault signs. Vault binds the cluster's signing role to these identities.
	ClusterScopedNodeAgentService = "cp-node-agent"
)

// ClusterScopedNodeAgentID returns the SPIFFE ID of a cluster-scoped node agent. Both forms name the cluster before the
// node, so one Vault role covers every control-plane node of the cluster, including replacements:
//   - with TLS-JWT, the DSX exchange path, which DSX Identity turns into
//     spiffe://<tenant>.<region>.cp-node-agent.<partition>/cluster/<cluster-id>/bm/<node-id>;
//   - otherwise a path with no tenant, as the host path has none.
func ClusterScopedNodeAgentID(trustDomain, subjectTenant string, clusterID, nodeID uuid.UUID, tlsJWT bool) string {
	if tlsJWT {
		return fmt.Sprintf("spiffe://%s/tenant/%s/service/%s/cluster/%s/bm/%s",
			trustDomain, subjectTenant, ClusterScopedNodeAgentService, clusterID, nodeID)
	}
	return fmt.Sprintf("spiffe://%s/%s/cluster/%s/bm/%s", trustDomain, ClusterScopedNodeAgentService, clusterID, nodeID)
}

// ClusterScopedNodeAgentPath is the path DSX Identity leaves in a cluster-scoped node agent's exchanged ID.
func ClusterScopedNodeAgentPath(clusterID, nodeID uuid.UUID) string {
	return fmt.Sprintf("/cluster/%s/bm/%s", clusterID, nodeID)
}
