// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkectl

import (
	"os"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
)

var bootstrapLockRoot string

func lockBootstrapCluster(name string) (*os.File, error) {
	return engine.ReserveClusterName(name, bootstrapLockRoot)
}
