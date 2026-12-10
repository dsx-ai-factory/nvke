// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestKarpenterNodePoolIsRejectedByNicoClient(t *testing.T) {
	nodePool := db.NodePool{}
	nodePool.SetKarpenter(db.KarpenterNodePoolProvider{VpcID: "v", SubnetID: "s", InstanceTypeID: "i"})
	client := &Client{}

	require.ErrorIs(t, client.ApplyNodeSetProvider(nodePool, &db.NodeSet{}), db.ErrKarpenterNotSupported)
	require.ErrorIs(t, client.ApplyNodePoolNodePayload(nodePool, &db.Node{}), db.ErrKarpenterNotSupported)
	require.ErrorIs(t, client.ValidateNodePoolPayload(nodePool), db.ErrKarpenterNotSupported)
	_, err := client.UsesFMDSBGPPeerASN(nodePool)
	require.ErrorIs(t, err, db.ErrKarpenterNotSupported)
	_, err = ResolveNodeConfig(db.NodeSet{}, nodePool)
	require.ErrorIs(t, err, db.ErrKarpenterNotSupported)
}
