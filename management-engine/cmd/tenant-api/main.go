// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// The tenant API serves workload clusters and catalog views within a trusted namespace.

package main

import (
	"log/slog"
	"os"

	"github.com/dsx-ai-factory/nvke/management-engine/pkg/publicapi"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

var version = "dev"

func main() {
	if err := publicapi.Run(version, publicapi.Tenant(), resource.ClientConfig{}); err != nil {
		slog.Error("tenant API stopped", "error", err)
		os.Exit(1)
	}
}
