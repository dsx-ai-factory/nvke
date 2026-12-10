// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"fmt"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func rejectKarpenterNodePool(nodePool db.NodePool) error {
	if nodePool.Karpenter == nil {
		return nil
	}
	return fmt.Errorf("node pool %s: %w", nodePool.ID, db.ErrKarpenterNotSupported)
}
