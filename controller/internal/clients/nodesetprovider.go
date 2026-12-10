// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clients

import (
	"fmt"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/capi"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/karpenter"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/launchlayer"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/nico"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// NodeSetProvider builds a new NodeSet's provider-specific payload from its
// node pool. Each provider type has its own implementation, selected by
// GetNodeSetProvider, so provider-specific logic lives in its own package
// instead of behind a switch shared by every provider. Whether a new NodeSet
// is needed at all is db.NodePoolNeedsNewNodeSet's job, not this client's —
// that comparison has no provider-specific behavior of its own to abstract.
type NodeSetProvider interface {
	// ApplyNodeSetProvider sets newNodeSet's provider-specific payload from
	// nodePool's.
	ApplyNodeSetProvider(nodePool db.NodePool, newNodeSet *db.NodeSet) error
}

// GetNodeSetProvider selects the NodeSetProvider implementation for the
// cluster's provider type. Adding a provider means adding a case here and
// its own implementation subpackage, not a new switch arm at each call
// site.
func GetNodeSetProvider(cluster db.Cluster) (NodeSetProvider, error) {
	switch cluster.ProviderType {
	case db.ProviderTypeCAPI:
		return capi.New(), nil
	case db.ProviderTypeNico:
		return nico.New(), nil
	case db.ProviderTypeLaunchLayer:
		return launchlayer.New(), nil
	case db.ProviderTypeKarpenter:
		return nil, fmt.Errorf("unsupported provider type %q for cluster %s", cluster.ProviderType, cluster.ID)
	default:
		return nil, fmt.Errorf("unsupported provider type %q for cluster %s", cluster.ProviderType, cluster.ID)
	}
}

func GetNodeSetProviderForPool(cluster db.Cluster, nodePool db.NodePool) (NodeSetProvider, error) {
	if nodePool.Karpenter != nil {
		return karpenter.New(), nil
	}
	return GetNodeSetProvider(cluster)
}
