// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package karpenter

import (
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func (*Client) ApplyNodeSetProvider(nodePool db.NodePool, newNodeSet *db.NodeSet) error {
	provider, err := nodePool.KarpenterProvider()
	if err != nil {
		return err
	}
	newNodeSet.SetKarpenter(provider)
	return nil
}

func (*Client) ApplyNodePoolNodePayload(nodePool db.NodePool, node *db.Node) error {
	provider, err := nodePool.KarpenterProvider()
	if err != nil {
		return err
	}
	instanceTypeID, _ := uuid.Parse(provider.InstanceTypeID)
	node.SetNico(db.NicoNodeProvider{InstanceTypeID: instanceTypeID})
	return nil
}

func (*Client) ApplyPlaceholderNodePayload(node *db.Node) {
	node.SetNico(db.NicoNodeProvider{})
}

func (*Client) ApplyObservedNodeIdentity(*db.Node, *unstructured.Unstructured) error { return nil }

func (*Client) ValidateNodePoolPayload(nodePool db.NodePool) error {
	provider, err := nodePool.KarpenterProvider()
	if err != nil {
		return err
	}
	return provider.Validate()
}
