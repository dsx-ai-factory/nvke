// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import "github.com/dsx-ai-factory/nvke/controller/internal/db"

// SetSharedMaterialDefaultMode sets what WithSharedMaterialDefaultMode sets, on
// a service built with NewClusterService.
func SetSharedMaterialDefaultMode(s *clusterService, mode db.SharedMaterialMode) {
	s.sharedMaterialDefaultMode = mode
}
