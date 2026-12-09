// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package materialrelay

import (
	"context"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// Agent is the relay's view of the node agent's shared-material requests.
// Errors keep the agent's gRPC status code, so the relay can tell a transient
// failure from a permanent one.
type Agent interface {
	// BeginReceive makes a one-time key on a joining node for clusterID.
	BeginReceive(ctx context.Context, node db.Node, clusterID uuid.UUID, protection Protection) (Recipient, error)
	// Export seals a source node's shared material to recipient for
	// clusterID. The source refuses any cluster but its own.
	Export(ctx context.Context, node db.Node, recipient Recipient, clusterID uuid.UUID, protection Protection) (Sealed, error)
	// Install opens sealed on the joining node, checks its keys and writes it
	// to the node's PKI directory.
	Install(ctx context.Context, node db.Node, sealed Sealed, clusterID uuid.UUID, protection Protection) error
}

// NodeLister lists a cluster's nodes, to pick the nodes Join exports from.
type NodeLister interface {
	ListNodes(ctx context.Context, filters db.NodeFilters) ([]db.Node, error)
}
