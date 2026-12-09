// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"bytes"
	"slices"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// PickControlPlaneRunbookCandidates returns the control plane nodes eligible for
// cluster-level operations along with whether the returned list contains healthy
// candidates. Healthy joined nodes (KubernetesReady=True and Deleting!=True)
// are preferred so that an unreachable or torn-down node is never selected when
// a healthy peer exists. If no joined node currently looks healthy, every joined
// node is returned and the second return value is false so the caller can log
// the degraded state.
func PickControlPlaneRunbookCandidates(controlPlaneNodes []db.Node) ([]db.Node, bool) {
	joined := make([]db.Node, 0, len(controlPlaneNodes))
	var healthy []db.Node
	for _, node := range controlPlaneNodes {
		if node.Conditions.Joined.Status != db.ConditionStatusTrue {
			continue
		}
		joined = append(joined, node)
		if node.Conditions.KubernetesReady.Status == db.ConditionStatusTrue &&
			node.Conditions.Deleting.Status != db.ConditionStatusTrue {
			healthy = append(healthy, node)
		}
	}
	if len(healthy) > 0 {
		return healthy, true
	}
	return joined, false
}

// IsJoinedWithAddress reports whether the node has joined its cluster and has
// an address the controller can reach its agent on. A node that passes can
// serve as the source for another control-plane node's join.
func IsJoinedWithAddress(node db.Node) bool {
	return node.Conditions.Joined.Status == db.ConditionStatusTrue && node.IP != ""
}

// JoinSourceCandidates returns the control-plane nodes a joining node can take
// its shared material and join command from: joined, with an address, with no
// delete in flight, and not the joiner. Nodes whose Kubernetes components and
// agent report ready come first, then the oldest, then by ID, so every caller
// tries the same nodes in the same order.
func JoinSourceCandidates(controlPlaneNodes []db.Node, joinerID uuid.UUID) []db.Node {
	candidates := make([]db.Node, 0, len(controlPlaneNodes))
	for _, node := range controlPlaneNodes {
		if node.ID != joinerID && IsJoinedWithAddress(node) && !IsDeleteInFlight(node) {
			candidates = append(candidates, node)
		}
	}
	slices.SortFunc(candidates, func(a, b db.Node) int {
		if healthyA, healthyB := isHealthyControlPlaneNode(a), isHealthyControlPlaneNode(b); healthyA != healthyB {
			if healthyA {
				return -1
			}
			return 1
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	return candidates
}
