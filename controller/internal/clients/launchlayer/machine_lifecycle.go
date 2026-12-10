// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package launchlayer

import (
	"context"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func (c *Client) WaitForMachineReady(
	ctx context.Context,
	deps shared.MachineWaitDeps,
	node db.Node,
	nodeSet db.NodeSet,
	nodePool db.NodePool,
	_ db.Cluster,
) (shared.MachineWaitResult, error) {
	return shared.WaitForCAPIMachineReady(ctx, c, deps, node, nodeSet, nodePool)
}

func (*Client) DeleteMachine(ctx context.Context, deps shared.MachineDeleteDeps, node db.Node, healthIssue *string, wait bool) error {
	return shared.DeleteCAPIMachine(ctx, deps, node, healthIssue, wait)
}

func (*Client) SupportsHardReboot() bool { return true }

func (c *Client) ApplyHardReboot(ctx context.Context, deps shared.MachineRebootDeps, node db.Node, annotation string) error {
	return shared.ApplyCAPIMachineRebootAnnotation(ctx, deps, node, c.HardRebootAnnotationKeys(), &annotation)
}

func (c *Client) ClearHardReboot(ctx context.Context, deps shared.MachineRebootDeps, node db.Node) error {
	return shared.ApplyCAPIMachineRebootAnnotation(ctx, deps, node, c.HardRebootAnnotationKeys(), nil)
}
